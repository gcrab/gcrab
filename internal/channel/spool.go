package channel

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
)

// spool is a durable, crash-safe inbound-message queue for the Telegram channel.
//
// The failure it prevents: an agent that reads a message, acknowledges it to the
// server, then drops it (a full worker pool) or loses it in a crash before it
// runs. gcrab instead appends every accepted message to an on-disk log BEFORE
// acting on it, advances a persisted cursor only after the message is fully
// handled, and resumes un-handled messages on restart. Messages are processed
// in order (at-least-once); a crash mid-handle reprocesses that one message
// rather than losing it.
//
// The highest spooled update_id doubles as the Telegram long-poll offset, so a
// restart resumes from exactly after the last durably-captured message and the
// server never redelivers something already on disk.
type spool struct {
	mu       sync.Mutex
	dir      string
	logPath  string
	metaPath string
	f        *os.File
	items    []spoolItem
	meta     spoolMeta
	notify   chan struct{}
}

type spoolItem struct {
	UpdateID int64  `json:"u"`
	ChatID   int64  `json:"c"`
	Text     string `json:"t"`
}

type spoolMeta struct {
	LastSpooled int64 `json:"last_spooled"` // highest update_id ever appended
	Processed   int   `json:"processed"`    // count of items fully handled
}

func openSpool(dir string) (*spool, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	s := &spool{
		dir:      dir,
		logPath:  filepath.Join(dir, "telegram-spool.jsonl"),
		metaPath: filepath.Join(dir, "telegram-spool.meta"),
		notify:   make(chan struct{}, 1),
	}
	if err := s.load(); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(s.logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	s.f = f
	return s, nil
}

func (s *spool) load() error {
	if b, err := os.ReadFile(s.metaPath); err == nil {
		_ = json.Unmarshal(b, &s.meta)
	}
	f, err := os.Open(s.logPath) // #nosec G304 -- fixed path in the data dir
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		var it spoolItem
		if json.Unmarshal(sc.Bytes(), &it) == nil {
			s.items = append(s.items, it)
		}
	}
	// Guard against a corrupt/truncated meta: never claim more processed than exist.
	if s.meta.Processed > len(s.items) {
		s.meta.Processed = len(s.items)
	}
	return sc.Err()
}

// lastSpooled is the highest update_id ever accepted (the long-poll offset base).
func (s *spool) lastSpooled() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.meta.LastSpooled
}

// append durably records a message and wakes the drainer. Idempotent against a
// redelivered update (update_id already seen is ignored).
func (s *spool) append(it spoolItem) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if it.UpdateID <= s.meta.LastSpooled {
		return nil // already captured (server redelivery after a crash)
	}
	b, err := json.Marshal(it)
	if err != nil {
		return err
	}
	if _, err := s.f.Write(append(b, '\n')); err != nil {
		return err
	}
	if err := s.f.Sync(); err != nil { // durable before we act or advance the offset
		return err
	}
	s.items = append(s.items, it)
	s.meta.LastSpooled = it.UpdateID
	s.persist()
	select {
	case s.notify <- struct{}{}:
	default:
	}
	return nil
}

// pending returns the not-yet-handled items in order.
func (s *spool) pending() []spoolItem {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.meta.Processed >= len(s.items) {
		return nil
	}
	out := make([]spoolItem, len(s.items)-s.meta.Processed)
	copy(out, s.items[s.meta.Processed:])
	return out
}

// commit advances the cursor past one handled item.
func (s *spool) commit() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.meta.Processed < len(s.items) {
		s.meta.Processed++
		s.persist()
	}
	// Compact once fully drained: truncate the log so it doesn't grow forever.
	if s.meta.Processed == len(s.items) && len(s.items) > 0 {
		if err := s.f.Truncate(0); err == nil {
			_, _ = s.f.Seek(0, 0)
			s.items = s.items[:0]
			s.meta.Processed = 0
			s.persist()
		}
	}
}

// persist writes the meta atomically. Caller holds mu.
func (s *spool) persist() {
	b, err := json.Marshal(s.meta)
	if err != nil {
		return
	}
	tmp := s.metaPath + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, s.metaPath)
	}
}

func (s *spool) close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.f != nil {
		return s.f.Close()
	}
	return nil
}
