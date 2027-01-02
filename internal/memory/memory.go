// Package memory is gcrab's persistent memory: plaintext MEMORY files, one per
// namespace, under <data_dir>/memory/.
//
// Rules:
//   - Plaintext markdown, human-editable, git-friendly, provider-independent.
//   - Hard byte cap per namespace. When full, the OLDEST dated entries are
//     dropped first and a notice line is written so the trim is visible, never
//     silent. It never errors on overflow and never silently evicts everything.
//   - Namespaced so two projects/conversations don't cross-contaminate. The
//     kernel keys the namespace on the session by default (each Telegram chat
//     gets its own memory), or on an explicit configured namespace to share.
//   - No database, no embeddings, no magic.
package memory

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// DefaultNamespace is used when no namespace is supplied.
const DefaultNamespace = "default"

type Store struct {
	mu       sync.Mutex
	dir      string // <data_dir>/memory
	maxBytes int
}

func New(dataDir string, maxBytes int) *Store {
	if maxBytes <= 0 {
		maxBytes = 4 * 1024
	}
	s := &Store{dir: filepath.Join(dataDir, "memory"), maxBytes: maxBytes}
	// One-time migration: a pre-namespacing single MEMORY.md becomes the
	// "default" namespace so upgraders don't lose their notes.
	legacy := filepath.Join(dataDir, "MEMORY.md")
	// #nosec G304 -- fixed file name inside the operator's own data dir, not
	// a path from the model or a channel.
	if b, err := os.ReadFile(legacy); err == nil {
		target := s.pathFor(DefaultNamespace)
		if _, err := os.Stat(target); os.IsNotExist(err) {
			if os.MkdirAll(s.dir, 0o700) == nil && writeAtomic(target, string(b)) == nil {
				_ = os.Remove(legacy)
			}
		}
	}
	return s
}

