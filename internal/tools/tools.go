// Package tools implements gcrab's lean native tool set.
//
// Four core tools are always present: exec, read_file, write_file, remember.
// Two web tools, web_search and web_fetch, exist only when the operator turns
// them on (see web.go). Everything else is the job of MCP servers, whose
// tools are offered only when the operator turns that on and lists them
// (see mcp.go).
//
// Two boundaries matter here and both are enforced structurally, not by
// convention:
//
//   - The workspace jail. File tools resolve paths inside WorkspaceDir and
//     REFUSE any symlink component. Lexical cleaning alone is not enough: a
//     planted symlink is a jail escape, so symlinks are rejected outright
//     rather than resolved-and-hoped-about. Opens additionally use O_NOFOLLOW
//     to close the check-then-open race.
//   - exec. Every invocation goes through the policy engine first, runs with a
//     minimal environment (never the agent's own API keys), in its own process
//     group so the timeout can kill the whole tree, with output bounded as it
//     streams rather than after the fact.
package tools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/gcrab/gcrab/internal/config"
	"github.com/gcrab/gcrab/internal/mcp"
	"github.com/gcrab/gcrab/internal/memory"
	"github.com/gcrab/gcrab/internal/policy"
	"github.com/gcrab/gcrab/internal/provider"
)

// Result of a tool run.
type Result struct {
	Content string
	IsError bool
	// Untrusted marks a result shaped by a third party (a web page, search
	// results, or the error a remote server caused). The kernel taints the
	// rest of the turn when it sees one; see taint.go.
	Untrusted bool
	// Meta is written to the event log alongside the result.
	Meta map[string]any
}

// Registry holds the tool set and their execution context.
type Registry struct {
	agentCfg config.AgentConfig
	pol      *policy.Engine
	approver policy.Approver
	mem      *memory.Store

	// web is nil unless EnableWeb was called; searchMeter is its spend brake.
	web         WebBackend
	searchMeter SearchMeter

	// mcp is nil unless EnableMCP was called. mcpTools is the offered set,
	// fixed at that point; more keeps long results for mcp_read_more.
	mcp      MCPBackend
	mcpTools map[string]mcp.Tool
	mcpOrder []string
	more     *moreCache

	// ws is the absolute workspace root. It is symlink-resolved once
	// wsResolved is true; until then it is absolute but not canonical,
	// because the directory did not exist when the registry was built.
	wsOnce     sync.Once
	wsMu       sync.RWMutex
	ws         string
	wsResolved bool
}

// root returns the canonical workspace root, creating and resolving it on
// first use if the constructor could not.
//
// Containment is a prefix comparison against this value, so it must be the
// real path. A root left unresolved lets a symlinked workspace parent place
// the "contained" subtree somewhere else entirely.
func (r *Registry) root() string {
	r.wsMu.RLock()
	if r.wsResolved {
		defer r.wsMu.RUnlock()
		return r.ws
	}
	r.wsMu.RUnlock()

	r.wsOnce.Do(func() {
		r.wsMu.Lock()
		defer r.wsMu.Unlock()
		// Create it so there is something to resolve. 0700: the workspace holds
		// agent scratch, and on a shared host it is not other users' business.
		if err := os.MkdirAll(r.ws, 0o700); err != nil {
			return // leave unresolved; the write itself will fail and report why
		}
		if resolved, err := filepath.EvalSymlinks(r.ws); err == nil {
			r.ws = resolved
			r.wsResolved = true
		}
	})

	r.wsMu.RLock()
	defer r.wsMu.RUnlock()
	return r.ws
}

func NewRegistry(agentCfg config.AgentConfig, pol *policy.Engine, approver policy.Approver, mem *memory.Store) *Registry {
	ws, err := filepath.Abs(agentCfg.WorkspaceDir)
	if err != nil {
		ws = agentCfg.WorkspaceDir
	}
	// Resolve the root itself: the operator's own path may legitimately
	// traverse a symlink (e.g. /home -> /System/Volumes/Data/home on macOS).
	// Everything below the root is then required to be symlink-free.
	//
	// EvalSymlinks fails when the workspace does not exist yet. `gcrab run`
	// creates it before building the registry, but an embedder using the public
	// API need not, and an unresolved root makes the lexical containment check
	// compare against a path that is not the real root. So resolution is also
	// retried on first use; see root().
	if resolved, err := filepath.EvalSymlinks(ws); err == nil {
		ws = resolved
		return &Registry{agentCfg: agentCfg, pol: pol, approver: approver, mem: mem, ws: ws, wsResolved: true}
	}
	return &Registry{agentCfg: agentCfg, pol: pol, approver: approver, mem: mem, ws: ws}
}

