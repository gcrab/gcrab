//go:build audit

package eventlog

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// M2: lastSeq must resume correctly from a large log by reading only the tail,
// and the resumed sequence must be exactly max+1.
func TestLastSeqResumesFromLargeLog(t *testing.T) {
	dir := t.TempDir()
	l, err := Open(dir, "big")
	if err != nil {
		t.Fatal(err)
	}
	// Write enough events that the earliest are far outside the 64KB tail.
	for i := 0; i < 2000; i++ {
		if err := l.Append(ToolResult, strings.Repeat("x", 200), nil); err != nil {
			t.Fatal(err)
		}
	}
	l.Close()

	l2, err := Open(dir, "big")
	if err != nil {
		t.Fatal(err)
	}
	defer l2.Close()
	if err := l2.Append(UserMessage, "next", nil); err != nil {
		t.Fatal(err)
	}
	evs, err := Read(dir, "big")
	if err != nil {
		t.Fatal(err)
	}
	last := evs[len(evs)-1]
	if last.Seq != 2001 {
		t.Errorf("seq did not resume from the tail of a large log: got %d, want 2001", last.Seq)
	}
	// No duplicate sequence numbers anywhere.
	seen := map[uint64]bool{}
	for _, e := range evs {
		if seen[e.Seq] {
			t.Fatalf("duplicate seq %d — lastSeq under-read the tail", e.Seq)
		}
		seen[e.Seq] = true
	}
}

// L1: FormatReplay must never underflow uint64 when a sequence is not strictly
// increasing (two writers sharing a data_dir, or a hand-edited log).
func TestReplayNoUnderflowOnRegressedSeq(t *testing.T) {
	out := FormatReplay([]Event{
		{Seq: 5, Kind: UserMessage, Text: "a"},
		{Seq: 3, Kind: AssistantMessage, Text: "b"}, // regressed
		{Seq: 5, Kind: UserMessage, Text: "c"},      // duplicate
	})
	if strings.Contains(out, "18446744073709551615") {
		t.Errorf("uint64 underflow in gap report:\n%s", out)
	}
	if !strings.Contains(out, "OUT-OF-ORDER") {
		t.Errorf("regressed seq should be flagged as out-of-order:\n%s", out)
	}
}

// A genuine gap must still be reported.
func TestReplayStillReportsGaps(t *testing.T) {
	out := FormatReplay([]Event{
		{Seq: 1, Kind: UserMessage, Text: "a"},
		{Seq: 4, Kind: AssistantMessage, Text: "b"},
	})
	if !strings.Contains(out, "GAP: 2 event") {
		t.Errorf("expected a 2-event gap report:\n%s", out)
	}
}

// lastSeq must tolerate a torn final line (crash mid-write) and still find the
// last complete event's seq.
func TestLastSeqToleratesTornTail(t *testing.T) {
	dir := t.TempDir()
	l, _ := Open(dir, "torn")
	l.Append(UserMessage, "one", nil)
	l.Append(UserMessage, "two", nil)
	l.Close()

	// Append a partial (torn) line with no newline.
	path := filepath.Join(dir, "sessions", "torn.jsonl")
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	f.WriteString(`{"seq":99,"kind":"user_mess`)
	f.Close()

	l2, _ := Open(dir, "torn")
	defer l2.Close()
	l2.Append(UserMessage, "three", nil)
	evs, _ := Read(dir, "torn")
	last := evs[len(evs)-1]
	if last.Seq != 3 {
		t.Errorf("torn tail confused seq resume: got %d, want 3", last.Seq)
	}
}
