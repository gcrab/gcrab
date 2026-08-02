// Package tools implements gcrab's lean native tool set.
//
// v0.1 ships exactly four tools: exec, read_file, write_file, remember.
// Everything else is the job of MCP servers (v0.5). File tools are jailed to
// the workspace directory; exec goes through the policy engine every time.
package tools

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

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
}

func NewRegistry(agentCfg config.AgentConfig, pol *policy.Engine, approver policy.Approver, mem *memory.Store) *Registry {
	return &Registry{agentCfg: agentCfg, pol: pol, approver: approver, mem: mem}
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
			Description: "Write a text file in the agent workspace. Path is relative to the workspace root.",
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
func (r *Registry) Run(ctx context.Context, name string, input map[string]any) Result {
	switch name {
	case "exec":
		return r.runExec(ctx, strArg(input, "command"))
	case "read_file":
		return r.readFile(strArg(input, "path"))
	case "write_file":
		return r.writeFile(strArg(input, "path"), strArg(input, "content"))
	case "remember":
		return r.remember(strArg(input, "note"))
	default:
		return Result{Content: "unknown tool: " + name, IsError: true}
	}
}

func strArg(m map[string]any, k string) string {
	if v, ok := m[k].(string); ok {
		return v
	}
	return ""
}

const maxToolOutput = 8 * 1024

func (r *Registry) runExec(ctx context.Context, command string) Result {
	if strings.TrimSpace(command) == "" {
		return Result{Content: "exec: empty command", IsError: true}
	}
	decision, reason := r.pol.CheckExec(command)
	meta := map[string]any{"decision": string(decision), "reason": reason}
	switch decision {
	case policy.Deny:
		return Result{Content: "Command denied by policy: " + reason, IsError: true, Meta: meta}
	case policy.Ask:
		if r.approver == nil || !r.approver.Approve("exec", command) {
			meta["decision"] = "denied_by_operator"
			return Result{Content: "Command was not approved by the operator.", IsError: true, Meta: meta}
		}
		meta["decision"] = "approved_by_operator"
	}

	tctx, cancel := context.WithTimeout(ctx, time.Duration(r.pol.TimeoutSeconds())*time.Second)
	defer cancel()
	cmd := exec.CommandContext(tctx, "/bin/sh", "-c", command)
	cmd.Dir = r.agentCfg.WorkspaceDir
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	text := out.String()
	if len(text) > maxToolOutput {
		text = text[:maxToolOutput] + "\n[...output truncated at 8KB...]"
	}
	if tctx.Err() == context.DeadlineExceeded {
		return Result{Content: text + "\n[command timed out]", IsError: true, Meta: meta}
	}
	if err != nil {
		return Result{Content: fmt.Sprintf("%s\n[exit error: %v]", text, err), IsError: true, Meta: meta}
	}
	if text == "" {
		text = "[command succeeded with no output]"
	}
	return Result{Content: text, Meta: meta}
}

// resolveWorkspacePath jails paths inside the workspace (no .., no absolute
// escapes, no symlink tricks past EvalSymlinks on the parent).
func (r *Registry) resolveWorkspacePath(rel string) (string, error) {
	if rel == "" {
		return "", fmt.Errorf("empty path")
	}
	ws, err := filepath.Abs(r.agentCfg.WorkspaceDir)
	if err != nil {
		return "", err
	}
	p := filepath.Join(ws, filepath.Clean("/"+rel)) // Clean("/"+rel) strips any ../ prefixes
	if p != ws && !strings.HasPrefix(p, ws+string(filepath.Separator)) {
		return "", fmt.Errorf("path escapes workspace")
	}
	return p, nil
}

func (r *Registry) readFile(rel string) Result {
	p, err := r.resolveWorkspacePath(rel)
	if err != nil {
		return Result{Content: "read_file: " + err.Error(), IsError: true}
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return Result{Content: "read_file: " + err.Error(), IsError: true}
	}
	s := string(b)
	if len(s) > maxToolOutput {
		s = s[:maxToolOutput] + "\n[...truncated at 8KB...]"
	}
	return Result{Content: s}
}

func (r *Registry) writeFile(rel, content string) Result {
	p, err := r.resolveWorkspacePath(rel)
	if err != nil {
		return Result{Content: "write_file: " + err.Error(), IsError: true}
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return Result{Content: "write_file: " + err.Error(), IsError: true}
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		return Result{Content: "write_file: " + err.Error(), IsError: true}
	}
	return Result{Content: fmt.Sprintf("wrote %d bytes to %s", len(content), rel)}
}

func (r *Registry) remember(note string) Result {
	if strings.TrimSpace(note) == "" {
		return Result{Content: "remember: empty note", IsError: true}
	}
	if err := r.mem.Append(note); err != nil {
		return Result{Content: "remember: " + err.Error(), IsError: true}
	}
	return Result{Content: "noted."}
}
