//go:build audit

package migrate

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gcrab/gcrab/internal/config"
	"github.com/gcrab/gcrab/internal/eventlog"
)

// Each test here reproduces a finding from the review of the migrate import
// and fails against the code as first written.

func twoTurnSession(t *testing.T, src, name string) {
	t.Helper()
	writeSession(t, src, name+".jsonl", []rec{
		userRec("a", "", "2026-01-01T00:00:00Z", "hello"),
		asstRec("b", "a", "2026-01-01T00:00:01Z", "hi there"),
	})
}

// The log is append-only, so a second --history run appended every record
// again and each session read as the same conversation twice.
func TestAuditHistoryRerunDoesNotDuplicateSessions(t *testing.T) {
	src, data := t.TempDir(), t.TempDir()
	twoTurnSession(t, src, "s1")

	if _, err := ImportHistory(src, data, HistoryOptions{}); err != nil {
		t.Fatal(err)
	}
	first, err := eventlog.Read(data, "s1")
	if err != nil {
		t.Fatal(err)
	}

	rep, err := ImportHistory(src, data, HistoryOptions{})
	if err != nil {
		t.Fatal(err)
	}
	second, err := eventlog.Read(data, "s1")
	if err != nil {
		t.Fatal(err)
	}
	if len(second) != len(first) {
		t.Fatalf("re-running the import grew the session from %d to %d events", len(first), len(second))
	}
	if rep.AlreadyPresent != 1 || rep.Sessions != 0 || rep.Imported != 0 {
		t.Errorf("second run: already=%d sessions=%d imported=%d, want 1, 0, 0", rep.AlreadyPresent, rep.Sessions, rep.Imported)
	}
	if st, err := eventlog.VerifyChain(data, "s1"); err != nil || !st.Intact() {
		t.Errorf("chain after re-run: %+v, %v", st, err)
	}

	// A session added to the source later is still picked up.
	twoTurnSession(t, src, "s2")
	rep, err = ImportHistory(src, data, HistoryOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Sessions != 1 || rep.AlreadyPresent != 1 {
		t.Errorf("third run: sessions=%d already=%d, want 1 and 1", rep.Sessions, rep.AlreadyPresent)
	}
}

// Two agents can hold a session file with the same name. They used to be
// appended into one log, producing a transcript that never happened.
func TestAuditSameSessionNameUnderTwoAgentsStaysSeparate(t *testing.T) {
	src, data := t.TempDir(), t.TempDir()
	twoTurnSession(t, src, "dup") // agents/main/sessions/dup.jsonl
	other := filepath.Join(src, "agents", "scout", "sessions")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(src, "agents", "main", "sessions", "dup.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, "dup.jsonl"), b, 0o600); err != nil {
		t.Fatal(err)
	}

	rep, err := ImportHistory(src, data, HistoryOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Sessions != 2 {
		t.Fatalf("sessions=%d, want 2 (%v)", rep.Sessions, rep.Notes)
	}
	a, _ := eventlog.Read(data, "dup")
	c, _ := eventlog.Read(data, "scout-dup")
	if len(a) != 3 || len(c) != 3 {
		t.Errorf("dup has %d events and scout-dup has %d, want 3 and 3", len(a), len(c))
	}
}

// Installs keep other JSON Lines files (cron runs, ledgers). Only a .jsonl in
// a sessions/ directory is a conversation.
func TestAuditOnlySessionDirsAreTreatedAsSessions(t *testing.T) {
	src, data := t.TempDir(), t.TempDir()
	twoTurnSession(t, src, "real")
	write(t, filepath.Join(src, "cron", "runs.jsonl"), `{"type":"message","id":"x","message":{"role":"user","content":"not a chat"}}`+"\n")

	rep, err := ImportHistory(src, data, HistoryOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Sessions != 1 || rep.OtherJSONL != 1 {
		t.Errorf("sessions=%d other=%d, want 1 and 1", rep.Sessions, rep.OtherJSONL)
	}
	if evs, _ := eventlog.Read(data, "runs"); len(evs) != 0 {
		t.Error("a .jsonl outside sessions/ was imported as a conversation")
	}
}

// A symlink in the source must not be followed: its target would be copied
// into memory (and so into every prompt), into the persona, or into a log.
func TestAuditSymlinksAreNotFollowed(t *testing.T) {
	src, data, outside := t.TempDir(), t.TempDir(), t.TempDir()
	secret := filepath.Join(outside, "secret.md")
	write(t, secret, "OUTSIDE-THE-SOURCE")
	sess := filepath.Join(outside, "x.jsonl")
	write(t, sess, `{"type":"message","id":"x","timestamp":"2026-01-01T00:00:00Z","message":{"role":"user","content":"OUTSIDE-THE-SOURCE"}}`+"\n")

	write(t, filepath.Join(src, "memory", "real.md"), "a real note")
	if err := os.Symlink(secret, filepath.Join(src, "memory", "link.md")); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	if err := os.Symlink(secret, filepath.Join(src, "SOUL.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(src, "agents", "main", "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(sess, filepath.Join(src, "agents", "main", "sessions", "x.jsonl")); err != nil {
		t.Fatal(err)
	}

	cfg, mem, rep, err := Import(src, OpenClaw, config.Default())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(mem, "OUTSIDE-THE-SOURCE") {
		t.Error("a symlinked memory file was read into memory")
	}
	if strings.Contains(cfg.Agent.SystemPrompt, "OUTSIDE-THE-SOURCE") {
		t.Error("a symlinked SOUL.md became the system prompt")
	}
	if !strings.Contains(mem, "a real note") {
		t.Error("the real memory file was lost")
	}
	if !hasSubstr(rep.Skipped, "symlink") {
		t.Errorf("the report must say symlinks were skipped: %v", rep.Skipped)
	}

	hrep, err := ImportHistory(src, data, HistoryOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if hrep.Sessions != 0 || hrep.Symlinks != 1 {
		t.Errorf("history: sessions=%d symlinks=%d, want 0 and 1", hrep.Sessions, hrep.Symlinks)
	}

	// readCapped itself refuses, whatever the walk does.
	if _, _, err := readCapped(filepath.Join(src, "SOUL.md"), maxBytes); err == nil {
		t.Error("readCapped followed a symlink")
	}
}

// Only the BEGIN line of a private key was matched, so the key body stayed in
// memory under a notice saying it had been removed.
func TestAuditPrivateKeyBodyIsRedacted(t *testing.T) {
	body := "MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC7\nVJTUt9Us8cKjMzEfYyjiWA4R4ypbHqGC0S1m5Ez3bJ5Fq1Xw\n"
	for name, text := range map[string]string{
		"with END":    "before\n-----BEGIN OPENSSH PRIVATE KEY-----\n" + body + "-----END OPENSSH PRIVATE KEY-----\nafter",
		"pkcs8":       "before\n-----BEGIN PRIVATE KEY-----\n" + body + "-----END PRIVATE KEY-----\nafter",
		"encrypted":   "before\n-----BEGIN ENCRYPTED PRIVATE KEY-----\n" + body + "-----END ENCRYPTED PRIVATE KEY-----\nafter",
		"pgp":         "before\n-----BEGIN PGP PRIVATE KEY BLOCK-----\n\n" + body + "-----END PGP PRIVATE KEY BLOCK-----\nafter",
		"without END": "before\n-----BEGIN RSA PRIVATE KEY-----\n" + body + "\nafter",
	} {
		out, found := redactCredentials(text)
		if strings.Contains(out, "MIIEvQIBADANBg") || strings.Contains(out, "VJTUt9Us8cKjMzEf") {
			t.Errorf("%s: the key body survived redaction: %q", name, out)
		}
		if found["private key block"] != 1 {
			t.Errorf("%s: counts = %v, want one private key block", name, found)
		}
		if !strings.Contains(out, "before") || !strings.Contains(out, "after") {
			t.Errorf("%s: redaction damaged the surrounding text: %q", name, out)
		}
	}
}

func TestAuditMoreCredentialShapesAreRedacted(t *testing.T) {
	for kind, tok := range map[string]string{
		"github token":   "github_pat_" + strings.Repeat("A1b2", 20),
		"openai key":     "sk-" + strings.Repeat("a1B2", 12),
		"google api key": "AIza" + strings.Repeat("x", 35),
	} {
		out, found := redactCredentials("key is " + tok + " ok")
		if strings.Contains(out, tok) {
			t.Errorf("%s survived redaction", kind)
		}
		if found[kind] != 1 {
			t.Errorf("%s: counts = %v", kind, found)
		}
	}
	// Ordinary text that merely starts the same way is left alone.
	for _, s := range []string{"sk-learn is a library", "the task-force met", "AIza is not a key", "github_pat_ is the prefix"} {
		if out, found := redactCredentials(s); out != s || len(found) != 0 {
			t.Errorf("redaction changed ordinary text %q → %q", s, out)
		}
	}
}

// Persona files and chat history were never passed through redaction at all.
func TestAuditPersonaAndHistoryAreRedacted(t *testing.T) {
	const token = "1234567890:AA" + "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	src, data := t.TempDir(), t.TempDir()
	write(t, filepath.Join(src, "SOUL.md"), "You are the bot. Your token is "+token+".")
	writeSession(t, src, "s1.jsonl", []rec{
		userRec("a", "", "2026-01-01T00:00:00Z", "my token is "+token),
		asstRec("b", "a", "2026-01-01T00:00:01Z", "noted"),
	})

	cfg, _, rep, err := Import(src, OpenClaw, config.Default())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(cfg.Agent.SystemPrompt, token) {
		t.Error("a credential in SOUL.md reached the system prompt")
	}
	if !hasSubstr(rep.Secrets, "REDACTED") {
		t.Errorf("the report must say a credential was redacted: %v", rep.Secrets)
	}

	hrep, err := ImportHistory(src, data, HistoryOptions{})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(data, "sessions", "s1.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), token) {
		t.Error("a credential in chat history was written to the event log")
	}
	if hrep.Redactions["telegram bot token"] != 1 {
		t.Errorf("history redactions = %v, want one telegram bot token", hrep.Redactions)
	}

	// A persona given as a config key gets the same pass.
	src2 := t.TempDir()
	write(t, filepath.Join(src2, "config.json"), `{"system_prompt":"token `+token+` here"}`)
	cfg2, _, _, err := Import(src2, OpenClaw, config.Default())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(cfg2.Agent.SystemPrompt, token) {
		t.Error("a credential in a config-key persona reached the system prompt")
	}
}

// A file over the read cap was cut with nothing said.
func TestAuditOversizeFilesAreReportedNotSilentlyCut(t *testing.T) {
	src := t.TempDir()
	write(t, filepath.Join(src, "memory", "big.md"), strings.Repeat("x", maxBytes)+"THE-TAIL")
	write(t, filepath.Join(src, "memory", "small.md"), "small")

	_, mem, rep, err := Import(src, OpenClaw, config.Default())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(mem, "THE-TAIL") {
		t.Fatal("test is wrong: the cap did not apply")
	}
	if !hasSubstr(rep.Skipped, "memory/big.md") {
		t.Errorf("the report must name the file that was cut: %v", rep.Skipped)
	}
	if hasSubstr(rep.Skipped, "small.md") {
		t.Errorf("a file under the cap was reported as cut: %v", rep.Skipped)
	}

	// The whole of a file exactly at the cap is read, and not reported.
	if b, truncated, err := readCapped(filepath.Join(src, "memory", "small.md"), 5); err != nil || truncated || string(b) != "small" {
		t.Errorf("readCapped at the cap: %q, truncated=%v, err=%v", b, truncated, err)
	}
}

// Memory was seeded into "default", which no chat reads while
// agent.memory_namespace is empty: the import succeeded and changed nothing.
func TestAuditImportedMemoryIsInANamespaceChatsRead(t *testing.T) {
	src := t.TempDir()
	write(t, filepath.Join(src, "MEMORY.md"), "likes owls")

	cfg, mem, rep, err := Import(src, OpenClaw, config.Default())
	if err != nil {
		t.Fatal(err)
	}
	if mem == "" {
		t.Fatal("no memory imported")
	}
	if cfg.Agent.MemoryNamespace != MemoryNamespace {
		t.Errorf("memory_namespace = %q, want %q so chats read the imported memory", cfg.Agent.MemoryNamespace, MemoryNamespace)
	}
	if !hasSubstr(rep.Mapped, "agent.memory_namespace") {
		t.Errorf("the report must say the namespace was set: %v", rep.Mapped)
	}

	// A namespace the operator already chose is kept.
	base := config.Default()
	base.Agent.MemoryNamespace = "mine"
	cfg, _, _, _ = Import(src, OpenClaw, base)
	if cfg.Agent.MemoryNamespace != "mine" {
		t.Errorf("an existing memory_namespace was replaced with %q", cfg.Agent.MemoryNamespace)
	}

	// With no memory to import, nothing is shared.
	cfg, _, _, _ = Import(t.TempDir(), OpenClaw, config.Default())
	if cfg.Agent.MemoryNamespace != "" {
		t.Errorf("memory_namespace was set to %q with no memory imported", cfg.Agent.MemoryNamespace)
	}
}

// One MEMORY.md per agent all read "imported from MEMORY.md".
func TestAuditMemoryBlocksNameTheirSourcePath(t *testing.T) {
	src := t.TempDir()
	write(t, filepath.Join(src, "agents", "main", "MEMORY.md"), "main note")
	write(t, filepath.Join(src, "agents", "scout", "MEMORY.md"), "scout note")
	_, mem, _, err := Import(src, OpenClaw, config.Default())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"imported from agents/main/MEMORY.md", "imported from agents/scout/MEMORY.md"} {
		if !strings.Contains(mem, want) {
			t.Errorf("memory is missing %q:\n%s", want, mem)
		}
	}
}

func TestAuditHistoryDryRunWritesNothing(t *testing.T) {
	src, data := t.TempDir(), t.TempDir()
	twoTurnSession(t, src, "s1")
	rep, err := ImportHistory(src, data, HistoryOptions{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Sessions != 1 || rep.Imported != 2 {
		t.Errorf("preview: sessions=%d imported=%d, want 1 and 2", rep.Sessions, rep.Imported)
	}
	if entries, _ := os.ReadDir(data); len(entries) != 0 {
		t.Errorf("a dry run wrote %d entries into the data directory", len(entries))
	}
}
