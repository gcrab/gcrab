package channel

import (
	"os"
	"path/filepath"
	"testing"
)

// A message durably appended and then "handled" (committed) must not reappear;
// an appended-but-uncommitted message must survive a restart and be replayed.
func TestSpoolCrashRecovery(t *testing.T) {
	dir := t.TempDir()
	s, err := openSpool(dir)
	if err != nil {
		t.Fatal(err)
	}
	// Three messages arrive and are durably captured.
	for i := int64(10); i <= 12; i++ {
		if err := s.append(spoolItem{UpdateID: i, ChatID: 1, Text: "m"}); err != nil {
			t.Fatal(err)
		}
	}
	// Only the first is fully handled.
	if p := s.pending(); len(p) != 3 {
		t.Fatalf("expected 3 pending, got %d", len(p))
	}
	s.commit()
	s.close() // simulate a crash after handling one of three

	// Restart: the two un-committed messages must still be pending.
	s2, err := openSpool(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.close()
	p := s2.pending()
	if len(p) != 2 {
		t.Fatalf("crash lost messages: expected 2 pending after restart, got %d", len(p))
	}
	if p[0].UpdateID != 11 || p[1].UpdateID != 12 {
		t.Errorf("wrong messages replayed: %+v", p)
	}
	// The long-poll offset resumes past the last captured message.
	if s2.lastSpooled() != 12 {
		t.Errorf("lastSpooled = %d, want 12", s2.lastSpooled())
	}
}

// A redelivered update (server resent after a crash between capture and confirm)
// must be ignored, not double-processed.
func TestSpoolDedupesRedelivery(t *testing.T) {
	dir := t.TempDir()
	s, _ := openSpool(dir)
	defer s.close()
	_ = s.append(spoolItem{UpdateID: 5, ChatID: 1, Text: "a"})
	_ = s.append(spoolItem{UpdateID: 5, ChatID: 1, Text: "a"}) // redelivery
	_ = s.append(spoolItem{UpdateID: 4, ChatID: 1, Text: "old"})
	if p := s.pending(); len(p) != 1 {
		t.Fatalf("redelivery/old updates not deduped: %d pending", len(p))
	}
}

// After the spool is fully drained it compacts (truncates) so it doesn't grow
// without bound — but the durable state stays consistent.
func TestSpoolCompactsWhenDrained(t *testing.T) {
	dir := t.TempDir()
	s, _ := openSpool(dir)
	for i := int64(1); i <= 50; i++ {
		_ = s.append(spoolItem{UpdateID: i, ChatID: 1, Text: "x"})
	}
	for range s.pending() {
		s.commit()
	}
	s.close()
	fi, err := os.Stat(filepath.Join(dir, "telegram-spool.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() != 0 {
		t.Errorf("drained spool should compact to 0 bytes, got %d", fi.Size())
	}
	// Restart still resumes the offset from meta, even though the log is empty.
	s2, _ := openSpool(dir)
	defer s2.close()
	if s2.lastSpooled() != 50 {
		t.Errorf("offset lost after compaction: lastSpooled=%d want 50", s2.lastSpooled())
	}
	if len(s2.pending()) != 0 {
		t.Error("nothing should be pending after full drain")
	}
}
