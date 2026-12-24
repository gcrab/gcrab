package migrate

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gcrab/gcrab/internal/config"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A synthesized Hermes install: bounded MEMORY.md/USER.md, a JSON config with a
// persona and allowlist, and a .env with secrets. Acceptance: point it at the
// dir and get a working config + seeded memory.
func TestImportHermes(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "MEMORY.md"), "- user prefers terse answers\n- timezone America/Los_Angeles")
	write(t, filepath.Join(dir, "USER.md"), "# About\nClay, ships marine software.")
	write(t, filepath.Join(dir, "config.json"), `{
		"provider": "anthropic",
		"model": "claude-sonnet-4-6",
		"persona": "You are a helpful, terse assistant.",
		"telegram": {"allowed_chat_ids": [111, 222]}
	}`)
	write(t, filepath.Join(dir, ".env"), "ANTHROPIC_API_KEY=sk-ant-secret\nTELEGRAM_BOT_TOKEN=123:abc\n")
	write(t, filepath.Join(dir, "run_agent.py"), "# entrypoint")

	cfg, mem, rep, err := Import(dir, Auto, config.Default())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Detected != Hermes {
		t.Fatalf("expected Hermes detection, got %s", rep.Detected)
	}
	if cfg.Provider != "anthropic" || cfg.Anthropic.Model != "claude-sonnet-4-6" {
		t.Fatalf("provider/model not mapped: %+v", cfg.Anthropic)
	}
	if cfg.Agent.SystemPrompt != "You are a helpful, terse assistant." {
		t.Fatalf("persona not mapped: %q", cfg.Agent.SystemPrompt)
	}
	if len(cfg.Telegram.AllowedChatIDs) != 2 {
		t.Fatalf("allowlist not mapped: %v", cfg.Telegram.AllowedChatIDs)
	}
	if !strings.Contains(mem, "terse answers") || !strings.Contains(mem, "ships marine software") {
		t.Fatalf("memory not imported: %q", mem)
	}
	// The imported config must be valid — the acceptance's "working config.json".
	if err := cfg.Validate(); err != nil {
		t.Fatalf("imported config invalid: %v", err)
	}
	// Secrets must be surfaced as guidance, never as raw values in the config.
	if cfg.Anthropic.APIKey != "" {
		t.Fatal("API key must NOT be copied into config")
	}
	if !hasSubstr(rep.Secrets, "ANTHROPIC_API_KEY") || !hasSubstr(rep.Secrets, "TELEGRAM_BOT_TOKEN") {
		t.Fatalf("secrets not surfaced: %v", rep.Secrets)
	}
}

// A synthesized OpenClaw install: TS monorepo markers, a nested JSON config, an
// Ollama-style local base URL, and a persona file.
func TestImportOpenClaw(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "package.json"), `{"name":"openclaw"}`)
	write(t, filepath.Join(dir, "config", "agent.json"), `{
		"agent": {
			"llm": {"provider": "openai", "base_url": "http://127.0.0.1:11434/v1", "model": "qwen3:8b"},
			"channels": {"telegram": {"allowlist": "555, 666"}}
		}
	}`)
	write(t, filepath.Join(dir, "persona.md"), "Act as a concise ops agent.")
	write(t, filepath.Join(dir, "node_modules", "junk.json"), `{"model":"should-be-ignored"}`)

	cfg, _, rep, err := Import(dir, Auto, config.Default())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Detected != OpenClaw {
		t.Fatalf("expected OpenClaw detection, got %s", rep.Detected)
	}
	if cfg.Provider != "openai-compat" {
		t.Fatalf("provider not inferred as openai-compat: %s", cfg.Provider)
	}
	if cfg.OpenAI.Model != "qwen3:8b" || !strings.Contains(cfg.OpenAI.BaseURL, "11434") {
		t.Fatalf("local model/base not mapped: %+v", cfg.OpenAI)
	}
	if cfg.Agent.SystemPrompt != "Act as a concise ops agent." {
		t.Fatalf("persona file not mapped: %q", cfg.Agent.SystemPrompt)
	}
	if len(cfg.Telegram.AllowedChatIDs) != 2 {
		t.Fatalf("comma-string allowlist not parsed: %v", cfg.Telegram.AllowedChatIDs)
	}
	// node_modules must be skipped — the ignored model must not have won.
	if cfg.OpenAI.Model == "should-be-ignored" {
		t.Fatal("node_modules was not skipped")
	}
}

// An empty / unrecognized directory imports cleanly, keeps gcrab defaults, and
// says so — no crash, a valid config, and a clear skip note.
func TestImportEmptyDirIsSafe(t *testing.T) {
	dir := t.TempDir()
	cfg, mem, rep, err := Import(dir, Auto, config.Default())
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("default-only config should be valid: %v", err)
	}
	if mem != "" {
		t.Fatalf("no memory expected, got %q", mem)
	}
	if !hasSubstr(rep.Skipped, "no recognizable config files") {
		t.Fatalf("empty dir should report nothing found: %v", rep.Skipped)
	}
}

