package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A pre-versioning config (no schema_version) must load and be adopted as the
// v1 baseline SILENTLY — no deprecation noise on every legacy load.
func TestMigrateLegacyUnversioned(t *testing.T) {
	raw := map[string]any{"provider": "anthropic"}
	notices := migrate(raw, schemaMigrations, CurrentSchemaVersion)
	if len(notices) != 0 {
		t.Fatalf("legacy config should migrate silently, got %v", notices)
	}
	if rawVersion(raw) != CurrentSchemaVersion {
		t.Fatalf("legacy config not stamped current: v%d", rawVersion(raw))
	}
}

// A config newer than this binary understands must LOAD (unknown fields ignored)
// with a clear notice pointing at the downgrade path — never a hard failure.
// This is the safe-rollback promise.
func TestMigrateNewerConfigTolerated(t *testing.T) {
	raw := map[string]any{"schema_version": float64(CurrentSchemaVersion + 5)}
	notices := migrate(raw, schemaMigrations, CurrentSchemaVersion)
	if len(notices) == 0 {
		t.Fatal("a newer-than-supported config must produce a downgrade notice")
	}
	if !strings.Contains(notices[0], "CONFIG-SCHEMA.md") {
		t.Fatalf("downgrade notice should point at docs: %q", notices[0])
	}
	if rawVersion(raw) != CurrentSchemaVersion {
		t.Fatalf("newer config should be clamped to supported version, got v%d", rawVersion(raw))
	}
}

// The migration framework itself: a registered rename step must move the value
// to the new key and emit a deprecation notice. Proven with a synthetic step so
// the machinery is tested before the first real rename lands.
func TestMigrationChainRenamesAndNotifies(t *testing.T) {
	synthetic := []schemaMigration{{
		From: 1,
		Apply: func(raw map[string]any) []string {
			return renameField(raw, "old_name", "new_name")
		},
	}}
	raw := map[string]any{"schema_version": float64(1), "old_name": "value"}
	notices := migrate(raw, synthetic, 2)
	if raw["new_name"] != "value" {
		t.Fatalf("value not migrated to new key: %v", raw)
	}
	if _, stale := raw["old_name"]; stale {
		t.Fatal("deprecated key should be removed")
	}
	if len(notices) != 1 || !strings.Contains(notices[0], "old_name") {
		t.Fatalf("expected a deprecation notice naming the field, got %v", notices)
	}
	if rawVersion(raw) != 2 {
		t.Fatalf("chain should stamp target version, got v%d", rawVersion(raw))
	}
}

// renameField must not clobber a value already present under the new key.
func TestRenameFieldDoesNotClobber(t *testing.T) {
	raw := map[string]any{"old": "OLD", "new": "NEW"}
	renameField(raw, "old", "new")
	if raw["new"] != "NEW" {
		t.Fatalf("rename clobbered existing new key: %v", raw)
	}
}

// End-to-end through Load: an unversioned config on disk loads, validates, and
// is stamped at the current schema version.
func TestLoadStampsSchemaVersion(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	// A minimal legacy config with NO schema_version.
	if err := os.WriteFile(cfgPath, []byte(`{"provider":"anthropic"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GCRAB_CONFIG", cfgPath)
	cfg, err := Load()
	if err != nil {
		t.Fatalf("load failed: %v", err)
	}
	if cfg.SchemaVersion != CurrentSchemaVersion {
		t.Fatalf("loaded config not stamped current: v%d", cfg.SchemaVersion)
	}
	if len(cfg.Deprecations) != 0 {
		t.Fatalf("legacy load should be silent, got %v", cfg.Deprecations)
	}
	// A field the file omitted must still carry its default (merge-onto-defaults
	// must survive the map round-trip).
	if cfg.Agent.ContextBudgetTokens != Default().Agent.ContextBudgetTokens {
		t.Fatalf("defaults not preserved through migration: %d", cfg.Agent.ContextBudgetTokens)
	}
}

// Save then Load must round-trip cleanly with the version stamped.
func TestSaveWritesSchemaVersion(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	t.Setenv("GCRAB_CONFIG", cfgPath)
	c := Default()
	if err := c.Save(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatal(err)
	}
	if rawVersion(raw) != CurrentSchemaVersion {
		t.Fatalf("Save did not write schema_version: %v", raw["schema_version"])
	}
}
