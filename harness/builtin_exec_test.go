package harness

import (
	"context"
	"strings"
	"testing"
)

// No exported builtin is exec. An embedder that wants a shell has to write and
// own that tool itself, so exec must never arrive through this package.
func TestNoExportedBuiltinIsExec(t *testing.T) {
	got := []Tool{ReadFileTool(t.TempDir()), WriteFileTool(t.TempDir()), RememberTool()}
	got = append(got, WorkspaceTools(t.TempDir())...)
	for _, tool := range got {
		if n := tool.Def().Name; n == "exec" {
			t.Fatalf("an exported builtin offers %q", n)
		}
	}
}

// builtin.registry sets exec_mode to deny as a second lock, so even a builtin
// wired to exec by a later change cannot run a command. In a -tags=noexec build
// the refusal comes earlier still, from exec not being compiled in. Either way
// the call is refused, never run.
func TestABuiltinWiredToExecStillRefuses(t *testing.T) {
	b := newBuiltin("exec", t.TempDir())
	res := b.Run(context.Background(), map[string]any{"command": "echo should-not-run"}, refuseAll{})
	if !res.IsError {
		t.Fatalf("exec through a builtin was not refused: %+v", res)
	}
	if strings.Contains(res.Content, "should-not-run") {
		t.Fatalf("the command appears to have run: %q", res.Content)
	}
}
