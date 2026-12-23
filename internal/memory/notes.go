package memory

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// File-based memory with local search.
//
// The original design was one byte-capped markdown file per namespace, all of
// it injected into every prompt. That bounds the prompt, which is the right
// goal, but it bounds the AGENT'S MEMORY to do it: at the 4 KB default, a real
// memory set loses almost everything, and the oldest notes are evicted to make
// room whether or not they mattered.
//
// Here the corpus is unbounded on disk — one file per note under
// <data_dir>/memory/<namespace>/ — and the budget moves to RETRIEVAL. Each
// turn, only the notes relevant to what was actually said are injected, chosen
// by a local BM25 search over the namespace. Nothing is evicted to make room
// for anything else.
//
// Standard library only: no embeddings, no index service, no database. The
// ranking is lexical, which is the honest trade — it will miss a note that
// says the same thing in different words. Recency fallback covers the common
// case of a query that matches nothing, and the whole corpus stays greppable
// by a human, which a vector index would not be.

// clock is the time source for note file names. Real use always reaches it
// through time.Now; tests override it to pin a timestamp, which is the only
// practical way to exercise the same-millisecond collision path below.
var clock = time.Now

// Note is one memory file.
type Note struct {
	Name string // file name, e.g. "2026-12-23-120000-deploy-steps.md"
	Body string
	Mod  time.Time
	Size int
}

// notesDir is the per-namespace directory holding one file per note.
func (s *Store) notesDir(ns string) string {
	return filepath.Join(s.dir, sanitize(ns))
}

// NotesDir returns the directory holding a namespace's note files (shown by
// migrate and doctor).
func (s *Store) NotesDir(ns string) string { return s.notesDir(ns) }

// noteFileName builds a sortable, human-readable, collision-resistant name.
// The timestamp leads so an `ls` reads chronologically, and the slug is there
// so a person scanning the directory can tell what a note is without opening
// it — the corpus being legible on disk is half the point of file-based memory.
func noteFileName(now time.Time, note string) string {
	slug := slugify(note)
	if slug == "" {
		slug = "note"
	}
	return fmt.Sprintf("%s-%s.md", now.UTC().Format("20060102-150405.000"), slug)
}

func slugify(s string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(s) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			dash = false
		default:
			if !dash && b.Len() > 0 {
				b.WriteByte('-')
				dash = true
			}
		}
		if b.Len() >= 48 {
			break
		}
	}
	return strings.Trim(b.String(), "-")
}

// AppendNote writes one note as its own file and returns its path.
//
// Unlike Append, nothing is evicted: a new note never costs an old one. The
// per-note size cap remains, because a single enormous note would dominate
// every retrieval it matched.
func (s *Store) AppendNote(ns, note string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	flat := strings.TrimSpace(note)
	if flat == "" {
		return "", fmt.Errorf("empty note")
	}
	if max := s.maxBytes; max > 0 && len(flat) > max {
		flat = truncateRunes(flat, max) + "\n\n<!-- note truncated to the per-note limit -->"
	}

	dir := s.notesDir(ns)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	now := clock().UTC()
	path := filepath.Join(dir, noteFileName(now, flat))
	// Two notes with the same text in the same millisecond would otherwise
	// land on the same name and the second would silently destroy the first.
	// Memory that loses a note without saying so is the failure this whole
	// change exists to remove, so take the next free name instead.
	free := false
	for i := 1; i <= 1000; i++ {
		if i > 1 {
			path = filepath.Join(dir, strings.TrimSuffix(noteFileName(now, flat), ".md")+fmt.Sprintf("-%d.md", i))
		}
		if _, err := os.Lstat(path); os.IsNotExist(err) {
			free = true
			break
		}
	}
	// Out of names: fail rather than fall through and write over the last one
	// tried. Losing the new note loudly beats losing an old one quietly.
	if !free {
		return "", fmt.Errorf("no free file name for this note in %s", dir)
	}
	body := fmt.Sprintf("<!-- %s -->\n%s\n", now.Format(time.RFC3339), flat)
	if err := writeAtomic(path, body); err != nil {
		return "", err
	}
	return path, nil
}

