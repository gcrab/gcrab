package tools

import "strings"

// This file is the local-model tool-calling shim. Small local models (8B-class
// via Ollama and friends) emit tool calls that are *almost* right but not
// schema-exact: the classic case is naming an argument `cmd` instead of
// `command`, which OpenClaw makes operators hand-patch, and which makes Hermes
// loop on non-Claude models. gcrab absorbs the common quirks here so a modest
// local model completes a multi-tool task without manual patching, while still
// rejecting genuinely malformed calls cleanly (never crashing on them).
//
// The shim is deliberately conservative: it only remaps a curated allowlist of
// aliases to gcrab's own tools and their canonical argument keys. Anything
// outside the allowlist falls through unchanged to the normal "unknown tool" /
// "missing argument" errors, so the shim can never mask a real mistake as a
// different real tool.

// toolNameAliases maps common model-invented tool names to gcrab's real ones.
// Keys are compared lowercased with separators stripped (see normalizeKey).
var toolNameAliases = map[string]string{
	"exec": "exec", "shell": "exec", "bash": "exec", "sh": "exec",
	"run": "exec", "runcommand": "exec", "execute": "exec",
	"executecommand": "exec", "terminal": "exec", "command": "exec",
	"shellcommand": "exec", "runshell": "exec",

	"readfile": "read_file", "read": "read_file", "cat": "read_file",
	"open": "read_file", "openfile": "read_file", "view": "read_file",
	"getfile": "read_file", "showfile": "read_file",

	"writefile": "write_file", "write": "write_file", "save": "write_file",
	"savefile": "write_file", "createfile": "write_file",
	"putfile": "write_file", "writetofile": "write_file",

	"remember": "remember", "memory": "remember", "note": "remember",
	"memorize": "remember", "savememory": "remember",
	"rememberthis": "remember", "takenote": "remember",

	// The web tools. Aliases resolve to the canonical name whether or not the
	// operator has turned web on; with it off, the canonical tool refuses.
	"websearch": "web_search", "search": "web_search", "searchweb": "web_search",
	"internetsearch": "web_search", "googlesearch": "web_search",

	"webfetch": "web_fetch", "fetch": "web_fetch", "fetchurl": "web_fetch",
	"browse": "web_fetch", "openurl": "web_fetch", "geturl": "web_fetch",
	"readurl": "web_fetch", "visit": "web_fetch", "webbrowse": "web_fetch",
}

// argAliases maps, per canonical tool, alias argument keys → canonical key.
// Only applied when the canonical key is not already present, so a correct call
// is never rewritten.
var argAliases = map[string]map[string]string{
	"exec": {
		"cmd": "command", "shell": "command", "bash": "command",
		"script": "command", "cmdline": "command", "commandline": "command",
		"command_line": "command", "input": "command", "code": "command",
	},
	"read_file": {
		"file": "path", "filename": "path", "filepath": "path",
		"file_path": "path", "name": "path", "input": "path",
	},
	"write_file": {
		"file": "path", "filename": "path", "filepath": "path",
		"file_path": "path", "name": "path",
		"text": "content", "data": "content", "body": "content",
		"contents": "content", "file_content": "content",
		"filecontent": "content",
	},
	"remember": {
		"text": "note", "memo": "note", "content": "note", "fact": "note",
		"message": "note", "value": "note", "input": "note",
	},
	"web_search": {
		"q": "query", "search": "query", "text": "query", "keywords": "query",
		"search_query": "query", "searchquery": "query", "input": "query",
		"n": "count", "num": "count", "limit": "count", "num_results": "count",
	},
	"web_fetch": {
		"link": "url", "uri": "url", "address": "url", "page": "url",
		"website": "url", "href": "url", "input": "url",
		"start": "offset",
	},
}

// singleRequiredArg names the sole required key for tools that take exactly one,
// enabling a last-resort rescue: a model that passes {"foo":"ls"} for exec (any
// stray key) still runs, because there is only one thing it could have meant.
// write_file is intentionally absent — it needs two args, so guessing is unsafe.
var singleRequiredArg = map[string]string{
	"exec":       "command",
	"read_file":  "path",
	"remember":   "note",
	"web_search": "query",
	"web_fetch":  "url",
}

// normalizeKey lowercases and strips non-alphanumeric characters so "run_command",
// "runCommand", and "run command" all collapse to one lookup key.
func normalizeKey(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// normalizeCall maps a possibly-quirky (name, input) onto gcrab's canonical
// schema. It returns the canonical name, a normalized argument map, and whether
// anything was rewritten (for logging/observability). It mutates a copy, never
// the caller's map. Unknown names are returned unchanged so the dispatcher can
// still report "unknown tool".
// NormalizeCall exposes the shim to callers that dispatch tools themselves
// (the public harness package). They must gate on the call that will actually
// RUN, not the one the model sent: normalizing afterwards would let a model
// use alias argument keys to slip a call past a gate that inspected the raw
// map and found nothing to object to.
//
// It is idempotent — normalizing an already-canonical call rewrites nothing —
// so a caller may normalize before gating even though the registry normalizes
// again on dispatch.
func NormalizeCall(name string, input map[string]any) (string, map[string]any, bool) {
	return normalizeCall(name, input)
}

func normalizeCall(name string, input map[string]any) (string, map[string]any, bool) {
	changed := false

	canon, ok := toolNameAliases[normalizeKey(name)]
	if !ok {
		canon = name // leave unknown tools to the dispatcher's error path
	} else if canon != name {
		changed = true
	}

	// Copy the input so normalization is side-effect free.
	out := make(map[string]any, len(input))
	for k, v := range input {
		out[k] = v
	}

	if aliases, ok := argAliases[canon]; ok {
		for k, v := range input {
			target, isAlias := aliases[normalizeKey(k)]
			if !isAlias || target == k {
				continue
			}
			// Never clobber a value the model already put under the canonical
			// key; a correct arg always wins over an aliased one.
			if _, exists := out[target]; exists {
				continue
			}
			out[target] = v
			delete(out, k)
			changed = true
		}
	}

	// Single-required-arg rescue: if the one key this tool needs is still
	// absent but exactly one usable scalar value was provided under some other
	// key, adopt it. Bounded to one-arg tools so we never misassign.
	if req, ok := singleRequiredArg[canon]; ok {
		if _, present := out[req]; !present {
			if k, v, n := soleScalar(out); n == 1 {
				out[req] = v
				delete(out, k)
				changed = true
			}
		}
	}

	return canon, out, changed
}

// soleScalar returns the single key/value if the map has exactly one entry whose
// value is a scalar (string/number/bool). n reports how many scalar entries were
// found, so callers can require n==1 before trusting a rescue.
func soleScalar(m map[string]any) (string, any, int) {
	var key string
	var val any
	n := 0
	for k, v := range m {
		switch v.(type) {
		case string, float64, int, int64, bool:
			n++
			key, val = k, v
		}
	}
	return key, val, n
}
