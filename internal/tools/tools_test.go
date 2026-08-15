package tools

import (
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
