//go:build noexec

// Package tools' exec half, left out of the build.
//
// Built with -tags=noexec, so os/exec is not linked and this binary cannot
// spawn a process. The exec tool is not offered to the model, and a call that
// reaches dispatch anyway — through the local-model shim's "run"/"shell"
// aliases, or a provider replaying an older tool list — is refused here.

package tools

import (
	"context"

	"github.com/gcrab/gcrab/internal/policy"
	"github.com/gcrab/gcrab/internal/provider"
)

const execCompiledIn = false

// execDefs offers nothing: a build that cannot run commands must not advertise
// a tool for running them.
func execDefs() []provider.ToolDef { return nil }

// runExec refuses before consulting the policy engine and before asking anyone.
//
// The ordering matters. Asking an operator to approve a command this binary
// is incapable of running would train them to approve exec prompts that do
// nothing, and the approval would be recorded in the event log as though a
// command had been authorised. A build without exec says so immediately.
func (r *Registry) runExec(_ context.Context, _ string, _ policy.Approver) Result {
	return Result{
		Content: "exec: this build was compiled without exec support (-tags=noexec); no command can be run.",
		IsError: true,
		Meta:    map[string]any{"decision": "deny", "reason": "exec not compiled in (-tags=noexec)"},
	}
}

// ExecCompiledIn reports whether this build can run commands at all. False in
// a -tags=noexec build, where os/exec is not linked.
func ExecCompiledIn() bool { return execCompiledIn }