// Bounds on what one turn reads. The corpus on disk is unbounded, but a turn
// reads every note it ranks, so the read needs a ceiling of its own: without
// one, a namespace with a very large number of notes (or one enormous file
// dropped into the directory) makes every turn slower and larger without
// limit.
const (
	// maxCorpusNotes is how many notes one Recall considers. When a namespace
	// holds more, the agent's own notes are kept first, newest first, and
	// imported notes take the room that is left (see capCorpus).
	maxCorpusNotes = 5000
	// maxNoteRead is how much of one note file is read.
	maxNoteRead = 256 * 1024
)

// errNotRegular is returned for a symlink, device, FIFO or directory.
var errNotRegular = errors.New("not a regular file")

// readRegular reads at most limit bytes of path, and only if path is a regular
// file. A symlink is refused, not followed: whatever a note file points at
// would otherwise be read into the system prompt on every turn it matched.
func readRegular(path string, limit int64) ([]byte, os.FileInfo, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, nil, errNotRegular
	}
	// #nosec G304 -- sanitized namespace under the data dir
	f, err := os.OpenFile(path, os.O_RDONLY|oNoFollow, 0)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, limit))
	if err != nil {
		return nil, nil, err
	}
	return b, fi, nil
}

// isRealDir reports whether path is a directory and not a symlink to one.
func isRealDir(path string) bool {
	fi, err := os.Lstat(path)
	return err == nil && fi.IsDir()
}

// noteNames lists the note files of a namespace, oldest name first. Only
// regular *.md files count: directories, symlinks and anything else are not
// notes. total is how many there are before the corpus limit is applied.
func (s *Store) noteNames(ns string) (names []string, total int, err error) {
	dir := s.notesDir(ns)
	// A namespace directory that is itself a symlink is not read: its notes
	// would be whatever the link points at.
	if fi, err := os.Lstat(dir); err != nil {
		if os.IsNotExist(err) {
			return nil, 0, nil
		}
		return nil, 0, err
	} else if !fi.IsDir() {
		return nil, 0, nil
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, 0, err
	}
	for _, e := range ents {
		if !e.Type().IsRegular() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		names = append(names, e.Name())
	}
	total = len(names)
	if total > maxCorpusNotes {
		names = capCorpus(names)
	}
	return names, total, nil
}

// capCorpus cuts a sorted list of note names to maxCorpusNotes.
//
// Notes the agent wrote itself are kept first, newest first by name (their
// names lead with a timestamp); imported notes take whatever room is left.
// Cutting the plain sorted list from the front did the opposite: "imported-"
// sorts after every timestamp, so a large import pushed the agent's own notes
// out of recall before any imported one.
func capCorpus(names []string) []string {
	var own, imported []string
	for _, n := range names {
		if strings.HasPrefix(n, importedPrefix) {
			imported = append(imported, n)
		} else {
			own = append(own, n)
		}
	}
	if len(own) >= maxCorpusNotes {
		return own[len(own)-maxCorpusNotes:]
	}
	return append(own, imported[:maxCorpusNotes-len(own)]...)
}

// NoteCount reports how many notes a namespace holds and how many of them one
// Recall considers, so doctor can say when the corpus limit is in effect.
func (s *Store) NoteCount(ns string) (total, considered int) {
	names, total, _ := s.noteNames(ns)
	return total, len(names)
}

// Notes lists a namespace's notes, newest first.
func (s *Store) Notes(ns string) ([]Note, error) {
	names, _, err := s.noteNames(ns)
	if err != nil {
		return nil, err
	}
	var out []Note
	for _, name := range names {
		b, info, err := readRegular(filepath.Join(s.notesDir(ns), name), maxNoteRead)
		if err != nil {
			continue
		}
		out = append(out, Note{Name: name, Body: string(b), Mod: info.ModTime(), Size: len(b)})
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Mod.Equal(out[j].Mod) {
			return out[i].Mod.After(out[j].Mod)
		}
		return out[i].Name > out[j].Name
	})
	return out, nil
}

// --- seeding imported memory ---------------------------------------------

