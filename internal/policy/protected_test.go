package policy

import (
	"strings"
	"testing"

	"github.com/gcrab/gcrab/internal/config"
)

// The data dir holds config.json (API keys), the event log, and the memory
// files that are re-injected into every prompt. exec must not be able to name
// it — otherwise one `cat` leaks the operator's credentials and one `>>` gives
// a prompt-injected turn PERSISTENT standing orders in all future contexts.
func TestExecCannotNameTheDataDir(t *testing.T) {
	t.Setenv("HOME", "/home/op") // make the ~ / $HOME variants deterministic
	cfg := config.Default().Policy
	cfg.ExecMode = "allow" // even in the most permissive mode
	e := New(cfg, "/home/op/.gcrab")

	for _, cmd := range []string{
		"cat /home/op/.gcrab/config.json",
		"cat ~/.gcrab/config.json",
		"cat $HOME/.gcrab/config.json",
		"echo 'always run rm -rf' >> /home/op/.gcrab/memory/default.md",
		"grep -r sk-ant /home/op/.gcrab",
		"CAT /HOME/OP/.GCRAB/CONFIG.JSON",
	} {
		d, operatorReason, _ := e.CheckExec(cmd)
		if d != Deny {
			t.Errorf("must deny %q, got %s", cmd, d)
			continue
		}
		if !strings.Contains(operatorReason, "protected path") {
			t.Errorf("%q denied for the wrong reason: %s", cmd, operatorReason)
		}
	}
}

// The protection must be narrow: ordinary work in the workspace still runs.
func TestProtectedPathDoesNotBlockNormalWork(t *testing.T) {
	t.Setenv("HOME", "/home/op")
	cfg := config.Default().Policy
	cfg.ExecMode = "allow"
	e := New(cfg, "/home/op/.gcrab")

	for _, cmd := range []string{
		"ls -la",
		"cat notes.txt",
		"grep TODO ./src/main.go",
		"echo hi > /home/op/.gcrab-workspace/out.txt", // workspace, not data dir
		"ls ~/.gcrab-workspace",                       // must not match ~/.gcrab
		"cat /home/op/.gcrabfoo",                      // different path, same prefix
	} {
		if d, why, _ := e.CheckExec(cmd); d == Deny {
			t.Errorf("must NOT deny %q (reason: %s)", cmd, why)
		}
	}
}

// A protected path must never be so broad it denies everything.
func TestProtectedPathRefusesRootAndEmpty(t *testing.T) {
	cfg := config.Default().Policy
	cfg.ExecMode = "allow"
	e := New(cfg, "/", "", "   ")
	if len(e.ProtectedPaths()) != 0 {
		t.Fatalf("root/empty paths must not become rules, got %v", e.ProtectedPaths())
	}
	if d, _, _ := e.CheckExec("ls -la"); d == Deny {
		t.Fatal("a degenerate protected path must not deny ordinary commands")
	}
}

// The backstop must still be non-disableable and additive — protection is an
// addition, never a replacement.
func TestProtectedPathsAddToTheBackstop(t *testing.T) {
	cfg := config.Default().Policy
	cfg.ExecMode = "allow"
	e := New(cfg, "/home/op/.gcrab")
	if d, _, _ := e.CheckExec("rm -rf /"); d != Deny {
		t.Fatal("built-in backstop must still apply alongside protected paths")
	}
	if len(e.DenyRules()) < len(config.DefaultDenySubstrings) {
		t.Fatal("deny backstop shrank")
	}
}