// Defs returns tool definitions for the provider.
func (r *Registry) Defs() []provider.ToolDef {
	str := func(desc string) map[string]any {
		return map[string]any{"type": "string", "description": desc}
	}
	obj := func(props map[string]any, required ...string) map[string]any {
		return map[string]any{"type": "object", "properties": props, "required": required}
	}
	// exec comes from execDefs so a -tags=noexec build offers nothing for it.
	// The web tools come from webDefs so they are offered only when the
	// operator turned them on.
	defs := append(execDefs(), []provider.ToolDef{
		{
			Name:        "read_file",
			Description: "Read a text file from the agent workspace. Path is relative to the workspace root.",
			InputSchema: obj(map[string]any{"path": str("Relative path within the workspace")}, "path"),
		},
		{
			Name:        "write_file",
			Description: "Write a text file in the agent workspace. Path is relative to the workspace root. Content over 1MB is refused, not truncated.",
			InputSchema: obj(map[string]any{"path": str("Relative path within the workspace"), "content": str("File content")}, "path", "content"),
		},
		{
			Name:        "remember",
			Description: "Append a short durable note to persistent memory (plaintext MEMORY.md, bounded size). Use sparingly for facts worth keeping across sessions.",
			InputSchema: obj(map[string]any{"note": str("The note to remember (one or two sentences)")}, "note"),
		},
	}...)
	defs = append(defs, r.webDefs()...)
	return append(defs, r.mcpDefs()...)
}

// Run executes a tool call.
//
// Arguments are type-checked rather than coerced. A model that sends
// {"content": {...}} for write_file previously had the object silently become
// "" and TRUNCATE the target file to zero bytes while reporting success.
func (r *Registry) Run(ctx context.Context, name string, input map[string]any) Result {
	return r.RunWith(ctx, name, input, nil, "")
}

// RunWith executes a tool call using a turn-scoped approver and memory namespace.
//
// Channels that serve multiple conversations (Telegram) must bind approval to
// the chat that made the request; a registry-wide approver forced them to keep
// a mutable "current chat", which misrouted prompts under concurrency. memNS
// isolates `remember` per conversation so projects don't cross-contaminate.
func (r *Registry) RunWith(ctx context.Context, name string, input map[string]any, ap policy.Approver, memNS string) Result {
	if ap == nil {
		ap = r.approver
	}
	// Local-model shim: absorb common tool-name / argument-key quirks (e.g.
	// cmd→command) so a small self-hosted model doesn't need manual patching.
	// Correct calls pass through unchanged. The rewrite is surfaced in Meta so
	// the event log records that normalization happened.
	var shimMeta map[string]any
	if canon, norm, changed := normalizeCall(name, input); changed {
		shimMeta = map[string]any{"shim": "normalized", "shim_from": name}
		name, input = canon, norm
	}
	res := r.dispatch(ctx, name, input, ap, memNS)
	if shimMeta != nil {
		if res.Meta == nil {
			res.Meta = map[string]any{}
		}
		for k, v := range shimMeta {
			res.Meta[k] = v
		}
	}
	return res
}

func (r *Registry) dispatch(ctx context.Context, name string, input map[string]any, ap policy.Approver, memNS string) Result {
	switch name {
	case "exec":
		cmd, err := strArg(input, "command")
		if err != nil {
			return argErr(err)
		}
		return r.runExec(ctx, cmd, ap)
	case "read_file":
		p, err := strArg(input, "path")
		if err != nil {
			return argErr(err)
		}
		return r.readFile(p)
	case "write_file":
		p, err := strArg(input, "path")
		if err != nil {
			return argErr(err)
		}
		content, err := strArg(input, "content")
		if err != nil {
			return argErr(err)
		}
		return r.writeFile(p, content)
	case "remember":
		note, err := strArg(input, "note")
		if err != nil {
			return argErr(err)
		}
		return r.remember(ctx, memNS, note, ap)
	case "web_fetch":
		u, err := strArg(input, "url")
		if err != nil {
			return argErr(err)
		}
		offset, err := intArg(input, "offset", 0)
		if err != nil {
			return argErr(err)
		}
		return r.webFetch(ctx, u, offset, ap)
	case "web_search":
		q, err := strArg(input, "query")
		if err != nil {
			return argErr(err)
		}
		count, err := intArg(input, "count", 0)
		if err != nil {
			return argErr(err)
		}
		return r.webSearch(ctx, q, count, ap)
	case moreTool:
		id, err := strArg(input, "id")
		if err != nil {
			return argErr(err)
		}
		offset, err := intArg(input, "offset", 0)
		if err != nil {
			return argErr(err)
		}
		return r.mcpReadMore(id, offset)
	default:
		if strings.HasPrefix(name, "mcp__") {
			return r.mcpCall(ctx, name, input, ap)
		}
		return Result{Content: "unknown tool: " + name, IsError: true}
	}
}