// importMarker is the line `gcrab migrate` puts above each imported file.
var importMarker = regexp.MustCompile(`(?m)^<!-- imported from (.+?) -->[ \t]*\r?$`)

// importedPrefix starts the file name of every note written by SeedNotes.
const importedPrefix = "imported-"

// SeedResult is what one SeedNotes call did.
type SeedResult struct {
	Written  int    // note files written
	Sources  int    // distinct sources in the import
	Replaced int    // leftover pieces of a re-imported source that were removed
	Retired  int    // notes from an earlier import whose source is not in this one, moved aside
	AsideDir string // where the retired notes were moved ("" when Retired is 0)
}

// SeedNotes writes imported memory as note files, one or more per source file.
//
// Seed puts everything in the single legacy file and cuts it to the byte cap,
// which at the 4 KB default keeps the first few screens of a real memory set
// and drops the rest. Notes have no corpus cap, so nothing is cut here: content
// is split at the "<!-- imported from X -->" markers `gcrab migrate` writes,
// and each source is split again at paragraph breaks into pieces small enough
// that several fit in one turn's recall budget.
//
// It is safe to run again, and the import it leaves is the import it was given:
//
//   - File names are derived from the source name, so a second import writes
//     over the first instead of doubling it. A source that shrank has its
//     leftover pieces removed, but only after every new piece is in place.
//     The new pieces are all written to temp files before any note is
//     replaced, so a write that fails leaves the earlier import as it was.
//   - Sections that share a source name are one source. (A memory file can
//     itself contain a marker line, for instance one produced by an earlier
//     `gcrab migrate`.) Written separately, the second would replace the first.
//   - Notes from an earlier import whose source is NOT in this one, a file
//     since deleted or renamed, would otherwise stay live memory for good.
//     They are moved to a dated directory beside the notes, out of recall and
//     not deleted, and counted in the result so the caller can say so.
//
// Notes the agent wrote itself are never touched. Content with nothing in it
// changes nothing.
func (s *Store) SeedNotes(ns, content string) (SeedResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var res SeedResult
	sources := splitImported(content)
	if len(sources) == 0 {
		return res, nil
	}

	dir := s.notesDir(ns)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return res, err
	}
	if !isRealDir(dir) {
		return res, fmt.Errorf("%s is not a directory", dir)
	}

	piece := s.maxBytes / 2
	if piece > 2048 {
		piece = 2048
	}
	if piece < 256 {
		piece = 256
	}

	// Work out every file of the new import before touching the disk.
	type file struct{ name, body string }
	var files []file
	want := map[string]bool{}  // file names of the new import
	stems := map[string]bool{} // sources in the new import
	for _, src := range sources {
		stem := importedStem(src.name)
		stems[stem] = true
		parts := splitParagraphs(src.body, piece)
		for i, part := range parts {
			label := src.name
			if len(parts) > 1 {
				label = fmt.Sprintf("%s (part %d of %d)", src.name, i+1, len(parts))
			}
			name := fmt.Sprintf("%s-%03d.md", stem, i+1)
			want[name] = true
			files = append(files, file{name, fmt.Sprintf("<!-- imported from %s -->\n%s\n", label, part)})
		}
	}
	res.Sources = len(stems)

	// What an earlier import left. Read before writing, and by listing the
	// directory, not by glob: a "[" in the data directory path is a pattern
	// character to Glob and made the cleanup match nothing.
	ents, err := os.ReadDir(dir)
	if err != nil {
		return res, err
	}
	var leftover, stale []string
	for _, e := range ents {
		name := e.Name()
		if !e.Type().IsRegular() || !strings.HasPrefix(name, importedPrefix) || !strings.HasSuffix(name, ".md") || want[name] {
			continue
		}
		if stems[stemOf(name)] {
			leftover = append(leftover, name)
		} else {
			stale = append(stale, name)
		}
	}

	// Nothing of the earlier import changes until the whole new one is on
	// disk. Every piece is written to a temp file first, so running out of
	// space, the likeliest failure, happens before any note is replaced; and a
	// name that is taken by something that is not a file (which a rename could
	// not replace) is refused here, not found halfway through.
	for _, f := range files {
		if fi, err := os.Lstat(filepath.Join(dir, f.name)); err == nil && !fi.Mode().IsRegular() {
			return res, fmt.Errorf("%s exists and is not a regular file", filepath.Join(dir, f.name))
		}
	}
	tmps := make([]string, 0, len(files))
	defer func() {
		for _, t := range tmps {
			_ = os.Remove(t) // no-op for the ones renamed into place
		}
	}()
	for _, f := range files {
		tmp, err := writeTemp(dir, f.body)
		if err != nil {
			return res, err
		}
		tmps = append(tmps, tmp)
	}
	for i, f := range files {
		if err := os.Rename(tmps[i], filepath.Join(dir, f.name)); err != nil {
			return res, err
		}
		res.Written++
	}
	for _, name := range leftover {
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !os.IsNotExist(err) {
			return res, err
		}
		res.Replaced++
	}
	if len(stale) > 0 {
		aside, err := freeAsideDir(dir, clock())
		if err != nil {
			return res, err
		}
		res.AsideDir = aside
		for _, name := range stale {
			if err := os.Rename(filepath.Join(dir, name), filepath.Join(aside, name)); err != nil {
				return res, err
			}
			res.Retired++
		}
	}
	return res, nil
}

