//go:build noexec

package tools

import (
	"context"
	"strings"
	"testing"

	"github.com/gcrab/gcrab/internal/config"
	"github.com/gcrab/gcrab/internal/memory"
	"github.com/gcrab/gcrab/internal/policy"
)

// recordingApprover fails the test if it is ever consulted: a build that
// cannot run a command must not ask anyone for permission to run one.
type recordingApprover struct{ asked []string }

func (a *recordingApprover) Approve(tool, detail string) bool {
	a.asked = append(a.asked, tool+": "+detail)
	return true
}

// permissiveRegistry is the worst case for a noexec build: policy says allow,
// and an approver stands ready to say yes to anything.
func permissiveRegistry(t *testing.T, ap policy.Approver) *Registry {
	t.Helper()
	cfg := config.Default()
	cfg.Agent.WorkspaceDir = t.TempDir()
	cfg.Policy.ExecMode = "allow"
	return NewRegistry(cfg.Agent, policy.New(cfg.Policy), ap, memStoreFor(t))
}

func TestNoexecBuildDoesNotOfferExec(t *testing.T) {
	if ExecCompiledIn() {
		t.Fatal("ExecCompiledIn() is true in a -tags=noexec build")
	}
	r := permissiveRegistry(t, nil)
	for _, d := range r.Defs() {
		if d.Name == "exec" {
			t.Error("a build without exec still advertises the exec tool to the model")
		}
	}
	if len(r.Defs()) == 0 {
		t.Error("the other tools disappeared along with exec")
	}
}

// exec_mode=allow must not resurrect it. This is the whole point of the split:
// the guarantee is link-time, not a policy setting.
func TestNoexecRefusesEvenWhenPolicyAllows(t *testing.T) {
	ap := &recordingApprover{}
	r := permissiveRegistry(t, ap)

	res := r.RunWith(context.Background(), "exec", map[string]any{"command": "echo hello"}, ap, "ns")
	if !res.IsError {
		t.Fatalf("exec must be refused in a noexec build, got %q", res.Content)
	}
	if !strings.Contains(res.Content, "noexec") {
		t.Errorf("the refusal must say why; got %q", res.Content)
	}
	if got := res.Meta["decision"]; got != "deny" {
		t.Errorf("decision = %v, want deny (the event log has to show the refusal)", got)
	}
	// Refused before anyone was asked: an approval for a command that cannot
	// run would be a false record of authorisation.
	if len(ap.asked) != 0 {
		t.Errorf("the approver was consulted for a command that cannot run: %v", ap.asked)
	}
}

// The local-model shim maps "run" and "shell" onto exec. Those aliases must
// reach the same refusal, not an "unknown tool" that hides the reason.
func TestNoexecRefusesTheShimAliases(t *testing.T) {
	ap := &recordingApprover{}
	r := permissiveRegistry(t, ap)
	for _, name := range []string{"run", "shell", "bash", "sh"} {
		res := r.RunWith(context.Background(), name, map[string]any{"command": "echo hello"}, ap, "ns")
		if !res.IsError {
			t.Errorf("%q ran in a noexec build: %q", name, res.Content)
			continue
		}
		if !strings.Contains(res.Content, "noexec") && !strings.Contains(res.Content, "unknown tool") {
			t.Errorf("%q gave an unhelpful refusal: %q", name, res.Content)
		}
	}
	if len(ap.asked) != 0 {
		t.Errorf("the approver was consulted via an alias: %v", ap.asked)
	}
}

// The file tools and memory must still work: noexec removes exec, not the agent.
func TestNoexecKeepsTheOtherTools(t *testing.T) {
	r := permissiveRegistry(t, nil)
	if res := r.Run(context.Background(), "write_file", map[string]any{"path": "a.txt", "content": "hi"}); res.IsError {
		t.Fatalf("write_file broke under noexec: %q", res.Content)
	}
	if res := r.Run(context.Background(), "read_file", map[string]any{"path": "a.txt"}); res.IsError || res.Content != "hi" {
		t.Fatalf("read_file broke under noexec: %+v", res)
	}
}

func memStoreFor(t *testing.T) *memory.Store {
	t.Helper()
	return memory.New(t.TempDir(), 4096)
}