// A non-existent source path is a clean error, not a panic.
func TestImportMissingDir(t *testing.T) {
	_, _, _, err := Import(filepath.Join(t.TempDir(), "nope"), Auto, config.Default())
	if err == nil {
		t.Fatal("expected an error for a missing source dir")
	}
}

// Explicit --from overrides auto-detection.
func TestImportExplicitSource(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "config.json"), `{"model":"claude-sonnet-4-6"}`)
	_, _, rep, err := Import(dir, Hermes, config.Default())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Source != Hermes {
		t.Fatalf("explicit source not honored: %s", rep.Source)
	}
}

// The real-world shape that first misclassified: an OpenClaw RUNTIME data dir
// (~/.openclaw) — per-agent workspaces plus canvas/browser panes and a USER.md
// memory file — must detect as OpenClaw, not Hermes.
func TestDetectOpenClawRuntimeDir(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "agents", "main"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "canvas"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "browser"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "FLEET.md"), "# fleet")
	write(t, filepath.Join(dir, "USER.md"), "operator notes") // present, but must NOT force Hermes
	write(t, filepath.Join(dir, ".env"), "OPENROUTER_API_KEY=or-xxx\n")

	_, _, rep, err := Import(dir, Auto, config.Default())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Detected != OpenClaw {
		t.Fatalf("OpenClaw runtime dir misdetected as %s", rep.Detected)
	}
}

// A placeholder model value ("default") must NOT be written as the model; the
// gcrab default is kept and the skip is reported.
func TestPlaceholderModelNotMapped(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "config.json"), `{"base_url":"https://openrouter.ai/api/v1","model":"default"}`)
	def := config.Default()
	cfg, _, rep, err := Import(dir, Auto, def)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.OpenAI.Model == "default" {
		t.Fatal("placeholder model 'default' was written into config")
	}
	if cfg.OpenAI.Model != def.OpenAI.Model {
		t.Fatalf("expected gcrab default model kept, got %q", cfg.OpenAI.Model)
	}
	if !hasSubstr(rep.Skipped, "placeholder") {
		t.Fatalf("placeholder model should be reported as skipped: %v", rep.Skipped)
	}
}

