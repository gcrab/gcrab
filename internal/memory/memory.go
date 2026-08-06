// Package memory is gcrab's persistent memory: one plaintext MEMORY.md.
//
// Rules:
//   - Plaintext markdown, human-editable, git-friendly, provider-independent.
//   - Hard byte cap. When full, the OLDEST dated entries are dropped first and
//     a notice line is written so the trim is visible, never silent.
//   - No database, no embeddings, no magic. Memory that matters gets curated
//     by the operator; the agent may append short notes via the remember tool.
package memory

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

type Store struct {
	mu       sync.Mutex
	path     string
	maxBytes int
}

func New(dataDir string, maxBytes int) *Store {
	if maxBytes <= 0 {
		maxBytes = 16 * 1024
	}
	return &Store{path: filepath.Join(dataDir, "MEMORY.md"), maxBytes: maxBytes}
}

// Path returns the on-disk location (shown by doctor; point it at a git repo
// via symlink if you want versioned memory).
func (s *Store) Path() string { return s.path }

// Read returns current memory contents ("" if none).
func (s *Store) Read() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, err := os.ReadFile(s.path)
	if err != nil {
		return ""
	}
	return string(b)
}

// Append adds a dated note, enforcing the byte cap by dropping oldest entries.
func (s *Store) Append(note string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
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

	existing, _ := os.ReadFile(s.path)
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
	return writeAtomic(s.path, content)
}

// writeAtomic replaces the file via temp+rename so a crash mid-write cannot
// leave MEMORY.md truncated or half-written.
func writeAtomic(path, content string) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".memory-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp) // no-op once renamed
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.WriteString(content); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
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
