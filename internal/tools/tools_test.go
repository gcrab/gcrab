package tools

import (
	"context"
	"strings"
	"testing"

	"github.com/gcrab/gcrab/internal/config"
	"github.com/gcrab/gcrab/internal/memory"
	"github.com/gcrab/gcrab/internal/policy"
)

func testRegistry(t *testing.T) *Registry {
	t.Helper()
	ws := t.TempDir()
	cfg := config.Default()
	cfg.Agent.WorkspaceDir = ws
	mem := memory.New(t.TempDir(), 1024)
	return NewRegistry(cfg.Agent, policy.New(cfg.Policy), nil, mem)
}

func TestWorkspaceJail(t *testing.T) {
	r := testRegistry(t)
	for _, evil := range []string{
		"../../etc/passwd",
		"../../../root/.ssh/id_rsa",
		"a/../../..//etc/shadow",
	} {
		res := r.readFile(evil)
		// Clean("/"+rel) collapses traversal into an in-workspace path, so the
		// read must either fail or resolve inside the jail — never reach /etc.
		if !res.IsError && strings.Contains(res.Content, "root:") {
			t.Fatalf("path escape succeeded for %q", evil)
		}
	}
	// Absolute path must not escape either.
	res := r.readFile("/etc/passwd")
	if !res.IsError && strings.Contains(res.Content, "root:") {
		t.Fatalf("absolute path escaped the workspace jail")
	}
}

func TestWriteReadRoundtrip(t *testing.T) {
	r := testRegistry(t)
	if res := r.writeFile("notes/hello.txt", "hi clay"); res.IsError {
		t.Fatal(res.Content)
	}
	res := r.readFile("notes/hello.txt")
	if res.IsError || res.Content != "hi clay" {
		t.Fatalf("roundtrip failed: %+v", res)
	}
}

func TestMemoryCap(t *testing.T) {
	mem := memory.New(t.TempDir(), 512)
	for i := 0; i < 50; i++ {
		if err := mem.Append("default", strings.Repeat("note ", 10)); err != nil {
			t.Fatal(err)
		}
	}
	if got := len(mem.Read("default")); got > 700 { // cap + trim notice slack
		t.Fatalf("memory exceeded cap: %d bytes", got)
	}
}

// --- remember gate (policy.memory_mode) ---------------------------------
//
// Memory is the model's only durable write channel: a note is re-injected
// into the system prompt of every later turn in its namespace, so a write
// made under a prompt injection outlives the content that caused it.

// yesApprover approves everything and records what it was shown, so the test
// can assert the operator sees the actual note.
type yesApprover struct{ saw []string }

func (a *yesApprover) Approve(_, detail string) bool {
	a.saw = append(a.saw, detail)
	return true
}

type noApprover struct{}

func (noApprover) Approve(string, string) bool { return false }

func rememberRegistry(t *testing.T, mode string, ap policy.Approver) (*Registry, *memory.Store, string) {
	t.Helper()
	cfg := config.Default()
	cfg.Agent.WorkspaceDir = t.TempDir()
	cfg.Policy.MemoryMode = mode
	dataDir := t.TempDir()
	mem := memory.New(dataDir, 4096)
	return NewRegistry(cfg.Agent, policy.New(cfg.Policy), ap, mem), mem, dataDir
}

func TestRememberAllowedByDefault(t *testing.T) {
	// Empty mode is a config written before memory_mode existed.
	r, mem, _ := rememberRegistry(t, "", nil)
	res := r.RunWith(context.Background(), "remember", map[string]any{"note": "kept"}, nil, "ns")
	if res.IsError {
		t.Fatalf("default must stay permissive for existing configs: %q", res.Content)
	}
	if got, _ := mem.Recall("ns", "kept", 4096); !strings.Contains(got, "kept") {
		t.Errorf("note was not written: %q", got)
	}
}

func TestRememberDeniedByPolicy(t *testing.T) {
	r, mem, _ := rememberRegistry(t, "deny", nil)
	res := r.RunWith(context.Background(), "remember", map[string]any{"note": "blocked"}, nil, "ns")
	if !res.IsError {
		t.Fatalf("memory_mode=deny must refuse, got %q", res.Content)
	}
	if got := res.Meta["decision"]; got != "deny" {
		t.Errorf("decision = %v, want deny", got)
	}
	if got, _ := mem.Recall("ns", "blocked", 4096); got != "" {
		t.Errorf("nothing may be written on deny, got %q", got)
	}
}

func TestRememberAskRequiresApproval(t *testing.T) {
	ap := &yesApprover{}
	r, mem, _ := rememberRegistry(t, "ask", ap)
	res := r.RunWith(context.Background(), "remember", map[string]any{"note": "needs a yes"}, ap, "ns")
	if res.IsError {
		t.Fatalf("an approved write must succeed: %q", res.Content)
	}
	if got := res.Meta["decision"]; got != "approved_by_operator" {
		t.Errorf("decision = %v, want approved_by_operator", got)
	}
	// The operator must be shown what would be persisted, not just the tool name.
	if len(ap.saw) != 1 || ap.saw[0] != "needs a yes" {
		t.Errorf("approver was shown %q, want the note itself", ap.saw)
	}
	if got, _ := mem.Recall("ns", "needs a yes", 4096); !strings.Contains(got, "needs a yes") {
		t.Errorf("note was not written: %q", got)
	}
}

func TestRememberAskRefusedWritesNothing(t *testing.T) {
	r, mem, _ := rememberRegistry(t, "ask", noApprover{})
	res := r.RunWith(context.Background(), "remember", map[string]any{"note": "refused"}, noApprover{}, "ns")
	if !res.IsError {
		t.Fatalf("a refused write must fail, got %q", res.Content)
	}
	if got := res.Meta["decision"]; got != "denied_by_operator" {
		t.Errorf("decision = %v, want denied_by_operator", got)
	}
	if got, _ := mem.Recall("ns", "refused", 4096); got != "" {
		t.Errorf("nothing may be written when the operator says no, got %q", got)
	}
}

// ask with no channel to ask on must fail closed, exactly as exec does.
func TestRememberAskWithoutApproverFailsClosed(t *testing.T) {
	r, mem, _ := rememberRegistry(t, "ask", nil)
	res := r.RunWith(context.Background(), "remember", map[string]any{"note": "no channel"}, nil, "ns")
	if !res.IsError {
		t.Fatalf("ask with no approver must fail closed, got %q", res.Content)
	}
	if got := res.Meta["decision"]; got != "denied_no_approver" {
		t.Errorf("decision = %v, want denied_no_approver", got)
	}
	if got, _ := mem.Recall("ns", "no channel", 4096); got != "" {
		t.Errorf("nothing may be written, got %q", got)
	}
}
