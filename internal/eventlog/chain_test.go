package eventlog

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeEvents(t *testing.T, dir, sess string, n int) {
	t.Helper()
	l, err := Open(dir, sess)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		if err := l.Append(UserMessage, "message", map[string]any{"i": i}); err != nil {
			t.Fatal(err)
		}
	}
	l.Close()
}

func logPath(dir, sess string) string {
	return filepath.Join(dir, "sessions", sanitizeSession(sess)+".jsonl")
}

// A freshly written log must verify clean, with every record after the first
// carrying a link.
func TestChainIntact(t *testing.T) {
	dir := t.TempDir()
	writeEvents(t, dir, "s1", 5)
	st, err := VerifyChain(dir, "s1")
	if err != nil {
		t.Fatal(err)
	}
	if !st.Intact() {
		t.Fatalf("fresh log should verify: %+v", st)
	}
	if st.Records != 5 {
		t.Fatalf("expected 5 records, got %d", st.Records)
	}
	if st.Chained != 4 { // genesis carries no prev
		t.Fatalf("expected 4 chained records, got %d", st.Chained)
	}
}

// The whole point: EDITING a record must be detected. Sequence numbers alone
// cannot do this, because an editor renumbers freely.
func TestChainDetectsEdit(t *testing.T) {
	dir := t.TempDir()
	writeEvents(t, dir, "s1", 5)
	p := logPath(dir, "s1")
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	// Tamper with the middle record's text, keeping valid JSON and the same seq.
	lines[2] = strings.Replace(lines[2], `"text":"message"`, `"text":"MESSAGE"`, 1)
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := VerifyChain(dir, "s1")
	if err != nil {
		t.Fatal(err)
	}
	if st.Intact() {
		t.Fatal("an edited record must break the chain")
	}
	if st.Detail == "" {
		t.Fatal("a break must explain itself")
	}
}

// Deleting a record must be detected too (the classic "remove the incriminating
// line" attack that append-only + seq numbers does not catch once renumbered).
func TestChainDetectsDeletion(t *testing.T) {
	dir := t.TempDir()
	writeEvents(t, dir, "s1", 5)
	p := logPath(dir, "s1")
	b, _ := os.ReadFile(p)
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	lines = append(lines[:2], lines[3:]...) // drop the third record
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	st, _ := VerifyChain(dir, "s1")
	if st.Intact() {
		t.Fatal("a deleted record must break the chain")
	}
}

// Reordering must be detected.
func TestChainDetectsReorder(t *testing.T) {
	dir := t.TempDir()
	writeEvents(t, dir, "s1", 5)
	p := logPath(dir, "s1")
	b, _ := os.ReadFile(p)
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	lines[1], lines[2] = lines[2], lines[1]
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	st, _ := VerifyChain(dir, "s1")
	if st.Intact() {
		t.Fatal("reordered records must break the chain")
	}
}

// The chain must survive a close/reopen: a restart resumes from the last
// record's hash rather than starting a fresh chain.
func TestChainSurvivesReopen(t *testing.T) {
	dir := t.TempDir()
	writeEvents(t, dir, "s1", 3)
	writeEvents(t, dir, "s1", 3) // reopen and append more
	st, err := VerifyChain(dir, "s1")
	if err != nil {
		t.Fatal(err)
	}
	if !st.Intact() {
		t.Fatalf("chain broke across reopen: %+v", st)
	}
	if st.Records != 6 || st.Chained != 5 {
		t.Fatalf("unexpected counts after reopen: %+v", st)
	}
}

// A log written before chaining existed must be reported as UNCHAINED, not as
// tampered — otherwise every upgrader sees a false alarm.
func TestLegacyUnchainedLogIsNotAFalseAlarm(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	legacy := `{"t":"2026-01-01T00:00:00Z","seq":1,"session":"s1","kind":"user_message","text":"a"}
{"t":"2026-01-01T00:00:01Z","seq":2,"session":"s1","kind":"assistant_message","text":"b"}
`
	if err := os.WriteFile(logPath(dir, "s1"), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := VerifyChain(dir, "s1")
	if err != nil {
		t.Fatal(err)
	}
	if !st.Intact() {
		t.Fatal("a legacy unchained log must not report as tampered")
	}
	if st.Chained != 0 || st.Records != 2 {
		t.Fatalf("expected 2 records / 0 chained, got %+v", st)
	}
}
