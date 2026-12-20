package harness

import (
	"context"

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

func (b *builtin) bind(mem *memory.Store, memMax int) {
	b.reg = b.registry(mem, memMax)
	b.bound = true
}

func (b *builtin) Def() ToolDef { return b.def }

func (b *builtin) Run(ctx context.Context, input map[string]any, ap Approver) Result {
	if b.name == "remember" && (!b.bound || memNSFrom(ctx) == "") {
		return Result{Content: "remember: only works inside an Agent", IsError: true}
	}
	r := b.reg.RunWith(ctx, b.name, input, refuseAll{}, memNSFrom(ctx))
	return Result{Content: r.Content, IsError: r.IsError, Meta: r.Meta}
}
