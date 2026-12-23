package migrate

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/gcrab/gcrab/internal/config"
	"github.com/gcrab/gcrab/internal/memory"
)

// End-to-end for the behaviour `gcrab migrate` now relies on: imported memory
// goes to note files, nothing is cut at agent.memory_max_bytes, and content
// from the END of the import — exactly what the old capped single file dropped
// — is still recallable afterwards.
//
// This is the regression guard for the call site. Pointing cmdMigrate back at
// Seed would restore the truncation, and only an assertion on the late content
// catches that: the early content survives either way.
func TestImportedMemoryIsKeptWholeAndRecallable(t *testing.T) {
	src := t.TempDir()
	base := config.Default()
	base.Agent.MemoryMaxBytes = 512 // far below the fixture, as the 4 KB default is below a real set

	// Three sources. The marker each one carries is what SeedNotes splits on.
	write(t, filepath.Join(src, "memory", "2026-01-01.md"),
		"the anchor winch is rated to 900 kg\n\n"+strings.Repeat("filler one. ", 200))
	write(t, filepath.Join(src, "memory", "2026-02-02.md"),
		strings.Repeat("filler two. ", 200)+"\n\nthe canopy ribs are 6 mm glass fibre")
	write(t, filepath.Join(src, "memory", "2026-03-03.md"),
		strings.Repeat("filler three. ", 200)+"\n\nthe rudder stock is 40 mm bronze")

	cfg, mem, _, err := Import(src, OpenClaw, base)
	if err != nil {
		t.Fatal(err)
	}
	if len(mem) <= base.Agent.MemoryMaxBytes {
		t.Fatalf("fixture is only %d bytes, which does not exceed the %d-byte budget — the test would prove nothing",
			len(mem), base.Agent.MemoryMaxBytes)
	}

	// Exactly what cmdMigrate does.
	store := memory.New(t.TempDir(), cfg.Agent.MemoryMaxBytes)
	res, err := store.SeedNotes(MemoryNamespace, mem)
	if err != nil {
		t.Fatalf("SeedNotes: %v", err)
	}
	n := res.Written
	if n < 3 {
		t.Errorf("want at least one note per source file, got %d", n)
	}

	// Nothing was cut: the notes on disk hold at least as much as was imported.
	notes, err := store.Notes(MemoryNamespace)
	if err != nil {
		t.Fatal(err)
	}
	var total int
	for _, nt := range notes {
		total += nt.Size
	}
	if total < len(mem) {
		t.Errorf("notes hold %d bytes but %d were imported — %d bytes were lost",
			total, len(mem), len(mem)-total)
	}

	// Each fact is recallable, including the two that live at the END of their
	// source file and would have been dropped by the capped single file.
	for _, tc := range []struct{ query, want string }{
		{"how much can the anchor winch take?", "900 kg"},
		{"what are the canopy ribs made of?", "6 mm glass fibre"},
		{"what is the rudder stock?", "40 mm bronze"},
	} {
		got, picked := store.Recall(MemoryNamespace, tc.query, cfg.Agent.MemoryMaxBytes)
		if !strings.Contains(got, tc.want) {
			t.Errorf("recall for %q did not return %q (picked %v)", tc.query, tc.want, picked)
		}
		if len(got) > cfg.Agent.MemoryMaxBytes {
			t.Errorf("recall returned %d bytes, over the %d-byte per-turn budget", len(got), cfg.Agent.MemoryMaxBytes)
		}
	}
}

// Importing twice must replace the earlier import, not double it, and must
// leave notes the agent wrote itself alone.
func TestReimportReplacesItsOwnNotesAndSparesTheAgentsOwn(t *testing.T) {
	src := t.TempDir()
	base := config.Default()
	write(t, filepath.Join(src, "memory", "2026-01-01.md"), "the winch is rated to 900 kg")

	_, mem, _, err := Import(src, OpenClaw, base)
	if err != nil {
		t.Fatal(err)
	}
	store := memory.New(t.TempDir(), 4096)
	if _, err := store.SeedNotes(MemoryNamespace, mem); err != nil {
		t.Fatal(err)
	}
	// A note the agent wrote after the first import.
	if _, err := store.AppendNote(MemoryNamespace, "the operator prefers metric units"); err != nil {
		t.Fatal(err)
	}
	before, _ := store.Notes(MemoryNamespace)

	if _, err := store.SeedNotes(MemoryNamespace, mem); err != nil {
		t.Fatal(err)
	}
	after, _ := store.Notes(MemoryNamespace)
	if len(after) != len(before) {
		t.Errorf("re-import changed the note count from %d to %d (it should replace its own notes in place)",
			len(before), len(after))
	}
	got, _ := store.Recall(MemoryNamespace, "what units does the operator prefer?", 4096)
	if !strings.Contains(got, "metric units") {
		t.Error("re-import destroyed a note the agent wrote itself")
	}
}
