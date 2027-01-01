# gcrab config schema & compatibility

gcrab makes an explicit promise that both incumbents break: **your working
config keeps working across upgrades, and a downgrade is a supported, boring
operation** — not a surprise breakage. OpenClaw's most-upvoted community
complaint is "every update ships more bugs," with config-shape changes across
~13 releases/month breaking working setups. gcrab treats config compatibility as
a contract.

## The version field

Every config carries a `schema_version` integer:

```json
{
  "schema_version": 1,
  "provider": "anthropic",
  ...
}
```

- The binary declares the schema it fully understands as `CurrentSchemaVersion`
  (currently **1**).
- `gcrab init` and `Save()` always write the current version.
- A pre-versioning config (no `schema_version`) is adopted as the **v1
  baseline** silently on load — legacy configs Just Work.

## Compatibility rules

**Additive changes never bump the version.** A new *optional* field is
backward-compatible by construction:

- An **old binary** reading a **new config** ignores keys it doesn't know.
- A **new binary** reading an **old config** fills the missing key with its
  default.

So adding a setting is safe in both directions and does **not** change
`schema_version`. (v0.3.0 added the optional `service` block this way; see
[SERVICE.md](SERVICE.md).)

**The version bumps only for breaking changes** — a field renamed, removed, or
given new meaning. When that happens gcrab migrates your config *forward* on
load and prints exactly what changed:

```
config notice: config field "foo" is deprecated; its value was migrated to "bar" — update your config to silence this notice
```

The migration runs in memory; your file on disk is untouched until you next
`Save()`. `gcrab doctor` shows the same notices under the **config schema**
check.

## Upgrade (vN → vN+1)

Just run the newer binary. Your vN config loads, is migrated forward in memory,
and every renamed/removed field is reported as a `config notice:`. Nothing fails.

## Downgrade (vN+1 → vN) — the supported rollback

Because gcrab ships as a **single static binary**, rolling back is atomic: keep
the previous binary (or re-download the prior release) and run it. There is no
package tree to unwind and no daemon migration to reverse.

A config written by a **newer** gcrab loads on an **older** binary safely:

- Settings the old binary understands are applied normally.
- Settings introduced *after* the old binary's schema are **ignored** (JSON
  decoding drops unknown keys), and the old binary prints:

  ```
  config notice: config declares schema v2 but this gcrab understands up to v1; settings newer than v1 are ignored — upgrade gcrab, or see docs/CONFIG-SCHEMA.md for the supported downgrade path
  ```

The old binary keeps its `schema_version` stamp when it saves, so a downgrade
never silently rewrites your file to a version the running binary can't fully
honor. If you want a clean downgrade, run the older `gcrab init` to regenerate a
config at that binary's schema, or hand-edit `schema_version` down and remove any
newer fields the notice named.

## For contributors: adding a migration

1. Add the new field / rename in `config.go`.
2. If it's purely additive, **stop** — no version bump, no migration.
3. If it renames or removes a field, bump `CurrentSchemaVersion` and append one
   step to `schemaMigrations` in `schema.go`:

   ```go
   var schemaMigrations = []schemaMigration{
       {From: 1, Apply: func(raw map[string]any) []string {
           return renameField(raw, "old_key", "new_key")
       }},
   }
   ```

4. Add a test asserting a vN config loads on vN+1 with the expected notice (see
   `schema_test.go`).
