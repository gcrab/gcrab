package ctxbudget

import (
	"strings"
	"testing"

	"github.com/gcrab/gcrab/internal/eventlog"
)

func TestBudgetNeverExceeded(t *testing.T) {
	long := strings.Repeat("word ", 2000) // ~2500 tokens each
	var hist []eventlog.Turn
	for i := 0; i < 20; i++ {
		hist = append(hist, eventlog.Turn{Role: "user", Text: long})
		hist = append(hist, eventlog.Turn{Role: "assistant", Text: long})
	}
	c := Compile("system", "", hist, 8000)
	if c.TokensUsed > 8000 {
		t.Fatalf("budget exceeded: %d > 8000", c.TokensUsed)
	}
	if c.DroppedTurns == 0 {
		t.Fatalf("expected dropped turns")
	}
	if len(c.Turns) == 0 {
		t.Fatalf("latest message must always survive")
	}
}

func TestLatestMessageAlwaysIncluded(t *testing.T) {
	huge := strings.Repeat("x", 200000) // ~50K tokens alone
	c := Compile("sys", "", []eventlog.Turn{{Role: "user", Text: huge}}, 4000)
	if len(c.Turns) != 1 {
		t.Fatalf("latest message dropped entirely")
	}
	if !strings.Contains(c.Turns[0].Text, "truncated") {
		t.Fatalf("oversized latest message should be truncated, got len %d", len(c.Turns[0].Text))
	}
	if c.TokensUsed > 4200 { // small slack for truncation marker
		t.Fatalf("budget blown: %d", c.TokensUsed)
	}
}

func TestOversizedMemoryExcluded(t *testing.T) {
	mem := strings.Repeat("m", 100000) // way over half of budget
	c := Compile("sys", mem, nil, 4000)
	if strings.Contains(c.System, "<memory>") {
		t.Fatalf("oversized memory must be excluded, not crammed in")
	}
}