func hasSubstr(list []string, sub string) bool {
	for _, s := range list {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// --- SOUL.md, directory memory, credential redaction -------------------
//
// Fixtures only; nothing here reads a real OpenClaw install.

// SOUL.md was not recognised at all, so every one on an install was skipped
// and the import reported "persona — none found".
func TestSoulFileBecomesTheSystemPrompt(t *testing.T) {
	src := t.TempDir()
	write(t, filepath.Join(src, "SOUL.md"), "I am the soul of this agent.")

	_, _, rep, err := Import(src, OpenClaw, config.Default())
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(rep.Mapped, "\n")
	if !strings.Contains(joined, "SOUL.md") {
		t.Errorf("SOUL.md was not mapped to the system prompt; mapped=%v skipped=%v", rep.Mapped, rep.Skipped)
	}
}

func TestSoulFileContentReachesTheConfig(t *testing.T) {
	src := t.TempDir()
	const soul = "I am the soul of this agent."
	write(t, filepath.Join(src, "SOUL.md"), soul)

	cfg, _, _, err := Import(src, OpenClaw, config.Default())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Agent.SystemPrompt != soul {
		t.Errorf("system prompt = %q, want the SOUL.md body", cfg.Agent.SystemPrompt)
	}
}

// An install with both files must resolve deterministically, not by whichever
// the directory walk reached first. SOUL.md is the identity; AGENTS.md
// describes how the agent operates.
func TestSoulWinsOverAgentsMd(t *testing.T) {
	src := t.TempDir()
	write(t, filepath.Join(src, "AGENTS.md"), "OPERATIONS DOC")
	write(t, filepath.Join(src, "SOUL.md"), "SOUL DOC")

	cfg, _, _, err := Import(src, OpenClaw, config.Default())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Agent.SystemPrompt != "SOUL DOC" {
		t.Errorf("system prompt = %q, want SOUL DOC (SOUL.md must outrank AGENTS.md)", cfg.Agent.SystemPrompt)
	}
}

// 109 of 129 memory files on a real install were dated or topic-named
// markdown inside a memory/ directory, which name matching missed entirely.
func TestDatedFilesInsideAMemoryDirAreImported(t *testing.T) {
	src := t.TempDir()
	write(t, filepath.Join(src, "MEMORY.md"), "the classic one")
	write(t, filepath.Join(src, "memory", "2026-03-20.md"), "DATED NOTE")
	write(t, filepath.Join(src, "memory", "2026-02-08-playbook.md"), "TOPIC NOTE")

	_, mem, rep, err := Import(src, OpenClaw, config.Default())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"the classic one", "DATED NOTE", "TOPIC NOTE"} {
		if !strings.Contains(mem, want) {
			t.Errorf("memory missing %q; got %d bytes", want, len(mem))
		}
	}
	if !strings.Contains(strings.Join(rep.Mapped, "\n"), "3 file(s)") {
		t.Errorf("report should name the file count, mapped=%v", rep.Mapped)
	}
}

// A markdown file NOT under a memory/ dir and not named memory* is not memory.
func TestOrdinaryMarkdownIsNotTreatedAsMemory(t *testing.T) {
	src := t.TempDir()
	write(t, filepath.Join(src, "docs", "2026-03-20.md"), "RELEASE NOTES")

	_, mem, _, err := Import(src, OpenClaw, config.Default())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(mem, "RELEASE NOTES") {
		t.Errorf("an unrelated .md was imported as memory: %q", mem)
	}
}

// Memory is injected into the system prompt every turn, so a credential in a
// memory file is handed to the model on every request. Importing it as-is
// would copy the credential into a second system.
func TestCredentialsAreRedactedFromImportedMemory(t *testing.T) {
	src := t.TempDir()
	const token = "1234567890:AA" + "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	write(t, filepath.Join(src, "memory", "2026-04-27-bot-fix.md"),
		"fixed the bot. token was "+token+" and it works now.")

	_, mem, rep, err := Import(src, OpenClaw, config.Default())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(mem, token) {
		t.Error("the credential survived into the imported memory")
	}
	if !strings.Contains(mem, "REDACTED") {
		t.Errorf("the redaction must be visible in the memory, got %q", mem)
	}
	// Surrounding prose is preserved: only the secret goes.
	if !strings.Contains(mem, "fixed the bot") || !strings.Contains(mem, "it works now") {
		t.Errorf("redaction damaged the surrounding note: %q", mem)
	}
	joined := strings.Join(rep.Secrets, "\n")
	if !strings.Contains(joined, "telegram bot token") || !strings.Contains(joined, "REDACTED") {
		t.Errorf("the report must name what was redacted, secrets=%v", rep.Secrets)
	}
	// And must never contain the value itself.
	if strings.Contains(joined, token) {
		t.Error("the report leaked the credential value")
	}
}

func TestRedactionReportsCountsNotValues(t *testing.T) {
	body := "a sk-or-v1-" + strings.Repeat("a", 40) + " and gho_" + strings.Repeat("b", 40) + " end"
	out, found := redactCredentials(body)
	if found["openrouter key"] != 1 || found["github token"] != 1 {
		t.Errorf("counts = %v, want one of each", found)
	}
	if strings.Contains(out, strings.Repeat("a", 40)) || strings.Contains(out, strings.Repeat("b", 40)) {
		t.Errorf("a credential body survived: %q", out)
	}
	if !strings.Contains(out, "a ") || !strings.Contains(out, " end") {
		t.Errorf("surrounding text damaged: %q", out)
	}
}

// Narrow by design: a false positive silently mangles an agent's memory.
func TestRedactionLeavesOrdinaryTextAlone(t *testing.T) {
	for _, in := range []string{
		"no secrets here",
		"sk-or-v1-short",             // below the length floor
		"the build id is 1234567890", // digits alone
		"see ghp_ in the docs",       // prefix with no body
		"AKIAFOO",                    // too short
		"a hash: 0123456789abcdef0123456789abcdef",
	} {
		out, found := redactCredentials(in)
		if out != in || len(found) != 0 {
			t.Errorf("redactCredentials(%q) = %q, found=%v; want unchanged", in, out, found)
		}
	}
}

// The 4 KB default cap would silently discard most of a real memory set. The
// import must say so rather than let the operator discover it afterwards.
// Memory over the per-turn budget is kept whole as notes, and the report says
// how the budget applies instead of warning about a truncation that no longer
// happens.
func TestOversizeMemoryIsKeptAndTheBudgetExplained(t *testing.T) {
	src := t.TempDir()
	base := config.Default()
	base.Agent.MemoryMaxBytes = 512
	write(t, filepath.Join(src, "memory", "big.md"), strings.Repeat("x", 4096))

	_, _, rep, err := Import(src, OpenClaw, base)
	if err != nil {
		t.Fatal(err)
	}
	if hasSubstr(rep.Skipped, "TRUNCATED") {
		t.Errorf("nothing is truncated any more, skipped=%v", rep.Skipped)
	}
	if !hasSubstr(rep.Mapped, "kept as searchable notes") {
		t.Errorf("the report must say how the recall budget applies, mapped=%v", rep.Mapped)
	}
}
