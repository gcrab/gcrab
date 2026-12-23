package memory

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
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
	for i := 2; i < 1000; i++ {
		if _, err := os.Lstat(path); os.IsNotExist(err) {
			break
		}
		path = filepath.Join(dir, strings.TrimSuffix(noteFileName(now, flat), ".md")+fmt.Sprintf("-%d.md", i))
	}
	body := fmt.Sprintf("<!-- %s -->\n%s\n", now.Format(time.RFC3339), flat)
	if err := writeAtomic(path, body); err != nil {
		return "", err
	}
	return path, nil
}

// Notes lists a namespace's notes, newest first.
func (s *Store) Notes(ns string) ([]Note, error) {
	ents, err := os.ReadDir(s.notesDir(ns))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []Note
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(s.notesDir(ns), e.Name())) // #nosec G304 -- sanitized namespace under the data dir
		if err != nil {
			continue
		}
		info, err := e.Info()
		mod := time.Time{}
		if err == nil {
			mod = info.ModTime()
		}
		out = append(out, Note{Name: e.Name(), Body: string(b), Mod: mod, Size: len(b)})
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Mod.Equal(out[j].Mod) {
			return out[i].Mod.After(out[j].Mod)
		}
		return out[i].Name > out[j].Name
	})
	return out, nil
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

	any := false
	for _, s := range out {
		if s.score > 0 {
			any = true
			break
		}
	}
	if !any {
		return notes
	}

	sort.SliceStable(out, func(i, j int) bool {
		if out[i].score != out[j].score {
			return out[i].score > out[j].score
		}
		return out[i].idx < out[j].idx // stable: Notes() order, i.e. newest first
	})
	res := make([]Note, len(out))
	for i, s := range out {
		res[i] = s.n
	}
	return res
}
