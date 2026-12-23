//go:build audit

package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// `migrate --force` replaced the config and the memory file with no copy kept.
func TestAuditBackupFile(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 23, 7, 0, 0, 0, time.UTC)

	// Nothing to back up: no file, or an empty one.
	if bak, err := backupFile(filepath.Join(dir, "absent"), now); err != nil || bak != "" {
		t.Fatalf("absent file: %q, %v", bak, err)
	}
	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if bak, err := backupFile(empty, now); err != nil || bak != "" {
		t.Fatalf("empty file: %q, %v", bak, err)
	}

	p := filepath.Join(dir, "MEMORY.md")
	if err := os.WriteFile(p, []byte("notes the agent wrote"), 0o600); err != nil {
		t.Fatal(err)
	}
	bak, err := backupFile(p, now)
	if err != nil {
		t.Fatal(err)
	}
	if bak != p+".bak-20261223T070000Z" {
		t.Errorf("backup name = %q", bak)
	}
	got, err := os.ReadFile(bak)
	if err != nil || string(got) != "notes the agent wrote" {
		t.Fatalf("backup content = %q, %v", got, err)
	}
	if fi, _ := os.Stat(bak); fi.Mode().Perm() != 0o600 {
		t.Errorf("backup mode = %v, want 0600", fi.Mode().Perm())
	}

	// A second backup in the same second must not overwrite the first.
	if err := os.WriteFile(p, []byte("newer"), 0o600); err != nil {
		t.Fatal(err)
	}
	bak2, err := backupFile(p, now)
	if err != nil {
		t.Fatal(err)
	}
	if bak2 == bak {
		t.Fatal("the second backup reused the first one's name")
	}
	if got, _ := os.ReadFile(bak); string(got) != "notes the agent wrote" {
		t.Error("the first backup was overwritten")
	}
}
