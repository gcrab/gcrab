// Package tools implements gcrab's lean native tool set.
//
// v0.1 ships exactly four tools: exec, read_file, write_file, remember.
// Everything else is the job of MCP servers (v0.5).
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
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gcrab/gcrab/internal/config"
	"github.com/gcrab/gcrab/internal/memory"
	"github.com/gcrab/gcrab/internal/policy"
	"github.com/gcrab/gcrab/internal/provider"
)

// Result of a tool run.
type Result struct {
	Content string
	IsError bool
	// Meta is written to the event log alongside the result.
	Meta map[string]any
}

// Registry holds the tool set and their execution context.
type Registry struct {
	agentCfg config.AgentConfig
	pol      *policy.Engine
	approver policy.Approver
	mem      *memory.Store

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
	return []provider.ToolDef{
		{
			Name:        "exec",
			Description: "Run a shell command on the host. Output is truncated to 8KB. Subject to operator policy; may require approval.",
			InputSchema: obj(map[string]any{"command": str("The shell command to run")}, "command"),
		},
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
	}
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
		return r.remember(memNS, note, ap)
	default:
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

func (r *Registry) runExec(ctx context.Context, command string, ap policy.Approver) Result {
	if strings.TrimSpace(command) == "" {
		return Result{Content: "exec: empty command", IsError: true}
	}
	decision, operatorReason, modelReason := r.pol.CheckExec(command)
	// operatorReason names the matched rule: it goes to the event log and the
	// approval prompt. modelReason is vague on purpose — naming the rule that
	// tripped would give the model a bypass oracle to iterate against.
	meta := map[string]any{"decision": string(decision), "reason": operatorReason}

	switch decision {
	case policy.Deny:
		return Result{Content: "Command denied by policy: " + modelReason, IsError: true, Meta: meta}
	case policy.Ask:
		if ap == nil {
			meta["decision"] = "denied_no_approver"
			meta["reason"] = "exec_mode=ask but no operator approval channel is available"
			return Result{Content: "Command requires operator approval, but no approval channel is available.", IsError: true, Meta: meta}
		}
		if !ap.Approve("exec", command) {
			meta["decision"] = "denied_by_operator"
			return Result{Content: "Command was not approved by the operator.", IsError: true, Meta: meta}
		}
		meta["decision"] = "approved_by_operator"
	}

	out, timedOut, runErr := r.spawn(ctx, command)
	text := truncateUTF8(out, maxToolOutput, "\n[...output truncated at 8KB...]")

	if timedOut {
		meta["timed_out"] = true
		return Result{Content: text + "\n[command timed out and its process group was killed]", IsError: true, Meta: meta}
	}
	if runErr != nil {
		return Result{Content: fmt.Sprintf("%s\n[exit error: %v]", text, runErr), IsError: true, Meta: meta}
	}
	if text == "" {
		text = "[command succeeded with no output]"
	}
	return Result{Content: text, Meta: meta}
}

// spawn runs the command with the four properties that make exec survivable:
// minimal env, own process group, streaming-bounded output, and a timeout that
// actually kills the tree.
func (r *Registry) spawn(ctx context.Context, command string) (out string, timedOut bool, runErr error) {
	timeout := time.Duration(r.pol.TimeoutSeconds()) * time.Second

	// #nosec G204 -- running an operator-supplied shell command IS this tool.
	// Every invocation passes through policy.CheckExec first (deny backstop +
	// RCE-shape detection), then an out-of-band operator approval in ask mode.
	cmd := exec.Command("/bin/sh", "-c", command)
	cmd.Dir = r.ws
	cmd.Env = minimalEnv()
	setProcGroup(cmd)

	// An explicit pipe (an *os.File) is handed straight to the child, so
	// os/exec does NOT spawn an internal copier that Wait() would block on.
	// With cmd.Stdout as a plain io.Writer, a backgrounded grandchild holding
	// the write end kept Wait() blocked long past the timeout.
	pr, pw, err := os.Pipe()
	if err != nil {
		return "", false, err
	}
	cmd.Stdout = pw
	cmd.Stderr = pw

	if err := cmd.Start(); err != nil {
		_ = pw.Close()
		_ = pr.Close()
		return "", false, err
	}
	_ = pw.Close() // parent drops its copy; only the child holds the write end now

	var buf bytes.Buffer
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		// Bound what we keep, then drain so the child never blocks on a full pipe.
		_, _ = io.CopyN(&buf, pr, maxToolOutput+1)
		_, _ = io.Copy(io.Discard, pr)
	}()

	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()

	select {
	case runErr = <-waitDone:
	case <-ctx.Done():
		timedOut = true
		killProcGroup(cmd)
		<-waitDone
	case <-time.After(timeout):
		timedOut = true
		killProcGroup(cmd)
		<-waitDone
	}

	// Always reap the group: a command that backgrounded a child and exited
	// cleanly must not leave it running.
	killProcGroup(cmd)

	// Closing the read end unblocks the reader even when a surviving
	// grandchild still holds the write end.
	_ = pr.Close()
	<-readDone

	return buf.String(), timedOut, runErr
}

// minimalEnv is the entire environment a command sees. The agent's own
// credentials (OPENROUTER_API_KEY, ANTHROPIC_API_KEY, GCRAB_TELEGRAM_BOT_TOKEN,
// …) are injected by systemd into gcrab's process and must never be inherited:
// otherwise `env` is a one-line key exfiltration.
func minimalEnv() []string {
	keep := []string{"PATH", "HOME", "LANG", "LC_ALL", "TZ", "TERM"}
	env := make([]string, 0, len(keep)+1)
	for _, k := range keep {
		if v, ok := os.LookupEnv(k); ok && v != "" {
			env = append(env, k+"="+v)
		}
	}
	if os.Getenv("PATH") == "" {
		env = append(env, "PATH=/usr/local/bin:/usr/bin:/bin")
	}
	env = append(env, "GCRAB_TOOL=1")
	return env
}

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
func (r *Registry) remember(ns, note string, ap policy.Approver) Result {
	if strings.TrimSpace(note) == "" {
		return Result{Content: "remember: empty note", IsError: true}
	}

	decision, reason := r.pol.CheckMemory()
	meta := map[string]any{"decision": string(decision), "reason": reason}
	switch decision {
	case policy.Deny:
		return Result{Content: "remember: denied by policy.", IsError: true, Meta: meta}
	case policy.Ask:
		if ap == nil {
			meta["decision"] = "denied_no_approver"
			meta["reason"] = "memory_mode=ask but no operator approval channel is available"
			return Result{Content: "remember: requires operator approval, but no approval channel is available.", IsError: true, Meta: meta}
		}
		if !ap.Approve("remember", note) {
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
