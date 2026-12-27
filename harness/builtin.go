package harness

import (
	"context"
	"strconv"

	"github.com/gcrab/gcrab/internal/config"
	"github.com/gcrab/gcrab/internal/memory"
	"github.com/gcrab/gcrab/internal/policy"
	"github.com/gcrab/gcrab/internal/tools"
)

// builtin exposes one of gcrab's own tools with its protections intact. It is
// bound to the agent's memory store when the Agent is built.
type builtin struct {
	name      string
	workspace string
	def       ToolDef
	reg       *tools.Registry
	bound     bool
	memMode   string // "allow" | "ask" | "deny"; set by bind
}

// Unwrapper is implemented by a wrapper around a Tool (logging, metrics,
// timeouts). A wrapper of a built-in MUST implement it; without it the harness
// treats the wrapper as a custom tool and skips normalisation and MemoryMode.
type Unwrapper interface{ Unwrap() Tool }

// asBuiltin follows Unwrap until it finds one of gcrab's own tools. The depth
// limit stops a wrapper that returns itself from looping forever.
func asBuiltin(t Tool) (*builtin, bool) {
	for i := 0; i < 16 && t != nil; i++ {
		if b, ok := t.(*builtin); ok {
			return b, true
		}
		u, ok := t.(Unwrapper)
		if !ok {
			break
		}
		t = u.Unwrap()
	}
	return nil, false
}

// ReadFileTool is gcrab's read_file, jailed to workspace: paths are relative,
// and any symlink or path that leaves the workspace is refused.
func ReadFileTool(workspace string) Tool { return newBuiltin("read_file", workspace) }

// WriteFileTool is gcrab's write_file, jailed to workspace the same way.
func WriteFileTool(workspace string) Tool { return newBuiltin("write_file", workspace) }

// RememberTool is gcrab's remember: a short note appended to the agent's
// capped, per-session memory (or the shared MemoryNamespace).
func RememberTool() Tool { return newBuiltin("remember", "") }

// WorkspaceTools returns read_file and write_file for one workspace.
func WorkspaceTools(workspace string) []Tool {
	return []Tool{ReadFileTool(workspace), WriteFileTool(workspace)}
}

func newBuiltin(name, workspace string) *builtin {
	b := &builtin{name: name, workspace: workspace}
	b.reg = b.registry(nil, 0)
	for _, d := range b.reg.Defs() {
		if d.Name == name {
			b.def = d
		}
	}
	return b
}

func (b *builtin) registry(mem *memory.Store, memMax int) *tools.Registry {
	cfg := config.AgentConfig{WorkspaceDir: b.workspace, MemoryMaxBytes: memMax}
	// exec is never dispatched through a builtin, so its policy is set to deny
	// as a second lock.
	pol := policy.New(config.PolicyConfig{ExecMode: "deny"})
	return tools.NewRegistry(cfg, pol, refuseAll{}, mem)
}

func (b *builtin) bind(mem *memory.Store, memMax int, memMode string) {
	b.reg = b.registry(mem, memMax)
	b.bound = true
	b.memMode = memMode
}

func (b *builtin) Def() ToolDef { return b.def }

func (b *builtin) Run(ctx context.Context, input map[string]any, ap Approver) Result {
	if b.name == "remember" && (!b.bound || memNSFrom(ctx) == "") {
		return Result{Content: "remember: only works inside an Agent", IsError: true}
	}
	var memMeta map[string]any
	if b.name == "remember" {
		res, meta, ok := b.checkMemory(input, ap)
		if !ok {
			return res
		}
		memMeta = meta
	}
	// The turn's approver is passed through, not replaced with a refusal: a
	// builtin that needs a person's yes must be able to reach the person the
	// embedder routed this turn to.
	if ap == nil {
		ap = refuseAll{}
	}
	r := b.reg.RunWith(ctx, b.name, input, ap, memNSFrom(ctx))
	out := Result{Content: r.Content, IsError: r.IsError, Meta: r.Meta}
	if memMeta != nil {
		if out.Meta == nil {
			out.Meta = map[string]any{}
		}
		for k, v := range memMeta {
			out.Meta[k] = v
		}
	}
	return out
}

// checkMemory applies Options.MemoryMode to one remember call. ok is false
// when the call must not run, and res is then the refusal.
//
// Memory is the model's only durable write: a note lands in the system prompt
// of every later turn in its namespace, long after whatever prompted it has
// gone. In ask mode the approver is shown the note itself, and a note that
// cannot be shown in full is refused rather than asked about, for the same
// reason the gate refuses an undisplayable call.
func (b *builtin) checkMemory(input map[string]any, ap Approver) (res Result, meta map[string]any, ok bool) {
	switch b.memMode {
	case "deny":
		return Result{Content: "remember: denied by policy.", IsError: true,
			Meta: map[string]any{"memory_decision": "deny", "memory_reason": "MemoryMode=deny"}}, nil, false
	case "ask":
		_, norm, _ := tools.NormalizeCall("remember", input)
		note, _ := norm["note"].(string)
		meta = map[string]any{"memory_reason": "MemoryMode=ask"}
		shown := strconv.Quote(note)
		if len(note) > maxApprovalValue || len(shown) > maxApprovalDetail {
			meta["memory_decision"] = "ask_refused_undisplayable"
			return Result{Content: "remember: refused — the note is too long to show in full, so it cannot be approved.",
				IsError: true, Meta: meta}, nil, false
		}
		if ap == nil {
			meta["memory_decision"] = "denied_no_approver"
			return Result{Content: "remember: requires approval, but no approver is available.",
				IsError: true, Meta: meta}, nil, false
		}
		if !ap.Approve("remember", shown) {
			meta["memory_decision"] = "ask_refused"
			return Result{Content: "remember: not approved.", IsError: true, Meta: meta}, nil, false
		}
		meta["memory_decision"] = "ask_approved"
		return Result{}, meta, true
	default:
		return Result{}, nil, true
	}
}
