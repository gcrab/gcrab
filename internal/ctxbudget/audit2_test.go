//go:build audit

package ctxbudget

import (
	"strings"
	"testing"

	"github.com/gcrab/gcrab/internal/provider"
)

// H1: a large tool-CALL input must be trimmable. estimateMessage counts it, so
// if FitMessages can't shrink it, an adversarial model bypasses the ceiling by
// emitting huge tool arguments (e.g. write_file with a giant body).
func TestFitMessagesTrimsToolUseInputs(t *testing.T) {
	huge := strings.Repeat("A", 40000)
	msgs := []provider.Message{
		{Role: "assistant", ToolUses: []provider.ToolUse{
			{ID: "c1", Name: "write_file", Input: map[string]any{"path": "x", "content": huge}},
		}},
		{Role: "user", ToolOutcomes: []provider.ToolOutcome{{ID: "c1", Content: "ok"}}},
	}
	_, used, trims := FitMessages("sys", msgs, 8000)
	if used > 8000 {
		t.Errorf("BUDGET BYPASS: used=%d over budget 8000 (tool_use input not trimmed)", used)
	}
	var trimmedUse bool
	for _, tr := range trims {
		if tr.What == "tool_use" {
			trimmedUse = true
		}
	}
	if !trimmedUse {
		t.Errorf("expected a tool_use trim event, got %+v", trims)
	}
}

// tool_use/tool_result pairing (the ID) must survive trimming, or the provider
// rejects the request.
func TestFitMessagesPreservesPairing(t *testing.T) {
	huge := strings.Repeat("B", 40000)
	msgs := []provider.Message{
		{Role: "assistant", ToolUses: []provider.ToolUse{{ID: "keep-me", Name: "exec", Input: map[string]any{"command": huge}}}},
		{Role: "user", ToolOutcomes: []provider.ToolOutcome{{ID: "keep-me", Content: huge}}},
	}
	out, _, _ := FitMessages("sys", msgs, 8000)
	if len(out[0].ToolUses) != 1 || out[0].ToolUses[0].ID != "keep-me" {
		t.Fatalf("tool_use ID lost: %+v", out[0].ToolUses)
	}
	if len(out[1].ToolOutcomes) != 1 || out[1].ToolOutcomes[0].ID != "keep-me" {
		t.Fatalf("tool_result ID lost: %+v", out[1].ToolOutcomes)
	}
}

// H2: convergence. Even a single message far over budget, and many components
// together, must be brought to or below the ceiling (the old "last resort" was
// dead code and never truncated the newest message).
func TestFitMessagesConvergesUnderPressure(t *testing.T) {
	big := strings.Repeat("C", 20000)
	msgs := []provider.Message{
		{Role: "user", Text: "start"},
		{Role: "assistant", Text: big, ToolUses: []provider.ToolUse{{ID: "a", Name: "exec", Input: map[string]any{"command": big}}}},
		{Role: "user", ToolOutcomes: []provider.ToolOutcome{{ID: "a", Content: big}, {ID: "a2", Content: big}}},
	}
	_, used, _ := FitMessages("you are gcrab", msgs, 8000)
	if used > 8000 {
		t.Errorf("did not converge: used=%d > 8000", used)
	}
}

// EstimateTokens must be pessimistic on adversarial input (base64/CJK), so the
// "hard" budget stays hard where the attacker controls the bytes.
func TestEstimatePessimisticOnDenseText(t *testing.T) {
	cjk := strings.Repeat("中", 100) // 300 bytes, 100 runes
	if got := EstimateTokens(cjk); got < 50 {
		t.Errorf("CJK estimate too low: %d (byte/4 would be ~75, real tokenizers ~100)", got)
	}
}
