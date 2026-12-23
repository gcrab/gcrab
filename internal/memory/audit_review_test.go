//go:build audit

package memory

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Each test here reproduces a finding from the review of file-per-note memory
// and fails against the code as first written.

// A symlink in a namespace directory was read like any note, so whatever it
// pointed at entered the system prompt on every turn it matched.
func TestAuditSymlinkedNotesAreNotRecalled(t *testing.T) {
	dir := t.TempDir()
	s := New(dir, 4096)
	if _, err := s.AppendNote("ns", "a real note about anchors"); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("OUTSIDE-THE-DATA-DIR anchors"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "memory", "ns", "20260101-000000.000-link.md")); err != nil {
		t.Skip("symlinks unavailable:", err)
	}

	got, names := s.Recall("ns", "anchors", 4096)
	if strings.Contains(got, "OUTSIDE-THE-DATA-DIR") {
		t.Errorf("a symlinked note was recalled into the prompt:\n%s", got)
	}
	if !strings.Contains(got, "a real note") || len(names) != 1 {
		t.Errorf("the real note must still be recalled, got %q %v", got, names)
	}

	// The legacy single file gets the same guard.
	if err := os.Symlink(outside, filepath.Join(dir, "memory", "legacy.md")); err != nil {
		t.Fatal(err)
	}
	if got := s.Read("legacy"); got != "" {
		t.Errorf("a symlinked legacy memory file was read: %q", got)
	}

	// So does a namespace directory that is itself a link.
	other := t.TempDir()
	if err := os.WriteFile(filepath.Join(other, "20260101-000000.000-x.md"), []byte("OUTSIDE-THE-DATA-DIR"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, filepath.Join(dir, "memory", "linked")); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Recall("linked", "", 4096); got != "" {
		t.Errorf("a symlinked namespace directory was read: %q", got)
	}
}

// Namespaces listed only *.md files, so doctor never looked at a namespace
// that held notes as files in a directory — which is every new one.
func TestAuditNamespacesIncludeNoteDirectories(t *testing.T) {
	dir := t.TempDir()
	s := New(dir, 4096)
	if _, err := s.AppendNote("notes-only", "x"); err != nil {
		t.Fatal(err)
	}
	if err := s.Append("legacy-only", "y"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendNote("both", "x"); err != nil {
		t.Fatal(err)
	}
	if err := s.Append("both", "y"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "memory", "empty-dir"), 0o700); err != nil {
		t.Fatal(err)
	}

	got := strings.Join(s.Namespaces(), ",")
	if got != "both,legacy-only,notes-only" {
		t.Errorf("Namespaces() = %q, want both,legacy-only,notes-only", got)
	}
}

// With every name taken the loop fell through and wrote over the last one.
func TestAuditNoteNameExhaustionFailsInsteadOfOverwriting(t *testing.T) {
	fixed := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	old := clock
	clock = func() time.Time { return fixed }
	defer func() { clock = old }()

	s := New(t.TempDir(), 4096)
	for i := 0; i < 1000; i++ {
		if _, err := s.AppendNote("ns", "same text"); err != nil {
			t.Fatalf("note %d: %v", i, err)
		}
	}
	before, _ := s.Notes("ns")
	if len(before) != 1000 {
		t.Fatalf("have %d notes, want 1000", len(before))
	}
	if _, err := s.AppendNote("ns", "same text"); err == nil {
		t.Error("with no free name left, AppendNote reported success")
	}
	if after, _ := s.Notes("ns"); len(after) != 1000 {
		t.Errorf("note count went from 1000 to %d", len(after))
	}
}

// Notes that share no term with the message used to fill whatever budget the
// matching notes left over.
func TestAuditUnrelatedNotesDoNotFillTheBudget(t *testing.T) {
	s := New(t.TempDir(), 4096)
	for _, n := range []string{"the canopy is rated for a 90 mph gust", "invoices go out on the first", "packaging uses recycled card"} {
		if _, err := s.AppendNote("ns", n); err != nil {
			t.Fatal(err)
		}
	}
	got, names := s.Recall("ns", "what gust is the canopy rated for?", 4096)
	if !strings.Contains(got, "90 mph") {
		t.Fatalf("the matching note is missing: %q", got)
	}
	if strings.Contains(got, "invoices") || strings.Contains(got, "packaging") || len(names) != 1 {
		t.Errorf("unrelated notes were injected alongside the match: %v\n%s", names, got)
	}
	// With no match at all, the recency fallback still applies.
	if got, names := s.Recall("ns", "hello", 4096); len(names) != 3 {
		t.Errorf("fallback should return recent notes, got %v\n%s", names, got)
	}
}

