package memory

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// add is a terse helper: a note that fails to write is always a test failure,
// never a condition under test here.
func add(t *testing.T, s *Store, ns, note string) string {
	t.Helper()
	p, err := s.AppendNote(ns, note)
	if err != nil {
		t.Fatalf("AppendNote(%q): %v", note, err)
	}
	return p
}

func TestNotesAreStoredOnePerFile(t *testing.T) {
	dir := t.TempDir()
	s := New(dir, 4096)

	p1 := add(t, s, "ns", "the deploy runbook lives in DEPLOY.md")
	p2 := add(t, s, "ns", "nginx config for gcrab.com is under sites-available")

	if p1 == p2 {
		t.Fatalf("two notes landed on one file: %s", p1)
	}
	for _, p := range []string{p1, p2} {
		if !strings.HasPrefix(p, filepath.Join(dir, "memory", "ns")+string(os.PathSeparator)) {
			t.Errorf("note written outside the namespace directory: %s", p)
		}
	}

	notes, err := s.Notes("ns")
	if err != nil {
		t.Fatalf("Notes: %v", err)
	}
	if len(notes) != 2 {
		t.Fatalf("want 2 notes, got %d", len(notes))
	}
	// Newest first.
	if !strings.Contains(notes[0].Body, "nginx") {
		t.Errorf("notes are not newest-first: %q came first", notes[0].Name)
	}
}

// The whole point of the change: the corpus is no longer capped by the
// per-turn budget. Under the old single-file store, writing past maxBytes
// evicted the oldest notes.
func TestTheCorpusIsNotCappedByTheRecallBudget(t *testing.T) {
	s := New(t.TempDir(), 512)

	for _, n := range []string{
		"first note about hydraulics",
		"second note about propellers",
		"third note about anchors",
		"fourth note about winches",
		"fifth note about rudders",
	} {
		add(t, s, "ns", strings.Repeat(n+" ", 20))
	}

	notes, _ := s.Notes("ns")
	if len(notes) != 5 {
		t.Fatalf("a note was evicted to make room: want 5, got %d", len(notes))
	}
	var total int
	for _, n := range notes {
		total += n.Size
	}
	if total <= 512 {
		t.Fatalf("corpus (%d bytes) did not exceed the budget, so nothing was proven", total)
	}
	// Every note is still individually retrievable by its own terms.
	for _, term := range []string{"hydraulics", "propellers", "anchors", "winches", "rudders"} {
		got, _ := s.Recall("ns", term, 512)
		if !strings.Contains(got, term) {
			t.Errorf("note about %q is no longer recallable", term)
		}
	}
}

func TestRecallRanksByRelevanceNotRecency(t *testing.T) {
	s := New(t.TempDir(), 65536)

	add(t, s, "ns", "the telegram bot token for propellerpals lives in a systemd dropin")
	add(t, s, "ns", "swingshell canopy wind load calculations assume a 90 mph gust")
	add(t, s, "ns", "tendatlas plant identification runs on a local model")
	// Newest, and irrelevant to the query below.
	add(t, s, "ns", "elf line call volume peaks on december 24th")

	got, picked := s.Recall("ns", "what wind load does the canopy assume?", 300)
	if !strings.Contains(got, "swingshell") {
		t.Fatalf("the relevant note was not recalled, got:\n%s", got)
	}
	if len(picked) == 0 || !strings.Contains(picked[0], "swingshell") {
		t.Errorf("the relevant note did not rank first, picked = %v", picked)
	}
	if strings.Contains(got, "december 24th") {
		t.Errorf("an irrelevant newest note displaced budget, got:\n%s", got)
	}
}

// A query sharing no term with any note must not yield an arbitrary slice of
// the past; it falls back to what the agent most recently wrote.
func TestRecallFallsBackToRecencyWhenNothingMatches(t *testing.T) {
	s := New(t.TempDir(), 65536)

	add(t, s, "ns", "oldest note about hydraulics")
	add(t, s, "ns", "middle note about propellers")
	add(t, s, "ns", "newest note about anchors")

	_, picked := s.Recall("ns", "zzzqqq unrelatedgibberish", 200)
	if len(picked) == 0 {
		t.Fatal("recency fallback returned nothing")
	}
	notes, _ := s.Notes("ns")
	if picked[0] != notes[0].Name {
		t.Errorf("fallback did not start from the newest note: picked %q, newest is %q", picked[0], notes[0].Name)
	}
}