func argErr(err error) Result {
	return Result{Content: "invalid arguments: " + err.Error(), IsError: true,
		Meta: map[string]any{"decision": "rejected_bad_arguments"}}
}

// strArg requires the argument to be present and a string.
func strArg(m map[string]any, k string) (string, error) {
	v, ok := m[k]
	if !ok || v == nil {
		return "", fmt.Errorf("missing required argument %q", k)
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("argument %q must be a string, got %T", k, v)
	}
	return s, nil
}

const maxToolOutput = 8 * 1024

// maxWriteFile bounds write_file. Unlike read_file and exec output, an
// oversized WRITE must never be truncated: a half-written file reported as
// success is silent corruption, and the model has no way to tell. It is also
// the only tool that can consume unbounded disk, which on a shared host is a
// denial of service against every other service on the box.
const maxWriteFile = 1 << 20 // 1 MiB

var errEscape = errors.New("path escapes workspace")

// resolveWorkspacePath jails a relative path inside the workspace.
//
// Two independent checks, because either alone is insufficient:
//  1. Lexical: Clean("/"+rel) strips ../ prefixes, then the result must sit
//     under the workspace root (compared WITH a trailing separator, so
//     /ws-evil does not pass as /ws).
//  2. Physical: no component of the path may be a symlink. Resolving symlinks
//     and re-checking would still race; refusing them is simpler and total.
//     The workspace is agent scratch space — a symlink in it is an attack, not
//     a workflow.
func (r *Registry) resolveWorkspacePath(rel string) (string, error) {
	if rel == "" {
		return "", fmt.Errorf("empty path")
	}
	if strings.ContainsRune(rel, 0) {
		return "", fmt.Errorf("path contains NUL")
	}
	ws := r.root()
	clean := filepath.Join(ws, filepath.Clean("/"+rel))
	if clean != ws && !strings.HasPrefix(clean, ws+string(filepath.Separator)) {
		return "", errEscape
	}

	rest := strings.TrimPrefix(strings.TrimPrefix(clean, ws), string(filepath.Separator))
	cur := ws
	for _, part := range strings.Split(rest, string(filepath.Separator)) {
		if part == "" {
			continue
		}
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		if err != nil {
			if os.IsNotExist(err) {
				continue // not created yet; nothing to follow
			}
			return "", err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("%w: %q is a symlink and gcrab does not follow symlinks out of the workspace", errEscape, part)
		}
	}
	return clean, nil
}

func (r *Registry) readFile(rel string) Result {
	p, err := r.resolveWorkspacePath(rel)
	if err != nil {
		return Result{Content: "read_file: " + err.Error(), IsError: true}
	}
	// #nosec G304 -- path is jailed by resolveWorkspacePath (lexical containment
	// + no symlink components) and opened with O_NOFOLLOW.
	f, err := os.OpenFile(p, os.O_RDONLY|oNoFollow, 0)
	if err != nil {
		return Result{Content: "read_file: " + err.Error(), IsError: true}
	}
	defer f.Close()
	// Bounded read: a huge file must not be pulled entirely into memory just to
	// be cut to 8KB afterwards.
	var buf bytes.Buffer
	if _, err := io.CopyN(&buf, f, maxToolOutput+1); err != nil && err != io.EOF {
		return Result{Content: "read_file: " + err.Error(), IsError: true}
	}
	return Result{Content: truncateUTF8(buf.String(), maxToolOutput, "\n[...truncated at 8KB...]")}
}

