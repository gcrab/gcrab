package tools

import (
	"context"
	"testing"

	"github.com/gcrab/gcrab/internal/config"
	"github.com/gcrab/gcrab/internal/memory"
	"github.com/gcrab/gcrab/internal/policy"
)

// execRegistry builds a registry whose exec is allowed without an approver, so
// end-to-end shim tests can actually run a command.
func execRegistry(t *testing.T) *Registry {
	t.Helper()
	cfg := config.Default()
	cfg.Agent.WorkspaceDir = t.TempDir()
	cfg.Policy.ExecMode = "allow"
	mem := memory.New(t.TempDir(), 1024)
	return NewRegistry(cfg.Agent, policy.New(cfg.Policy), nil, mem)
}

// The headline quirk both incumbents force operators to hand-patch: a local
// model emitting `cmd` instead of `command`. gcrab must run it as exec without
// intervention.
func TestShimCmdToCommand(t *testing.T) {
	name, in, changed := normalizeCall("exec", map[string]any{"cmd": "ls -la"})
	if !changed {
		t.Fatal("expected normalization")
	}
	if name != "exec" || in["command"] != "ls -la" {
		t.Fatalf("cmd not normalized to command: %v %v", name, in)
	}
	if _, stale := in["cmd"]; stale {
		t.Fatal("alias key should be removed after remap")
	}
}

func TestShimToolNameAliases(t *testing.T) {
	cases := map[string]string{
		"shell": "exec", "bash": "exec", "run_command": "exec",
		"readFile": "read_file", "cat": "read_file",
		"writeFile": "write_file", "save_file": "write_file",
		"memorize": "remember", "save_memory": "remember",
	}
	for alias, want := range cases {
		got, _, _ := normalizeCall(alias, map[string]any{})
		if got != want {
			t.Errorf("tool name %q → %q, want %q", alias, got, want)
		}
	}
}

// A correct call must be left exactly as-is (changed=false), so the shim never
// rewrites a model that already got it right.
func TestShimLeavesCorrectCallUntouched(t *testing.T) {
	name, in, changed := normalizeCall("write_file", map[string]any{"path": "a.txt", "content": "hi"})
	if changed {
		t.Fatal("correct call should not be marked changed")
	}
	if name != "write_file" || in["path"] != "a.txt" || in["content"] != "hi" {
		t.Fatalf("correct call was altered: %v", in)
	}
}

// A correct canonical arg must win over a simultaneously-present alias — never
// clobber the real value.
func TestShimCanonicalWinsOverAlias(t *testing.T) {
	_, in, _ := normalizeCall("exec", map[string]any{"command": "real", "cmd": "alias"})
	if in["command"] != "real" {
		t.Fatalf("alias clobbered canonical: %v", in)
	}
}

// Single-required-arg rescue: a stray key on a one-arg tool is still runnable
// because there is only one thing it could mean.
func TestShimSingleArgRescue(t *testing.T) {
	_, in, changed := normalizeCall("exec", map[string]any{"whatever": "echo hi"})
	if !changed || in["command"] != "echo hi" {
		t.Fatalf("single-arg rescue failed: %v", in)
	}
}

// write_file needs two args, so it must NOT be rescued from a single stray key —
// guessing which of path/content it meant is unsafe.
func TestShimNoRescueForMultiArg(t *testing.T) {
	_, in, _ := normalizeCall("write_file", map[string]any{"blah": "x"})
	if _, ok := in["path"]; ok {
		t.Fatal("write_file must not be rescued from a single stray key")
	}
}

// Rescue must not fire when the value is a non-scalar (can't confidently adopt a
// nested object as the command).
func TestShimNoRescueForNonScalar(t *testing.T) {
	_, in, _ := normalizeCall("exec", map[string]any{"obj": map[string]any{"nested": 1}})
	if _, ok := in["command"]; ok {
		t.Fatal("rescue should not adopt a non-scalar value")
	}
}

// Unknown tool names pass through unchanged so the dispatcher still reports
// "unknown tool" rather than the shim silently swallowing it.
func TestShimUnknownToolUntouched(t *testing.T) {
	name, _, changed := normalizeCall("frobnicate", map[string]any{})
	if name != "frobnicate" || changed {
		t.Fatalf("unknown tool should pass through: %q changed=%v", name, changed)
	}
}

// End-to-end through the registry: a `cmd`-shaped exec call actually runs and
// its result is tagged as shim-normalized.
func TestShimEndToEndThroughRegistry(t *testing.T) {
	if !ExecCompiledIn() {
		t.Skip("asserts a normalized exec call actually runs; this build leaves exec out (-tags=noexec)")
	}

	r := execRegistry(t)
	res := r.Run(context.Background(), "shell", map[string]any{"cmd": "echo shimmed"})
	if res.IsError {
		t.Fatalf("shimmed exec errored: %s", res.Content)
	}
	if res.Meta["shim"] != "normalized" {
		t.Fatalf("expected shim meta, got %v", res.Meta)
	}
}

// Malformed args are rejected cleanly (clear error, no panic/crash), satisfying
// the "degrades gracefully on malformed calls" acceptance criterion.
func TestShimMalformedRejectedCleanly(t *testing.T) {
	r := execRegistry(t)
	// exec with a non-string command survives normalization (nothing to remap)
	// and is rejected by strArg with a readable message.
	res := r.Run(context.Background(), "exec", map[string]any{"command": 12345})
	if !res.IsError {
		t.Fatal("non-string command should be an error")
	}
}
