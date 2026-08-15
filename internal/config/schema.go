package config

import "fmt"

// CurrentSchemaVersion is the config schema this binary writes and fully
// understands. It is bumped only when a field is renamed, removed, or changes
// meaning — never for purely additive fields, which are backward-compatible by
// construction (an old binary ignores unknown keys; a new binary defaults a
// missing one).
//
// The promise (see docs/CONFIG-SCHEMA.md): a config written by version vN loads
// on vN+1 with clear deprecation notices rather than a crash, and because gcrab
// ships as a single static binary, downgrading is just running the older binary
// — which tolerates a newer config by ignoring settings it doesn't know.
const CurrentSchemaVersion = 1

// schemaMigration upgrades a raw config object one version forward (From →
// From+1), returning human-readable notices for anything it renamed or
// deprecated so the operator sees exactly what changed.
type schemaMigration struct {
	From  int
	Apply func(raw map[string]any) []string
}

// schemaMigrations is the ordered upgrade chain. It is intentionally empty at
// v1 — v1 is the first versioned schema, so nothing is deprecated yet. A future
// field rename appends a step here; the machinery below (and its tests) already
// exercises the rename/notice path so the first real migration is a one-liner.
var schemaMigrations []schemaMigration

// rawVersion reads the declared schema_version from a decoded config object.
// JSON numbers decode as float64; a pre-versioning config has no such key and
// reports 0.
func rawVersion(raw map[string]any) int {
	switch v := raw["schema_version"].(type) {
	case float64:
		return int(v)
	case int:
		return v
	}
	return 0
}

// migrate upgrades raw in place from its declared version up to target, applying
// each registered step in order and collecting deprecation notices.
//
//   - A pre-versioning config (version 0) is adopted as the v1 baseline
//     silently: the current field layout IS v1, so there is nothing to warn
//     about and a notice on every legacy load would just be noise.
//   - A config NEWER than this binary understands (version > target) is
//     tolerated, not rejected: the JSON decoder already ignores keys this
//     version doesn't know, so the config still loads. A clear notice points at
//     the documented downgrade path. This is what makes rolling the static
//     binary back safe.
func migrate(raw map[string]any, migrations []schemaMigration, target int) []string {
	from := rawVersion(raw)
	if from == 0 {
		from = 1 // adopt legacy/unversioned config as the v1 baseline
	}
	var notices []string
	if from > target {
		notices = append(notices, fmt.Sprintf(
			"config declares schema v%d but this gcrab understands up to v%d; settings newer than v%d are ignored — upgrade gcrab, or see docs/CONFIG-SCHEMA.md for the supported downgrade path",
			from, target, target))
		raw["schema_version"] = float64(target)
		return notices
	}
	for v := from; v < target; v++ {
		for _, m := range migrations {
			if m.From == v {
				notices = append(notices, m.Apply(raw)...)
			}
		}
	}
	raw["schema_version"] = float64(target)
	return notices
}

// renameField moves a value from an old JSON key to a new one (if present and
// the new key is unset), returning a deprecation notice. It is the building
// block real migrations will use; kept here so the pattern is uniform and
// tested.
func renameField(raw map[string]any, oldKey, newKey string) []string {
	v, ok := raw[oldKey]
	if !ok {
		return nil
	}
	if _, exists := raw[newKey]; !exists {
		raw[newKey] = v
	}
	delete(raw, oldKey)
	return []string{fmt.Sprintf("config field %q is deprecated; its value was migrated to %q — update your config to silence this notice", oldKey, newKey)}
}