func TestRecallRespectsTheByteBudget(t *testing.T) {
	s := New(t.TempDir(), 65536)
	for i := 0; i < 20; i++ {
		add(t, s, "ns", strings.Repeat("padding about rudders ", 30))
	}

	const budget = 400
	got, picked := s.Recall("ns", "rudders", budget)
	if len(got) > budget {
		t.Fatalf("recall returned %d bytes, over the %d-byte budget", len(got), budget)
	}
	if len(got) == 0 || len(picked) == 0 {
		t.Fatal("recall returned nothing within a budget that fits at least one note")
	}
	if len(picked) >= 20 {
		t.Errorf("budget did not limit the number of notes: %d picked", len(picked))
	}
}

// The worst outcome would be returning nothing because the single best match
// is large: the agent would act as if it had never written the note.
func TestAnOverBudgetBestMatchIsTruncatedVisiblyRatherThanDropped(t *testing.T) {
	s := New(t.TempDir(), 1<<20)
	add(t, s, "ns", "anchors "+strings.Repeat("x", 5000))

	got, picked := s.Recall("ns", "anchors", 400)
	if len(got) == 0 {
		t.Fatal("the only matching note was dropped entirely")
	}
	if len(got) > 400 {
		t.Fatalf("truncated recall is still %d bytes, over the 400-byte budget", len(got))
	}
	if !strings.Contains(got, "truncated") {
		t.Errorf("truncation was not visible to the agent, got:\n%s", got)
	}
	if len(picked) != 1 || !strings.Contains(picked[0], "truncated") {
		t.Errorf("the audit trail does not record the truncation: %v", picked)
	}
}

// An install that has not been migrated must keep working.
func TestLegacySingleFileMemoryIsStillRecalled(t *testing.T) {
	dir := t.TempDir()
	s := New(dir, 65536)

	if err := s.Append("ns", "legacy note about winches"); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "memory", "ns.md")); err != nil {
		t.Fatalf("legacy file was not written: %v", err)
	}

	got, picked := s.Recall("ns", "winches", 4096)
	if !strings.Contains(got, "legacy note about winches") {
		t.Fatalf("legacy memory was not recalled, got:\n%s", got)
	}
	if len(picked) == 0 || !strings.Contains(picked[0], "legacy") {
		t.Errorf("the legacy file was not named in the audit trail: %v", picked)
	}

	// And it coexists with new per-note files.
	add(t, s, "ns", "new note about winches too")
	got, picked = s.Recall("ns", "winches", 4096)
	if !strings.Contains(got, "legacy note") || !strings.Contains(got, "new note") {
		t.Errorf("legacy and per-note memory do not coexist, got:\n%s", got)
	}
	if len(picked) != 2 {
		t.Errorf("want both sources in the audit trail, got %v", picked)
	}
}

// Retrieval that cannot be audited is worse than no retrieval.
func TestRecallNamesEveryNoteItInjected(t *testing.T) {
	s := New(t.TempDir(), 65536)
	add(t, s, "ns", "note about anchors")
	add(t, s, "ns", "note about rudders")

	got, picked := s.Recall("ns", "anchors rudders", 4096)
	if len(picked) != 2 {
		t.Fatalf("want 2 names, got %v", picked)
	}
	for _, name := range picked {
		if !strings.Contains(got, name) {
			t.Errorf("name %q is reported but its content is not in the recall", name)
		}
		if _, err := os.Stat(filepath.Join(s.notesDir("ns"), name)); err != nil {
			t.Errorf("reported name %q does not correspond to a real file: %v", name, err)
		}
	}
}

func TestRecallIsDeterministic(t *testing.T) {
	s := New(t.TempDir(), 65536)
	for _, n := range []string{
		"anchors and chain", "rudders and stocks", "anchors again",
		"propellers and shafts", "winches and drums",
	} {
		add(t, s, "ns", n)
	}

	first, firstPicked := s.Recall("ns", "anchors", 300)
	for i := 0; i < 10; i++ {
		got, picked := s.Recall("ns", "anchors", 300)
		if got != first {
			t.Fatalf("recall %d differed from the first:\n%q\nvs\n%q", i, got, first)
		}
		if strings.Join(picked, ",") != strings.Join(firstPicked, ",") {
			t.Fatalf("recall %d picked %v, first picked %v", i, picked, firstPicked)
		}
	}
}

