package eventlog

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRoundtripAndHistory(t *testing.T) {
	dir := t.TempDir()
	l, err := Open(dir, "telegram:123")
	if err != nil {
		t.Fatal(err)
	}
	_ = l.Append(UserMessage, "hello", nil)
	_ = l.Append(ContextAssembled, "", map[string]any{"tokens": 42})
	_ = l.Append(AssistantMessage, "hi there", nil)
	l.Close()

	events, err := Read(dir, "telegram:123")
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 3 {
		t.Fatalf("expected 3 events, got %d", len(events))
	}
	h := History(events)
	if len(h) != 2 || h[0].Role != "user" || h[1].Role != "assistant" {
		t.Fatalf("bad history derivation: %+v", h)
	}
}

func TestSessionSanitization(t *testing.T) {
	dir := t.TempDir()
	l, err := Open(dir, "../../evil/../escape")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	rel, err := filepath.Rel(dir, l.Path())
	if err != nil || rel == ".." || filepath.IsAbs(rel) || rel[:2] == ".." {
		t.Fatalf("session log escaped data dir: %s", l.Path())
	}
	if _, err := os.Stat(filepath.Join(dir, "sessions")); err != nil {
		t.Fatalf("sessions dir missing: %v", err)
	}
}