func (r *Registry) writeFile(rel, content string) Result {
	// Refuse oversized writes BEFORE touching the filesystem: before MkdirAll,
	// so a doomed write leaves no directories behind, and above all before the
	// O_TRUNC open, so an existing file is not emptied by a write that is then
	// rejected. Refusing rather than truncating is deliberate — a silently
	// shortened file reported as "wrote N bytes" is corruption the model cannot
	// detect and the operator has no reason to suspect.
	if len(content) > maxWriteFile {
		return Result{
			Content: fmt.Sprintf("write_file: refused: %d bytes exceeds the %d-byte limit; the file was NOT modified. Write less, or split it across files.",
				len(content), maxWriteFile),
			IsError: true,
			Meta:    map[string]any{"decision": "rejected_too_large", "bytes": len(content), "limit": maxWriteFile},
		}
	}
	p, err := r.resolveWorkspacePath(rel)
	if err != nil {
		return Result{Content: "write_file: " + err.Error(), IsError: true}
	}
	if dir := filepath.Dir(p); dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return Result{Content: "write_file: " + err.Error(), IsError: true}
		}
		// MkdirAll may have created intermediate components; re-verify that no
		// symlink appeared along the way before opening the target.
		if _, err := r.resolveWorkspacePath(rel); err != nil {
			return Result{Content: "write_file: " + err.Error(), IsError: true}
		}
	}
	// #nosec G304 -- path is jailed by resolveWorkspacePath and re-verified
	// after MkdirAll; opened with O_NOFOLLOW.
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|oNoFollow, 0o600)
	if err != nil {
		return Result{Content: "write_file: " + err.Error(), IsError: true}
	}
	defer f.Close()
	if _, err := f.WriteString(content); err != nil {
		return Result{Content: "write_file: " + err.Error(), IsError: true}
	}
	return Result{Content: fmt.Sprintf("wrote %d bytes to %s", len(content), rel)}
}

// remember appends a note to the namespace's memory, subject to
// policy.memory_mode.
//
// The gate exists because memory is the model's only durable write channel: a
// note is re-injected into the system prompt of every later turn in this
// namespace, so one write made under a prompt injection outlives the content
// that caused it. The approval detail is the note itself, so an operator in
// ask mode sees exactly what would be persisted.
func (r *Registry) remember(ctx context.Context, ns, note string, ap policy.Approver) Result {
	if strings.TrimSpace(note) == "" {
		return Result{Content: "remember: empty note", IsError: true}
	}

	decision, reason := r.pol.CheckMemory()
	action := "remember"
	// The taint rule: once untrusted content is in the turn, a durable write
	// needs a person. A note outlives the page that asked for it.
	if decision == policy.Allow && Tainted(ctx) {
		decision = policy.Ask
		reason += "; escalated to ask: untrusted content entered this turn"
		action = taintedAction("remember")
	}
	meta := map[string]any{"decision": string(decision), "reason": reason}
	switch decision {
	case policy.Deny:
		return Result{Content: "remember: denied by policy.", IsError: true, Meta: meta}
	case policy.Ask:
		if ap == nil {
			meta["decision"] = "denied_no_approver"
			meta["reason"] = "memory_mode=ask but no operator approval channel is available"
			if action != "remember" {
				meta["reason"] = reason + ", but no operator approval channel is available"
			}
			return Result{Content: "remember: requires operator approval, but no approval channel is available.", IsError: true, Meta: meta}
		}
		if !ap.Approve(action, note) {
			meta["decision"] = "denied_by_operator"
			return Result{Content: "remember: not approved by the operator.", IsError: true, Meta: meta}
		}
		meta["decision"] = "approved_by_operator"
	}

	path, err := r.mem.AppendNote(ns, note)
	if err != nil {
		return Result{Content: "remember: " + err.Error(), IsError: true, Meta: meta}
	}
	// One note, one file. Nothing is evicted to make room for it, so a new
	// note never costs an old one — which is what the byte-capped rollup did.
	meta["note_file"] = filepath.Base(path)
	return Result{Content: "noted.", Meta: meta}
}

// truncateUTF8 cuts s to at most n bytes WITHOUT splitting a rune, then appends
// note. Byte slicing produced invalid UTF-8 that surfaced as replacement
// characters in prompts and could make Telegram reject a chunk.
func truncateUTF8(s string, n int, note string) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	// Guard against a malformed tail leaving a partial rune at the boundary.
	for cut > 0 {
		if r, size := utf8.DecodeLastRuneInString(s[:cut]); r == utf8.RuneError && size <= 1 {
			cut--
			continue
		}
		break
	}
	return s[:cut] + note
}