func TestNamespacesAreIsolated(t *testing.T) {
	s := New(t.TempDir(), 65536)
	add(t, s, "alice", "alice remembers the anchor spec")
	add(t, s, "bob", "bob remembers the rudder spec")

	got, _ := s.Recall("alice", "spec", 4096)
	if strings.Contains(got, "bob") {
		t.Errorf("bob's note leaked into alice's recall:\n%s", got)
	}
	got, _ = s.Recall("bob", "spec", 4096)
	if strings.Contains(got, "alice") {
		t.Errorf("alice's note leaked into bob's recall:\n%s", got)
	}

	// A namespace that tries to escape the memory directory is sanitized.
	p := add(t, s, "../../escape", "should stay inside")
	if !strings.Contains(p, filepath.Join("memory")) || strings.Contains(p, "..") {
		t.Errorf("namespace escaped the memory directory: %s", p)
	}
}

func TestPerNoteCapStillApplies(t *testing.T) {
	s := New(t.TempDir(), 256)
	p := add(t, s, "ns", strings.Repeat("y", 4000))

	b, err := os.ReadFile(p) // #nosec G304 -- path returned by the store under t.TempDir()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(b) > 256+200 {
		t.Errorf("a single note was stored at %d bytes despite a 256-byte cap", len(b))
	}
	if !strings.Contains(string(b), "truncated") {
		t.Errorf("per-note truncation was not recorded in the file")
	}
}

func TestEmptyNoteIsRefused(t *testing.T) {
	s := New(t.TempDir(), 4096)
	if _, err := s.AppendNote("ns", "   \n\t "); err == nil {
		t.Error("an empty note was accepted")
	}
	if notes, _ := s.Notes("ns"); len(notes) != 0 {
		t.Errorf("an empty note created %d file(s)", len(notes))
	}
}

func TestIdenticalNotesInTheSameMillisecondDoNotOverwrite(t *testing.T) {
	// Pin the clock so both notes compute the same file name. Without this the
	// test passes on timestamp resolution alone and proves nothing.
	frozen := time.Date(2026, 12, 23, 10, 30, 0, 0, time.UTC)
	orig := clock
	clock = func() time.Time { return frozen }
	t.Cleanup(func() { clock = orig })

	s := New(t.TempDir(), 4096)
	p1 := add(t, s, "ns", "same text")
	p2 := add(t, s, "ns", "same text")
	if want := noteFileName(frozen, "same text"); filepath.Base(p1) != want {
		t.Fatalf("clock was not pinned: first note is %q, want %q", filepath.Base(p1), want)
	}
	if p1 == p2 {
		t.Fatalf("the second note overwrote the first at %s", p1)
	}
	if notes, _ := s.Notes("ns"); len(notes) != 2 {
		t.Errorf("want 2 files, got %d", len(notes))
	}
	// Both notes are still readable, not just present.
	for _, p := range []string{p1, p2} {
		b, err := os.ReadFile(p) // #nosec G304 -- path returned by the store under t.TempDir()
		if err != nil || !strings.Contains(string(b), "same text") {
			t.Errorf("note at %s is not intact: %v", p, err)
		}
	}
}

func TestRecallOnAnEmptyNamespaceIsEmpty(t *testing.T) {
	s := New(t.TempDir(), 4096)
	got, picked := s.Recall("nobody", "anything", 4096)
	if got != "" || picked != nil {
		t.Errorf("want empty recall, got %q / %v", got, picked)
	}
}

func TestTokenizeDropsNoiseAndFoldsPlurals(t *testing.T) {
	got := strings.Join(tokenize("The anchors ARE in the Locker!"), ",")
	if got != "anchor,locker" {
		t.Errorf("tokenize = %q, want \"anchor,locker\"", got)
	}
	if n := len(tokenize("the a an and of to")); n != 0 {
		t.Errorf("a query of pure stopwords yielded %d tokens", n)
	}
	// "ss" endings must not lose their final s.
	if got := tokenize("access"); len(got) != 1 || got[0] != "access" {
		t.Errorf("tokenize(\"access\") = %v", got)
	}
}
