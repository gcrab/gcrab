package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func baseValid(t *testing.T) Config {
	t.Helper()
	c := Default()
	dir := t.TempDir()
	c.DataDir = filepath.Join(dir, "data")
	c.Agent.WorkspaceDir = filepath.Join(dir, "ws")
	return c
}

// The workspace is model-writable; the data dir holds credentials and the
// audit log. Overlap in either direction is a config-level compromise.
func TestWorkspaceAndDataDirMustBeDisjoint(t *testing.T) {
	dir := t.TempDir()
	cases := map[string][2]string{
		"workspace inside data": {filepath.Join(dir, "d"), filepath.Join(dir, "d", "ws")},
		"data inside workspace": {filepath.Join(dir, "w", "data"), filepath.Join(dir, "w")},
		"identical":             {filepath.Join(dir, "same"), filepath.Join(dir, "same")},
	}
	for name, pair := range cases {
		c := Default()
		c.DataDir, c.Agent.WorkspaceDir = pair[0], pair[1]
		if err := c.Validate(); err == nil {
			t.Errorf("%s: expected validation failure", name)
		}
	}

	// Sibling directories sharing a prefix must be ACCEPTED (no false positive).
	c := Default()
	c.DataDir = filepath.Join(dir, "gcrab")
	c.Agent.WorkspaceDir = filepath.Join(dir, "gcrab-workspace")
	if err := c.Validate(); err != nil {
		t.Errorf("sibling dirs sharing a prefix must be allowed: %v", err)
	}
}

// The shipped defaults must not be self-exposing.
func TestDefaultLayoutIsSafe(t *testing.T) {
	c := Default()
	if err := c.Validate(); err != nil {
		t.Fatalf("shipped defaults must validate: %v", err)
	}
	if strings.HasPrefix(c.Agent.WorkspaceDir, c.DataDir+string(filepath.Separator)) {
		t.Errorf("default workspace %q must not live inside data dir %q", c.Agent.WorkspaceDir, c.DataDir)
	}
}

// Memory larger than its share of the budget could never be injected, so the
// feature would fail silently.
func TestMemoryCapMustFitBudget(t *testing.T) {
	c := baseValid(t)
	c.Agent.ContextBudgetTokens = 8000
	c.Agent.MemoryMaxBytes = 16 * 1024
	if err := c.Validate(); err == nil {
		t.Error("a memory cap that can never fit the budget must be rejected")
	}
	c.Agent.MemoryMaxBytes = 4 * 1024
	if err := c.Validate(); err != nil {
		t.Errorf("4KB memory in an 8K budget should be fine: %v", err)
	}
}

// A credential file readable by others must not load.
func TestLoadRefusesLooseConfigPermissions(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "config.json")
	if err := os.WriteFile(p, []byte(`{"provider":"anthropic"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GCRAB_CONFIG", p)
	if _, err := Load(); err == nil {
		t.Error("a world-readable config holding credentials must be refused")
	} else if !strings.Contains(err.Error(), "chmod") {
		t.Errorf("error should tell the operator how to fix it, got %v", err)
	}

	if err := os.Chmod(p, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(); err != nil {
		t.Errorf("0600 config should load: %v", err)
	}
}

// The OpenRouter key must reach OpenRouter and nowhere else. A substring test
// would hand it to https://evil.example.com/openrouter.ai.
func TestOpenRouterKeyOnlyGoesToOpenRouter(t *testing.T) {
	cases := map[string]bool{
		"https://openrouter.ai/api/v1":           true,
		"https://api.openrouter.ai/v1":           true,
		"https://evil.example.com/openrouter.ai": false,
		"https://openrouter.ai.evil.com/v1":      false,
		"http://127.0.0.1:11434/v1":              false,
		"https://notopenrouter.ai/v1":            false,
	}
	for base, want := range cases {
		if got := hostIs(base, "openrouter.ai"); got != want {
			t.Errorf("hostIs(%q) = %v, want %v", base, got, want)
		}
	}
}

func TestValidateRejectsBadModes(t *testing.T) {
	c := baseValid(t)
	c.Policy.ExecMode = "yolo"
	if err := c.Validate(); err == nil {
		t.Error("unknown exec_mode must be rejected")
	}
	c = baseValid(t)
	c.Provider = "nonsense"
	if err := c.Validate(); err == nil {
		t.Error("unknown provider must be rejected")
	}
}

func TestRemoteEndpointNeedsKey(t *testing.T) {
	// Known paid remotes (and their subdomains) require a key.
	for _, u := range []string{
		"https://openrouter.ai/api/v1", "https://api.openai.com/v1",
		"https://api.groq.com/openai/v1", "https://generativelanguage.googleapis.com/v1beta",
	} {
		if !RemoteEndpointNeedsKey(u) {
			t.Errorf("%q should require a key", u)
		}
	}
	// Self-hosted / local / unknown endpoints must NOT be flagged.
	for _, u := range []string{
		"http://127.0.0.1:11434/v1", "http://192.168.1.50:11434/v1",
		"http://ollama:11434/v1", "http://host.docker.internal:11434/v1",
		"http://my-rig.lan/v1", "",
	} {
		if RemoteEndpointNeedsKey(u) {
			t.Errorf("%q should NOT be flagged", u)
		}
	}
	// Subdomain-spoof safety: a path/host that merely CONTAINS a provider name
	// must not match (the reason hostIs parses the host).
	for _, u := range []string{
		"https://evil.example.com/openrouter.ai",
		"https://openrouter.ai.evil.com/v1",
		"http://not-openai.com/v1",
	} {
		if RemoteEndpointNeedsKey(u) {
			t.Errorf("spoof %q must NOT match a known provider", u)
		}
	}
}
