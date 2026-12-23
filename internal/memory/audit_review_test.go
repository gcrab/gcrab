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

	res, err := s.SeedNotes("ns", content)
	if err != nil {
		t.Fatal(err)
	}
	n := res.Written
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
	res2, err := s.SeedNotes("ns", content2)
	if err != nil || res2.Written != 2 {
		t.Fatalf("second seed wrote %d, %v; want 2", res2.Written, err)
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
	if res, err := New(t.TempDir(), 4096).SeedNotes("ns", "just text"); err != nil || res.Written != 1 {
		t.Errorf("unmarked content: %d, %v", res.Written, err)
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

// --- review of the migrate call site (#27) ---------------------------------

func seedBodies(t *testing.T, s *Store, ns string) string {
	t.Helper()
	notes, err := s.Notes(ns)
	if err != nil {
		t.Fatal(err)
	}
	var all strings.Builder
	for _, n := range notes {
		all.WriteString(n.Body)
		all.WriteString("\n")
	}
	return all.String()
}

// A memory file that itself contains an "imported from" line (one written by an
// earlier gcrab migrate, say) produced two sources with the same name. The
// second one's write removed the first one's pieces, and both were counted.
func TestAuditSeedNotesKeepsEverySectionOfARepeatedSource(t *testing.T) {
	s := New(t.TempDir(), 4096)
	content := "<!-- imported from a.md -->\nthe keel bolts are bronze\n\n" +
		"<!-- imported from b.md -->\nthe mast is spruce\n\n" +
		"<!-- imported from a.md -->\nthe tiller is ash"
	res, err := s.SeedNotes("ns", content)
	if err != nil {
		t.Fatal(err)
	}
	all := seedBodies(t, s, "ns")
	for _, want := range []string{"keel bolts are bronze", "mast is spruce", "tiller is ash"} {
		if !strings.Contains(all, want) {
			t.Errorf("%q was lost on import", want)
		}
	}
	if res.Sources != 2 || res.Written != 2 {
		t.Errorf("counted %d sources and %d files; want 2 and 2 (a.md is one source)", res.Sources, res.Written)
	}
	if notes, _ := s.Notes("ns"); len(notes) != res.Written {
		t.Errorf("reported %d files written but %d are on disk", res.Written, len(notes))
	}
}

// Only sources present in the new import were cleaned up, so notes from a
// source file since deleted or renamed stayed live memory for good.
func TestAuditReimportRetiresSourcesThatAreGone(t *testing.T) {
	dir := t.TempDir()
	s := New(dir, 4096)
	if _, err := s.SeedNotes("ns", "<!-- imported from keep.md -->\nthe hull is cedar\n\n<!-- imported from gone.md -->\nthe old password hint is heron"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendNote("ns", "the agent's own note about herons"); err != nil {
		t.Fatal(err)
	}
	res, err := s.SeedNotes("ns", "<!-- imported from keep.md -->\nthe hull is cedar")
	if err != nil {
		t.Fatal(err)
	}
	all := seedBodies(t, s, "ns")
	if strings.Contains(all, "old password hint") {
		t.Error("a note from a source that is no longer imported is still live memory")
	}
	if !strings.Contains(all, "hull is cedar") || !strings.Contains(all, "own note about herons") {
		t.Errorf("re-import lost something it should keep:\n%s", all)
	}
	if res.Retired != 1 || res.AsideDir == "" {
		t.Fatalf("Retired = %d, AsideDir = %q; want 1 and a directory", res.Retired, res.AsideDir)
	}
	// Moved aside, not deleted.
	ents, err := os.ReadDir(res.AsideDir)
	if err != nil || len(ents) != 1 {
		t.Fatalf("aside dir holds %d files, %v; want 1", len(ents), err)
	}
	b, _ := os.ReadFile(filepath.Join(res.AsideDir, ents[0].Name()))
	if !strings.Contains(string(b), "old password hint") {
		t.Error("the retired note is not in the aside directory")
	}
	// The aside directory is not a namespace and holds no notes.
	if got := strings.Join(s.Namespaces(), ","); got != "ns" {
		t.Errorf("Namespaces() = %q, want ns", got)
	}
	// The same import again retires nothing more.
	if res, err := s.SeedNotes("ns", "<!-- imported from keep.md -->\nthe hull is cedar"); err != nil || res.Retired != 0 || res.Replaced != 0 {
		t.Errorf("third import: %+v, %v; want nothing retired or replaced", res, err)
	}
	// An import with nothing in it changes nothing.
	if res, err := s.SeedNotes("ns", "  \n"); err != nil || res.Retired != 0 {
		t.Errorf("empty import: %+v, %v", res, err)
	}
	if !strings.Contains(seedBodies(t, s, "ns"), "hull is cedar") {
		t.Error("an empty import removed the earlier one")
	}
}

// The single memory file an earlier migrate wrote stayed in place and was
// still recalled beside the new notes.
func TestAuditLegacyImportIsRetiredAndOwnLegacyFileIsNot(t *testing.T) {
	dir := t.TempDir()
	s := New(dir, 4096)
	if err := s.Seed("ns", "<!-- imported from MEMORY.md -->\nthe stale fact is walrus"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SeedNotes("ns", "<!-- imported from MEMORY.md -->\nthe fresh fact is otter"); err != nil {
		t.Fatal(err)
	}
	bak, err := s.RetireLegacyImport("ns")
	if err != nil || bak == "" {
		t.Fatalf("RetireLegacyImport = %q, %v; want a backup path", bak, err)
	}
	if got, _ := s.Recall("ns", "walrus otter fact", 4096); strings.Contains(got, "walrus") || !strings.Contains(got, "otter") {
		t.Errorf("recall after re-import:\n%s", got)
	}
	if b, _ := os.ReadFile(bak); !strings.Contains(string(b), "walrus") {
		t.Error("the earlier import is not in the backup")
	}
	if got := strings.Join(s.Namespaces(), ","); got != "ns" {
		t.Errorf("Namespaces() = %q, want ns (the backup is not a namespace)", got)
	}
	if bak, err := s.RetireLegacyImport("ns"); err != nil || bak != "" {
		t.Errorf("second call = %q, %v; want nothing to do", bak, err)
	}

	// A legacy file nobody imported is the agent's or operator's own.
	if err := s.Append("own", "remember the tide table"); err != nil {
		t.Fatal(err)
	}
	if bak, err := s.RetireLegacyImport("own"); err != nil || bak != "" {
		t.Errorf("own legacy file: %q, %v; want it left alone", bak, err)
	}
	if !strings.Contains(s.Read("own"), "tide table") {
		t.Error("a legacy file with no import marker was moved")
	}
}

// Past the corpus limit the first names in sort order were dropped. Imported
// names sort after every timestamp, so the agent's own notes went first.
func TestAuditCorpusLimitKeepsTheAgentsOwnNotes(t *testing.T) {
	dir := t.TempDir()
	s := New(dir, 4096)
	nsDir := filepath.Join(dir, "memory", "ns")
	if err := os.MkdirAll(nsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < maxCorpusNotes+10; i++ {
		if err := os.WriteFile(filepath.Join(nsDir, fmt.Sprintf("imported-big-00000000-%05d.md", i)), []byte("n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	own := []string{"20260101-000000.000-a.md", "20260102-000000.000-b.md", "20260103-000000.000-c.md"}
	for _, name := range own {
		if err := os.WriteFile(filepath.Join(nsDir, name), []byte("own"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	names, total, err := s.noteNames("ns")
	if err != nil || total != maxCorpusNotes+13 || len(names) != maxCorpusNotes {
		t.Fatalf("noteNames: %d of %d, %v", len(names), total, err)
	}
	have := map[string]bool{}
	for _, n := range names {
		have[n] = true
	}
	for _, name := range own {
		if !have[name] {
			t.Errorf("the agent's own note %s fell out of recall behind imported notes", name)
		}
	}
}

// Old pieces were removed before the new ones were written, so an import that
// failed part-way had already destroyed the earlier one.
func TestAuditFailedReimportLeavesTheEarlierImport(t *testing.T) {
	dir := t.TempDir()
	s := New(dir, 512)
	if _, err := s.SeedNotes("ns", "<!-- imported from a.md -->\nthe earlier import says pelican"); err != nil {
		t.Fatal(err)
	}
	// The new import of a.md needs a second piece, and that name is taken by a
	// directory, which a rename cannot replace.
	blocked := filepath.Join(dir, "memory", "ns", importedStem("a.md")+"-002.md")
	if err := os.Mkdir(blocked, 0o700); err != nil {
		t.Fatal(err)
	}
	long := "<!-- imported from a.md -->\n" + strings.Repeat("new text. ", 40) + "\n\n" + strings.Repeat("more new text. ", 40)
	res, err := s.SeedNotes("ns", long)
	if err == nil {
		t.Fatal("want an error: a piece's name is taken by a directory")
	}
	if res.Written != 0 {
		t.Errorf("%d files were put in place by an import that failed", res.Written)
	}
	if all := seedBodies(t, s, "ns"); !strings.Contains(all, "pelican") {
		t.Errorf("the earlier import was destroyed by a failed re-import:\n%s", all)
	}
	ents, _ := os.ReadDir(filepath.Join(dir, "memory", "ns"))
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Errorf("temp file %s left behind", e.Name())
		}
	}
}

// The cleanup used Glob, and "[" in the data directory path is a pattern
// character there: nothing matched, so a shrunken source kept its old tail.
func TestAuditReimportCleansUpUnderABracketedPath(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data[1]")
	s := New(dir, 512)
	big := "<!-- imported from a.md -->\n" + strings.Repeat("first. ", 60) + "\n\n" + strings.Repeat("second. ", 60) + "\n\nthe stale tail is gannet"
	if res, err := s.SeedNotes("ns", big); err != nil || res.Written < 2 {
		t.Fatalf("first seed: %+v, %v", res, err)
	}
	res, err := s.SeedNotes("ns", "<!-- imported from a.md -->\nshort now")
	if err != nil {
		t.Fatal(err)
	}
	if res.Replaced == 0 {
		t.Error("no leftover piece was removed")
	}
	if all := seedBodies(t, s, "ns"); strings.Contains(all, "gannet") {
		t.Error("the old tail of a shrunken source is still live memory")
	}
}
