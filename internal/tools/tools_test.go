package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

// testRegistryWS is testRegistry plus the workspace root, for tests that have
// to inspect what did or did not land on disk.
func testRegistryWS(t *testing.T) (*Registry, string) {
	t.Helper()
	ws := t.TempDir()
	cfg := config.Default()
	cfg.Agent.WorkspaceDir = ws
	mem := memory.New(t.TempDir(), 1024)
	r := NewRegistry(cfg.Agent, policy.New(cfg.Policy), nil, mem)
	return r, r.root()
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

// --- write_file size cap -----------------------------------------------
//
// write_file is the only tool that can consume unbounded disk, and the only
// one where truncating the payload would be silent corruption rather than a
// visible cut. Both properties are tested, plus the ordering that makes the
// refusal safe: nothing on disk may change.

func TestWriteFileRefusesOversizeContent(t *testing.T) {
	r, ws := testRegistryWS(t)

	res := r.Run(context.Background(), "write_file", map[string]any{
		"path":    "big.txt",
		"content": strings.Repeat("a", maxWriteFile+1),
	})

	if !res.IsError {
		t.Fatalf("a write of maxWriteFile+1 bytes must be refused, got success: %q", res.Content)
	}
	if !strings.Contains(res.Content, "refused") {
		t.Errorf("the refusal must say so plainly; got %q", res.Content)
	}
	if got := res.Meta["decision"]; got != "rejected_too_large" {
		t.Errorf("decision = %v, want rejected_too_large (the event log has to show WHY)", got)
	}
	if _, err := os.Stat(filepath.Join(ws, "big.txt")); !os.IsNotExist(err) {
		t.Errorf("a refused write must not create the file; Stat err = %v", err)
	}
}

func TestWriteFileAtTheLimitStillWorks(t *testing.T) {
	r, ws := testRegistryWS(t)

	res := r.Run(context.Background(), "write_file", map[string]any{
		"path":    "atlimit.txt",
		"content": strings.Repeat("a", maxWriteFile),
	})

	if res.IsError {
		t.Fatalf("exactly maxWriteFile bytes must be allowed; got %q", res.Content)
	}
	fi, err := os.Stat(filepath.Join(ws, "atlimit.txt"))
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if fi.Size() != maxWriteFile {
		t.Errorf("wrote %d bytes, want %d", fi.Size(), maxWriteFile)
	}
}

// The ordering guarantee: an oversized write must be rejected BEFORE the
// O_TRUNC open, so an existing file survives intact. Without this, a model
// could empty any file in the workspace by writing too much to it.
func TestOversizeWriteLeavesExistingFileIntact(t *testing.T) {
	r, ws := testRegistryWS(t)
	target := filepath.Join(ws, "keep.txt")
	const original = "important contents that must survive"
	if err := os.WriteFile(target, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}

	res := r.Run(context.Background(), "write_file", map[string]any{
		"path":    "keep.txt",
		"content": strings.Repeat("b", maxWriteFile+1),
	})
	if !res.IsError {
		t.Fatalf("expected refusal, got %q", res.Content)
	}

	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != original {
		t.Errorf("the existing file was modified by a refused write:\n got %q\nwant %q", got, original)
	}
}

// A refused write must not leave the directory tree it would have needed.
func TestOversizeWriteCreatesNoDirectories(t *testing.T) {
	r, ws := testRegistryWS(t)

	res := r.Run(context.Background(), "write_file", map[string]any{
		"path":    "a/b/c/deep.txt",
		"content": strings.Repeat("c", maxWriteFile+1),
	})
	if !res.IsError {
		t.Fatalf("expected refusal, got %q", res.Content)
	}
	if _, err := os.Stat(filepath.Join(ws, "a")); !os.IsNotExist(err) {
		t.Errorf("a refused write created directories; Stat(a) err = %v", err)
	}
}

// --- workspace root resolution -----------------------------------------
//
// Containment is a prefix comparison against the workspace root, so the root
// must be the real path. `gcrab run` mkdirs the workspace before building the
// registry, but an embedder using the public API need not, and the
// constructor's EvalSymlinks fails on a directory that does not exist yet.

func TestRootIsResolvedEvenWhenWorkspaceIsCreatedLater(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.MkdirAll(real, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	// Workspace is UNDER a symlink and does not exist yet, so the constructor
	// cannot resolve it.
	ws := filepath.Join(link, "workspace")
	r := NewRegistry(
		config.AgentConfig{WorkspaceDir: ws},
		policy.New(config.PolicyConfig{ExecMode: "deny"}),
		nil, memory.New(t.TempDir(), 4096),
	)

	res := r.Run(context.Background(), "write_file", map[string]any{
		"path": "note.txt", "content": "hello",
	})
	if res.IsError {
		t.Fatalf("write into a not-yet-created workspace should work: %q", res.Content)
	}

	wantRoot := filepath.Join(real, "workspace")
	if got := r.root(); got != wantRoot {
		t.Errorf("root() = %q, want the resolved path %q", got, wantRoot)
	}
	if _, err := os.Stat(filepath.Join(wantRoot, "note.txt")); err != nil {
		t.Errorf("file not found at the resolved root: %v", err)
	}
}

// Resolution happens once and is safe under the concurrent tool calls a
// multi-chat channel produces.
func TestRootResolutionIsConcurrencySafe(t *testing.T) {
	ws := filepath.Join(t.TempDir(), "late")
	r := NewRegistry(
		config.AgentConfig{WorkspaceDir: ws},
		policy.New(config.PolicyConfig{ExecMode: "deny"}),
		nil, memory.New(t.TempDir(), 4096),
	)

	var wg sync.WaitGroup
	roots := make([]string, 16)
	for i := range roots {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			roots[i] = r.root()
		}(i)
	}
	wg.Wait()

	for i, got := range roots {
		if got != roots[0] {
			t.Fatalf("goroutine %d saw root %q, goroutine 0 saw %q", i, got, roots[0])
		}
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