// sanitize keeps a namespace filesystem-safe (mirrors the event-log allowlist).
func sanitize(ns string) string {
	if ns == "" {
		return DefaultNamespace
	}
	var b strings.Builder
	for _, r := range ns {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	if b.Len() == 0 {
		return DefaultNamespace
	}
	return b.String()
}

func (s *Store) pathFor(ns string) string {
	return filepath.Join(s.dir, sanitize(ns)+".md")
}

// Path returns the on-disk location for a namespace (shown by doctor).
func (s *Store) Path(ns string) string { return s.pathFor(ns) }

// Read returns a namespace's memory contents ("" if none).
func (s *Store) Read(ns string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	// A regular file only: a symlink at this path would be read into the
	// prompt on every turn.
	b, _, err := readRegular(s.pathFor(ns), maxLegacyRead)
	if err != nil {
		return ""
	}
	return string(b)
}

// maxLegacyRead bounds the read of a legacy single-file memory. Append and
// Seed keep that file under the byte cap; this only guards against one that
// was put there by hand.
const maxLegacyRead = 4 << 20

// Namespaces lists the namespaces that hold memory (for doctor), sorted: both
// legacy single files (<ns>.md) and note directories (<ns>/ with at least one
// note). Listing only the files hid every namespace written since notes became
// one file each, so doctor reported no memory pressure for them.
func (s *Store) Namespaces() []string {
	ents, err := os.ReadDir(s.dir)
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	for _, e := range ents {
		switch {
		case e.Type().IsRegular():
			if n, ok := strings.CutSuffix(e.Name(), ".md"); ok && n != "" {
				seen[n] = true
			}
		case e.IsDir():
			if total, _ := s.NoteCount(e.Name()); total > 0 {
				seen[e.Name()] = true
			}
		}
	}
	out := make([]string, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// Append adds a dated note to a namespace, enforcing the byte cap by dropping
// oldest entries.
func (s *Store) Append(ns, note string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	path := s.pathFor(ns)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}

	// One note must stay one bullet line. A multi-line note used to become
	// several non-bullet lines that the trim loop could not drop, permanently
	// defeating the byte cap.
	flat := strings.Join(strings.Fields(strings.TrimSpace(note)), " ")
	if flat == "" {
		return fmt.Errorf("empty note")
	}
	// A single note may claim at most half the file, so an oversized note can
	// never evict everything already stored.
	if maxNote := s.maxBytes / 2; len(flat) > maxNote {
		flat = truncateRunes(flat, maxNote) + " […]"
	}

	existing, _ := os.ReadFile(path) // #nosec G304 -- sanitized namespace under the data dir
	entry := fmt.Sprintf("- %s — %s\n", time.Now().UTC().Format("2006-01-02"), flat)
	content := string(existing) + entry

	if len(content) > s.maxBytes {
		lines := strings.Split(content, "\n")
		// Drop previous trim notices (avoid accumulation) and blank runs.
		kept := lines[:0]
		for _, l := range lines {
			if strings.HasPrefix(l, "<!-- memory trimmed") {
				continue
			}
			kept = append(kept, l)
		}
		lines = kept
		// Drop oldest bullet lines until under cap, keep non-bullet (operator) text.
		notice := fmt.Sprintf("<!-- memory trimmed to %d bytes on %s -->", s.maxBytes, time.Now().UTC().Format("2006-01-02"))
		for len(strings.Join(lines, "\n"))+len(notice)+2 > s.maxBytes {
			dropped := false
			for i, l := range lines {
				if strings.HasPrefix(l, "- ") {
					lines = append(lines[:i], lines[i+1:]...)
					dropped = true
					break
				}
			}
			if !dropped {
				break
			}
		}
		content = strings.Join(lines, "\n") + "\n" + notice + "\n"
	}
	return writeAtomic(path, content)
}

// Seed replaces a namespace's contents wholesale. Used by `gcrab migrate` to
// import an existing MEMORY.md/USER.md verbatim (the per-note Append flattens to
// one bullet, which would destroy imported structure). Content over the byte cap
// is truncated with a VISIBLE notice, never silently dropped.
func (s *Store) Seed(ns, content string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(content) > s.maxBytes {
		notice := fmt.Sprintf("\n<!-- imported memory truncated to %d bytes -->\n", s.maxBytes)
		keep := s.maxBytes - len(notice)
		if keep < 0 {
			keep = 0
		}
		content = truncateRunes(content, keep) + notice
	}
	return writeAtomic(s.pathFor(ns), content)
}

// writeAtomic replaces the file via temp+rename so a crash mid-write cannot
// leave a MEMORY file truncated or half-written.
func writeAtomic(path, content string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := writeTemp(dir, content)
	if err != nil {
		return err
	}
	defer os.Remove(tmp) // no-op once renamed
	// #nosec G703 -- tmp was just made by writeTemp inside dir, and dir is
	// filepath.Dir(path) above; every caller builds path under the store's own
	// directory, with pathFor reducing the namespace to [A-Za-z0-9_-], so it
	// can carry no separator and no "..".
	return os.Rename(tmp, path)
}

// writeTemp writes content to a new synced temp file in dir (mode 0600) and
// returns its path, for the caller to rename into place. On error nothing is
// left behind.
func writeTemp(dir, content string) (string, error) {
	f, err := os.CreateTemp(dir, ".memory-*.tmp")
	if err != nil {
		return "", err
	}
	tmp := f.Name()
	fail := func(err error) (string, error) {
		_ = f.Close()
		_ = os.Remove(tmp)
		return "", err
	}
	if err := f.Chmod(0o600); err != nil {
		return fail(err)
	}
	if _, err := f.WriteString(content); err != nil {
		return fail(err)
	}
	if err := f.Sync(); err != nil {
		return fail(err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return tmp, nil
}

func truncateRunes(s string, n int) string {
	if n <= 0 || len(s) <= n {
		if n <= 0 {
			return ""
		}
		return s
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// Remove deletes a namespace's memory: its legacy single file and its
// directory of notes. An empty namespace is refused, because it would
// resolve to the shared default namespace.
func (s *Store) Remove(ns string) error {
	if strings.TrimSpace(ns) == "" {
		return errors.New("memory: refusing to remove the default namespace")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.Remove(s.pathFor(ns)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return os.RemoveAll(s.notesDir(ns))
}