// importedStem is the file-name stem of a source's note files. The hash keeps
// two sources whose names slugify alike ("a/b.md", "a-b.md") apart.
func importedStem(source string) string {
	sum := sha256.Sum256([]byte(source))
	slug := slugify(source)
	if len(slug) > 40 {
		slug = strings.Trim(slug[:40], "-")
	}
	return fmt.Sprintf("%s%s-%x", importedPrefix, slug, sum[:4])
}

// stemOf returns the stem of an imported note's file name: the name without
// its "-NNN.md" piece number.
func stemOf(name string) string {
	name = strings.TrimSuffix(name, ".md")
	if i := strings.LastIndexByte(name, '-'); i >= 0 {
		return name[:i]
	}
	return name
}

// asidePrefix starts the name of a directory holding retired imported notes.
// It sits inside the namespace's note directory, where only regular *.md files
// are notes, so nothing in it is recalled.
const asidePrefix = "replaced-imports-"

// freeAsideDir creates a new, empty directory for retired notes. It never
// reuses one: two imports in the same second must not mix their leftovers.
func freeAsideDir(dir string, now time.Time) (string, error) {
	base := filepath.Join(dir, asidePrefix+now.UTC().Format("20060102T150405Z"))
	path := base
	for i := 1; ; i++ {
		err := os.Mkdir(path, 0o700)
		if err == nil {
			return path, nil
		}
		if !os.IsExist(err) || i >= 100 {
			return "", err
		}
		path = fmt.Sprintf("%s-%d", base, i)
	}
}

// RetireLegacyImport moves a namespace's legacy single memory file aside when
// an earlier `gcrab migrate` wrote it, and returns where it went ("" when
// there was nothing to move).
//
// That file is one more candidate in every Recall. Once the same memory has
// been imported as notes, leaving it in place keeps the earlier import live
// beside the new one, including whatever has since been deleted at the
// source. It is renamed, not deleted, to <ns>.md.bak-<timestamp>, which
// nothing reads.
//
// A legacy file with no import marker is the agent's or the operator's own
// writing and is left exactly where it is.
func (s *Store) RetireLegacyImport(ns string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	path := s.pathFor(ns)
	b, _, err := readRegular(path, maxLegacyRead)
	if err != nil {
		if os.IsNotExist(err) || errors.Is(err, errNotRegular) {
			return "", nil
		}
		return "", err
	}
	if !importMarker.Match(b) {
		return "", nil
	}
	base := path + ".bak-" + clock().UTC().Format("20060102T150405Z")
	bak := base
	for i := 1; ; i++ {
		if _, err := os.Lstat(bak); os.IsNotExist(err) {
			break
		} else if i >= 100 {
			return "", fmt.Errorf("no free backup name for %s", path)
		}
		bak = fmt.Sprintf("%s-%d", base, i)
	}
	if err := os.Rename(path, bak); err != nil {
		return "", err
	}
	return bak, nil
}

