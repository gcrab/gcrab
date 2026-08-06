package eventlog

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// Two writers for the same session must share one handle. Independent handles
// with independent mutexes could interleave writes larger than PIPE_BUF and
// tear a JSON line — corrupting the append-only log.
func TestConcurrentAppendsNeverTearALine(t *testing.T) {
	dir := t.TempDir()
	big := strings.Repeat("x", 16*1024) // well over PIPE_BUF

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			l, err := Open(dir, "shared")
			if err != nil {
				t.Error(err)
				return
			}
			defer l.Close()
			for j := 0; j < 20; j++ {
				if err := l.Append(ToolResult, big, map[string]any{"j": j}); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()

	b, err := os.ReadFile(filepath.Join(dir, "sessions", "shared.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(lines) != 160 {
		t.Errorf("expected 160 lines, got %d", len(lines))
	}
	seen := map[uint64]bool{}
	for n, line := range lines {
		var ev Event
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("TORN LINE %d: %v", n+1, err)
		}
		if seen[ev.Seq] {
			t.Errorf("duplicate sequence number %d", ev.Seq)
		}
		seen[ev.Seq] = true
	}
}

// Sequence numbers must survive a restart so gaps stay meaningful.
func TestSequenceResumesAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	l, err := Open(dir, "s")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if err := l.Append(UserMessage, "hi", nil); err != nil {
			t.Fatal(err)
		}
	}
	l.Close()

	l2, err := Open(dir, "s")
	if err != nil {
		t.Fatal(err)
	}
	defer l2.Close()
	if err := l2.Append(UserMessage, "again", nil); err != nil {
		t.Fatal(err)
	}
	evs, err := Read(dir, "s")
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 4 {
		t.Fatalf("expected 4 events, got %d", len(evs))
	}
	if evs[3].Seq != 4 {
		t.Errorf("sequence should resume at 4 after reopen, got %d", evs[3].Seq)
	}
}

// A torn final line (crash mid-write) is tolerable. Corruption anywhere else
// must be reported rather than silently skipped — this is the audit trail.
func TestCorruptionReporting(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "sessions", "c.jsonl")

	good := `{"t":"2026-08-05T00:00:00Z","seq":1,"session":"c","kind":"user_message","text":"hi"}`
	// A real crash mid-write leaves partial JSON with NO trailing newline.
	if err := os.WriteFile(path, []byte(good+"\n"+`{"broken`), 0o600); err != nil {
		t.Fatal(err)
	}
	// Torn FINAL line: tolerated.
	if _, err := Read(dir, "c"); err != nil {
		t.Errorf("a torn final line should be tolerated, got %v", err)
	}

	// Corruption in the MIDDLE: reported.
	if err := os.WriteFile(path, []byte(good+"\n"+`{"broken`+"\n"+good+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Read(dir, "c"); err == nil {
		t.Error("mid-file corruption must be reported")
	}
	evs, corrupt, err := ReadTolerant(dir, "c")
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 2 || len(corrupt) != 1 {
		t.Errorf("tolerant read: got %d events, %d corruptions", len(evs), len(corrupt))
	}
}

// One oversized line used to make an entire session permanently unreadable
// (bufio.Scanner returned ErrTooLong, so every later message hard-failed).
func TestOversizedLineDoesNotDestroySession(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "sessions", "big.jsonl")

	good := `{"t":"2026-08-05T00:00:00Z","seq":1,"session":"big","kind":"user_message","text":"hi"}`
	huge := `{"text":"` + strings.Repeat("A", 9<<20) + `"}`
	content := good + "\n" + huge + "\n" + strings.Replace(good, `"seq":1`, `"seq":3`, 1) + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	evs, corrupt, err := ReadTolerant(dir, "big")
	if err != nil {
		t.Fatalf("an oversized line must not make the session unreadable: %v", err)
	}
	if len(evs) != 2 {
		t.Errorf("expected the 2 good events to survive, got %d", len(evs))
	}
	if len(corrupt) == 0 {
		t.Error("the oversized line should be reported as corruption")
	}
}

// Replay must surface sequence gaps rather than render a hole as continuity.
func TestReplayShowsGaps(t *testing.T) {
	out := FormatReplay([]Event{
		{Seq: 1, Kind: UserMessage, Text: "one"},
		{Seq: 5, Kind: AssistantMessage, Text: "five"},
	})
	if !strings.Contains(out, "GAP") {
		t.Errorf("replay must flag missing events, got:\n%s", out)
	}
}

// Session IDs must never escape the sessions directory.
func TestSessionPathTraversal(t *testing.T) {
	dir := t.TempDir()
	for _, s := range []string{"../../etc/passwd", "a/../../b", "..", "/abs"} {
		l, err := Open(dir, s)
		if err != nil {
			continue
		}
		got := l.Path()
		l.Close()
		want := filepath.Join(dir, "sessions")
		if !strings.HasPrefix(got, want+string(filepath.Separator)) {
			t.Errorf("session %q escaped: %q", s, got)
		}
	}
}
