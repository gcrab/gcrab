package harness_test

import (
	"context"
	"strings"
	"testing"

	"github.com/gcrab/gcrab/harness"
)

type wrapped struct{ harness.Tool }

func (w wrapped) Unwrap() harness.Tool { return w.Tool }

// askOnce runs one call behind a gate that always asks, and returns the
// arguments the gate saw.
func askOnce(t *testing.T, tool harness.Tool, use harness.ToolUse, reason string, rec *recorder) map[string]any {
	t.Helper()
	var seen map[string]any
	a := newAgent(t, harness.Options{
		Provider: &scripted{calls: []harness.ToolUse{use}}, Tools: []harness.Tool{tool}, Approver: rec,
		Gate: func(_ string, in map[string]any) (harness.Decision, string) {
			seen = in
			return harness.Ask, reason
		},
	})
	if _, err := a.Handle(context.Background(), "s", "hi"); err != nil {
		t.Fatal(err)
	}
	return seen
}

// M1
func TestWrappedBuiltinIsNormalisedBeforeTheGate(t *testing.T) {
	seen := askOnce(t, wrapped{harness.ReadFileTool(t.TempDir())},
		callWith("read_file", map[string]any{"file": "secret.txt"}), "r", &recorder{})
	if seen["path"] != "secret.txt" {
		t.Errorf("gate saw %v, want path", seen)
	}
}

// M1
func TestWrappedRememberStillAsks(t *testing.T) {
	rec := &recorder{}
	a := newAgent(t, harness.Options{
		Provider:   &scripted{calls: []harness.ToolUse{callWith("remember", map[string]any{"note": "owls"})}},
		Tools:      []harness.Tool{wrapped{harness.RememberTool()}},
		Approver:   rec,
		MemoryMode: "ask",
	})
	if _, err := a.Handle(context.Background(), "s", "hi"); err != nil {
		t.Fatal(err)
	}
	if len(rec.details()) != 1 {
		t.Errorf("approver asked %d times, want 1", len(rec.details()))
	}
}

// M2
func TestApprovalPromptEscapesValuesAndReason(t *testing.T) {
	rec := &recorder{}
	bad := "a\nb\u202ec"
	askOnce(t, &counter{name: "custom"},
		callWith("custom", map[string]any{"v": []any{map[string]any{"k": bad}}}), bad, rec)
	if d := rec.details(); len(d) != 1 || strings.ContainsAny(d[0], "\n\u202e") {
		t.Errorf("raw control characters in prompt: %q", d)
	}
}

// M3
func TestOversizedPromptIsRefusedWithoutAsking(t *testing.T) {
	rec := &recorder{ok: true}
	in := map[string]any{}
	for _, k := range []string{"a", "b", "c", "d", "e"} {
		in[k] = strings.Repeat("x", 390)
	}
	tool := &counter{name: "custom"}
	askOnce(t, tool, callWith("custom", in), "r", rec)
	if len(rec.details()) != 0 || tool.count() != 0 {
		t.Errorf("asked %d, ran %d; want 0 and 0", len(rec.details()), tool.count())
	}
}