type importedSource struct{ name, body string }

// splitImported cuts migrate's concatenated memory at its source markers.
// Text before the first marker, or content with no markers at all, becomes a
// source named "memory". Sections with the same source name are joined, in
// the order they appear, into one source: each source is returned once.
func splitImported(content string) []importedSource {
	var out []importedSource
	at := map[string]int{}
	add := func(name, body string) {
		if body = strings.TrimSpace(body); body == "" {
			return
		}
		if i, ok := at[name]; ok {
			out[i].body += "\n\n" + body
			return
		}
		at[name] = len(out)
		out = append(out, importedSource{name, body})
	}
	locs := importMarker.FindAllStringSubmatchIndex(content, -1)
	if len(locs) == 0 {
		add("memory", content)
		return out
	}
	add("memory", content[:locs[0][0]])
	for i, loc := range locs {
		end := len(content)
		if i+1 < len(locs) {
			end = locs[i+1][0]
		}
		add(strings.TrimSpace(content[loc[2]:loc[3]]), content[loc[1]:end])
	}
	return out
}

// splitParagraphs packs text into pieces of at most limit bytes, breaking at
// blank lines. A single paragraph longer than limit is cut on rune boundaries.
func splitParagraphs(text string, limit int) []string {
	var out []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	for _, para := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n\n") {
		para = strings.Trim(para, "\n")
		if strings.TrimSpace(para) == "" {
			continue
		}
		for len(para) > limit {
			flush()
			head := truncateRunes(para, limit)
			if head == "" { // a limit smaller than one rune; cannot happen with limit >= 256
				head = para
			}
			out = append(out, head)
			para = para[len(head):]
		}
		if para == "" {
			continue
		}
		if cur.Len() > 0 && cur.Len()+2+len(para) > limit {
			flush()
		}
		if cur.Len() > 0 {
			cur.WriteString("\n\n")
		}
		cur.WriteString(para)
	}
	flush()
	return out
}

// Recall returns the notes most relevant to query, up to maxBytes, plus the
// names of what it chose.
//
// The names are returned so the caller can log WHICH notes entered the prompt.
// Retrieval that cannot be audited is worse than no retrieval: when an agent
// behaves oddly, the first question is what it was reading.
//
// Legacy single-file memory (<data_dir>/memory/<ns>.md) is included as one
// more candidate, so an install that has not been migrated keeps working.
//
// When the query matches at least one note, only matching notes are returned:
// the budget is a ceiling, not a quota, and filling what is left of it with
// notes that share no term with the message would put unrelated text in the
// prompt on every turn. The recency fallback applies only when nothing matches.
func (s *Store) Recall(ns, query string, maxBytes int) (string, []string) {
	if maxBytes <= 0 {
		maxBytes = s.maxBytes
	}
	notes, _ := s.Notes(ns)

	if legacy := s.Read(ns); strings.TrimSpace(legacy) != "" {
		notes = append(notes, Note{Name: sanitize(ns) + ".md (legacy)", Body: legacy, Size: len(legacy)})
	}
	if len(notes) == 0 {
		return "", nil
	}

	ranked := rank(notes, query)

	var b strings.Builder
	var used int
	var picked []string
	for _, n := range ranked {
		chunk := strings.TrimSpace(n.Body)
		if chunk == "" {
			continue
		}
		entry := fmt.Sprintf("<!-- %s -->\n%s\n", n.Name, chunk)
		if used+len(entry) > maxBytes {
			// The single most relevant note is included even if it alone
			// exceeds the budget — truncated, and visibly so. Returning
			// nothing because the best match is large would be the worst
			// outcome: the agent would act as if it had never written it.
			if used == 0 {
				room := maxBytes - len(n.Name) - 32
				if room > 0 {
					b.WriteString(fmt.Sprintf("<!-- %s (truncated to fit) -->\n%s\n",
						n.Name, truncateRunes(chunk, room)))
					picked = append(picked, n.Name+" (truncated)")
				}
			}
			break
		}
		b.WriteString(entry)
		used += len(entry)
		picked = append(picked, n.Name)
	}
	return strings.TrimSpace(b.String()), picked
}