// One turn read every file in the namespace, of any size.
func TestAuditRecallReadIsBounded(t *testing.T) {
	dir := t.TempDir()
	s := New(dir, 4096)
	nsDir := filepath.Join(dir, "memory", "ns")
	if err := os.MkdirAll(nsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	huge := strings.Repeat("x", maxNoteRead) + "THE-TAIL"
	if err := os.WriteFile(filepath.Join(nsDir, "20260101-000000.000-huge.md"), []byte(huge), 0o600); err != nil {
		t.Fatal(err)
	}
	notes, err := s.Notes("ns")
	if err != nil || len(notes) != 1 {
		t.Fatalf("Notes: %d, %v", len(notes), err)
	}
	if notes[0].Size > maxNoteRead || strings.Contains(notes[0].Body, "THE-TAIL") {
		t.Errorf("read %d bytes of one note, limit is %d", notes[0].Size, maxNoteRead)
	}

	for i := 0; i < maxCorpusNotes+5; i++ {
		name := fmt.Sprintf("20260201-%06d.000-n.md", i)
		if err := os.WriteFile(filepath.Join(nsDir, name), []byte("n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	total, considered := s.NoteCount("ns")
	if total != maxCorpusNotes+6 || considered != maxCorpusNotes {
		t.Errorf("NoteCount = %d total, %d considered; want %d and %d", total, considered, maxCorpusNotes+6, maxCorpusNotes)
	}
	if notes, _ := s.Notes("ns"); len(notes) != maxCorpusNotes {
		t.Errorf("one turn read %d notes, limit is %d", len(notes), maxCorpusNotes)
	}
}

// Imported memory was one legacy file cut to the byte cap: at 4 KB, nearly all
// of a real memory set was dropped on import.
func TestAuditSeedNotesKeepsEverythingAndIsRepeatable(t *testing.T) {
	dir := t.TempDir()
	s := New(dir, 4096)
	if _, err := s.AppendNote("ns", "the agent's own note"); err != nil {
		t.Fatal(err)
	}

	var paras []string
	for i := 0; i < 60; i++ {
		paras = append(paras, fmt.Sprintf("paragraph %d %s", i, strings.Repeat("filler ", 30)))
	}
	big := strings.Join(paras, "\n\n") + "\n\nthe swingshell canopy is rated for a 90 mph gust"
	content := "<!-- imported from agents/main/MEMORY.md -->\n" + big +
		"\n\n<!-- imported from agents/scout/MEMORY.md -->\nscout prefers owls"
	if len(content) < 3*4096 {
		t.Fatal("test is wrong: content should be well over the byte cap")
	}

	n, err := s.SeedNotes("ns", content)
	if err != nil {
		t.Fatal(err)
	}
	if n < 3 {
		t.Fatalf("wrote %d notes, want the large source split into several", n)
	}
	// The LAST paragraph of the large file, far past the old cap, is recallable.
	if got, _ := s.Recall("ns", "canopy gust rating", 4096); !strings.Contains(got, "90 mph gust") {
		t.Errorf("content past the byte cap was lost on import:\n%s", got)
	}
	if got, _ := s.Recall("ns", "owls", 4096); !strings.Contains(got, "scout prefers owls") || !strings.Contains(got, "agents/scout/MEMORY.md") {
		t.Errorf("second source missing or unlabelled:\n%s", got)
	}
	notes, _ := s.Notes("ns")
	var all strings.Builder
	for _, note := range notes {
		if note.Size > 2048+200 {
			t.Errorf("%s is %d bytes; imported pieces should stay small", note.Name, note.Size)
		}
		all.WriteString(note.Body)
	}
	for i := 0; i < 60; i++ {
		if !strings.Contains(all.String(), fmt.Sprintf("paragraph %d ", i)) {
			t.Fatalf("paragraph %d was dropped on import", i)
		}
	}

	// Run again with a SHORTER first source: no duplicates, no stale tail, and
	// the agent's own note survives.
	content2 := "<!-- imported from agents/main/MEMORY.md -->\nshort now\n\n<!-- imported from agents/scout/MEMORY.md -->\nscout prefers owls"
	n2, err := s.SeedNotes("ns", content2)
	if err != nil || n2 != 2 {
		t.Fatalf("second seed wrote %d, %v; want 2", n2, err)
	}
	notes, _ = s.Notes("ns")
	if len(notes) != 3 {
		t.Errorf("after re-seeding there are %d notes, want 3 (2 imported + the agent's own)", len(notes))
	}
	all.Reset()
	for _, note := range notes {
		all.WriteString(note.Body)
	}
	if strings.Contains(all.String(), "paragraph 5 ") {
		t.Error("stale pieces of the earlier import are still live memory")
	}
	if !strings.Contains(all.String(), "the agent's own note") {
		t.Error("re-seeding removed a note the agent wrote")
	}

	// Content with no markers is one source.
	if n, err := New(t.TempDir(), 4096).SeedNotes("ns", "just text"); err != nil || n != 1 {
		t.Errorf("unmarked content: %d, %v", n, err)
	}
}

// A paragraph longer than a piece is cut on rune boundaries with nothing lost.
func TestAuditSplitParagraphsLosesNothing(t *testing.T) {
	text := strings.Repeat("é", 1000) + "\n\nshort\n\n" + strings.Repeat("b", 700)
	parts := splitParagraphs(text, 256)
	joined := strings.Join(parts, "")
	want := strings.ReplaceAll(text, "\n\n", "")
	if strings.ReplaceAll(joined, "\n\n", "") != want {
		t.Errorf("splitting changed the content (%d bytes in, %d out)", len(want), len(joined))
	}
	for _, p := range parts {
		if len(p) > 256 {
			t.Errorf("a piece is %d bytes, limit 256", len(p))
		}
		if !strings.HasPrefix(strings.ToValidUTF8(p, "\uFFFD"), p[:1]) || strings.ContainsRune(strings.ToValidUTF8(p, "\uFFFD"), '\uFFFD') {
			t.Error("a piece was cut inside a rune")
		}
	}
}
