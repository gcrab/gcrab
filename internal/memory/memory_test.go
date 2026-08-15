package memory

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Two namespaces must never see each other's notes — that is the whole point of
// per-project isolation. A leak here means one Telegram chat could read (or
// overwrite) another's memory.
func TestNamespaceIsolation(t *testing.T) {
	m := New(t.TempDir(), 4096)
	if err := m.Append("projA", "secret from A"); err != nil {
		t.Fatal(err)
	}
	if err := m.Append("projB", "note from B"); err != nil {
		t.Fatal(err)
	}
	a, b := m.Read("projA"), m.Read("projB")
	if !strings.Contains(a, "secret from A") || strings.Contains(a, "note from B") {
		t.Fatalf("projA leaked or lost content: %q", a)
	}
	if !strings.Contains(b, "note from B") || strings.Contains(b, "secret from A") {
		t.Fatalf("projB leaked or lost content: %q", b)
	}
	if m.Read("neverwritten") != "" {
		t.Fatal("unknown namespace should read empty")
	}
}

// A namespace with path-traversal or separators must not escape the memory dir.
// Without sanitizing, ns="../../etc/passwd" would write outside <data_dir>.
func TestNamespaceSanitizedToDir(t *testing.T) {
	dir := t.TempDir()
	m := New(dir, 4096)
	if err := m.Append("../../escape", "should stay contained"); err != nil {
		t.Fatal(err)
	}
	memDir := filepath.Join(dir, "memory")
	// The written file must live directly under <data_dir>/memory.
	got := m.Path("../../escape")
	if filepath.Dir(got) != memDir {
		t.Fatalf("namespace escaped memory dir: %s", got)
	}
	// And nothing should have been created outside memDir.
	if _, err := os.Stat(filepath.Join(dir, "escape")); err == nil {
		t.Fatal("path traversal wrote outside memory dir")
	}
}

// The Namespaces() listing is what doctor reports; it must enumerate exactly the
// namespaces that have been written.
func TestNamespacesListing(t *testing.T) {
	m := New(t.TempDir(), 4096)
	_ = m.Append("alpha", "x")
	_ = m.Append("beta", "y")
	got := map[string]bool{}
	for _, n := range m.Namespaces() {
		got[n] = true
	}
	if !got["alpha"] || !got["beta"] {
		t.Fatalf("missing namespaces: %v", got)
	}
}

// Upgraders with a pre-namespacing MEMORY.md must not lose their notes: the file
// migrates into the "default" namespace exactly once and the legacy file is
// removed.
func TestLegacyMigration(t *testing.T) {
	dir := t.TempDir()
	legacy := filepath.Join(dir, "MEMORY.md")
	if err := os.WriteFile(legacy, []byte("- 2026-01-01 — old note\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	m := New(dir, 4096)
	if !strings.Contains(m.Read(DefaultNamespace), "old note") {
		t.Fatal("legacy MEMORY.md was not migrated to default namespace")
	}
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Fatal("legacy MEMORY.md should be removed after migration")
	}
}

// Migration must not clobber an existing default namespace (e.g. a second New()
// on a dir that already migrated, or a data dir carrying both files).
func TestLegacyMigrationDoesNotClobber(t *testing.T) {
	dir := t.TempDir()
	memDir := filepath.Join(dir, "memory")
	if err := os.MkdirAll(memDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(memDir, "default.md"), []byte("- keep me\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "MEMORY.md"), []byte("- legacy\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	m := New(dir, 4096)
	if got := m.Read(DefaultNamespace); !strings.Contains(got, "keep me") || strings.Contains(got, "legacy") {
		t.Fatalf("migration clobbered existing default namespace: %q", got)
	}
}