// --- ranking ------------------------------------------------------------

// BM25 parameters. Standard values; nothing here is tuned to a benchmark we
// do not have.
const (
	bm25K1 = 1.2
	bm25B  = 0.75
)

// stopwords are dropped from queries and documents alike. A short list on
// purpose: aggressive stopword removal hurts recall on notes, which are often
// terse to begin with.
var stopwords = map[string]bool{
	"the": true, "a": true, "an": true, "and": true, "or": true, "but": true,
	"is": true, "are": true, "was": true, "were": true, "be": true, "been": true,
	"to": true, "of": true, "in": true, "on": true, "at": true, "for": true,
	"with": true, "by": true, "from": true, "as": true, "it": true, "its": true,
	"this": true, "that": true, "these": true, "those": true, "i": true,
	"you": true, "we": true, "they": true, "do": true, "does": true, "did": true,
	"have": true, "has": true, "had": true, "will": true, "would": true,
	"can": true, "could": true, "should": true, "my": true, "your": true,
}

// tokenize lowercases, splits on non-alphanumerics, drops stopwords and
// single characters, and strips a trailing plural "s" so "deploys" and
// "deploy" match. Deliberately not a stemmer: a real one is a dependency, and
// the plural case is most of the benefit on short notes.
func tokenize(s string) []string {
	var out []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() == 0 {
			return
		}
		w := cur.String()
		cur.Reset()
		if len(w) < 2 || stopwords[w] {
			return
		}
		if len(w) > 3 && strings.HasSuffix(w, "s") && !strings.HasSuffix(w, "ss") {
			w = w[:len(w)-1]
		}
		out = append(out, w)
	}
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			cur.WriteRune(r)
			continue
		}
		flush()
	}
	flush()
	return out
}

// rank orders notes by BM25 against the query.
//
// When the query matches nothing — a greeting, or wording that shares no term
// with any note — the order falls back to recency rather than to an arbitrary
// one. An agent asked something unrelated should still see what it most
// recently wrote, not a random slice of its past.
func rank(notes []Note, query string) []Note {
	q := tokenize(query)
	if len(q) == 0 {
		return notes // Notes() already sorted newest first
	}

	docs := make([][]string, len(notes))
	totalLen := 0
	df := map[string]int{}
	for i, n := range notes {
		docs[i] = tokenize(n.Body)
		totalLen += len(docs[i])
		seen := map[string]bool{}
		for _, t := range docs[i] {
			if !seen[t] {
				seen[t] = true
				df[t]++
			}
		}
	}
	avg := float64(totalLen) / float64(len(notes))
	if avg == 0 {
		avg = 1
	}
	N := float64(len(notes))

	type scored struct {
		n     Note
		score float64
		idx   int
	}
	out := make([]scored, len(notes))
	for i, n := range notes {
		tf := map[string]int{}
		for _, t := range docs[i] {
			tf[t]++
		}
		var score float64
		for _, t := range q {
			f := float64(tf[t])
			if f == 0 {
				continue
			}
			idf := math.Log(1 + (N-float64(df[t])+0.5)/(float64(df[t])+0.5))
			dl := float64(len(docs[i]))
			score += idf * (f * (bm25K1 + 1)) / (f + bm25K1*(1-bm25B+bm25B*dl/avg))
		}
		out[i] = scored{n: n, score: score, idx: i}
	}

	matched := 0
	for _, s := range out {
		if s.score > 0 {
			matched++
		}
	}
	if matched == 0 {
		return notes
	}

	sort.SliceStable(out, func(i, j int) bool {
		if out[i].score != out[j].score {
			return out[i].score > out[j].score
		}
		return out[i].idx < out[j].idx // stable: Notes() order, i.e. newest first
	})
	// Sorted by score, so the matching notes are exactly the first `matched`.
	res := make([]Note, matched)
	for i := range res {
		res[i] = out[i].n
	}
	return res
}
