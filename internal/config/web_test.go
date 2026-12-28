package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The web tools ship off. A default config, and a config written before the
// setting existed, must both leave the agent off the network.
func TestWebDefaultsAreOff(t *testing.T) {
	d := Default()
	if d.Policy.WebMode != "deny" {
		t.Errorf("default web_mode = %q, want deny", d.Policy.WebMode)
	}
	if d.Web.Search.Provider != "" || d.Web.Search.APIKey != "" {
		t.Errorf("default search config should be empty: %+v", d.Web.Search)
	}
	if d.Web.Search.DailySearches != 30 {
		t.Errorf("default daily search cap = %d, want 30 (a brake that is on by default)", d.Web.Search.DailySearches)
	}
	if err := d.Validate(); err != nil {
		t.Errorf("defaults must validate: %v", err)
	}
}

func TestLegacyConfigWithoutWebLoadsWithWebOff(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "config.json")
	// A config from before web_mode and the web block existed.
	legacy := map[string]any{
		"provider": "anthropic",
		"policy":   map[string]any{"exec_mode": "allow", "memory_mode": "allow"},
		"agent":    map[string]any{"workspace_dir": filepath.Join(dir, "ws")},
		"data_dir": filepath.Join(dir, "data"),
	}
	b, _ := json.Marshal(legacy)
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GCRAB_CONFIG", p)
	t.Setenv("GCRAB_BRAVE_API_KEY", "")
	t.Setenv("BRAVE_API_KEY", "")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Policy.WebMode != "deny" {
		t.Errorf("legacy config loaded with web_mode=%q, want deny", cfg.Policy.WebMode)
	}
	if cfg.Web.Search.DailySearches != 30 {
		t.Errorf("legacy config should inherit the default search cap, got %d", cfg.Web.Search.DailySearches)
	}
}

func TestWebValidation(t *testing.T) {
	base := func() Config {
		c := Default()
		c.Agent.WorkspaceDir = "/tmp/gcrab-ws-test"
		c.DataDir = "/tmp/gcrab-data-test"
		return c
	}
	bad := map[string]func(*Config){
		"unknown web_mode":         func(c *Config) { c.Policy.WebMode = "yes" },
		"unknown provider":         func(c *Config) { c.Web.Search.Provider = "google" },
		"searxng without base_url": func(c *Config) { c.Web.Search.Provider = "searxng" },
		"base_url not http":        func(c *Config) { c.Web.Search.Provider = "searxng"; c.Web.Search.BaseURL = "ftp://x.test" },
		"negative search cap":      func(c *Config) { c.Web.Search.DailySearches = -1 },
		"negative price":           func(c *Config) { c.Web.Search.USDPer1K = -5 },
		"negative timeout":         func(c *Config) { c.Web.TimeoutSeconds = -1 },
		// A rule that names no host must fail loudly: dropped silently, a
		// broken allowlist would become "any host".
		"allow_hosts wildcard only": func(c *Config) { c.Web.AllowHosts = []string{"*."} },
		"allow_hosts scheme only":   func(c *Config) { c.Web.AllowHosts = []string{"docs.example.com", "https://"} },
		"allow_hosts blank":         func(c *Config) { c.Web.AllowHosts = []string{" "} },
		"deny_hosts with a space":   func(c *Config) { c.Web.DenyHosts = []string{"evil example.com"} },
	}
	for name, mutate := range bad {
		c := base()
		mutate(&c)
		if err := c.Validate(); err == nil {
			t.Errorf("%s: want a validation error", name)
		}
	}
	good := map[string]func(*Config){
		"empty web_mode (pre-existing config)": func(c *Config) { c.Policy.WebMode = "" },
		"ask":                                  func(c *Config) { c.Policy.WebMode = "ask" },
		"allow with brave":                     func(c *Config) { c.Policy.WebMode = "allow"; c.Web.Search.Provider = "brave" },
		"searxng on loopback":                  func(c *Config) { c.Web.Search.Provider = "searxng"; c.Web.Search.BaseURL = "http://127.0.0.1:8888" },
		"no search cap":                        func(c *Config) { c.Web.Search.DailySearches = 0 },
		"host rules in the forms people write": func(c *Config) {
			c.Web.AllowHosts = []string{"Example.com", "*.docs.example.org", "https://x.test/path", "[2606:4700:4700::1111]"}
			c.Web.DenyHosts = []string{"ads.example.com."}
		},
	}
	for name, mutate := range good {
		c := base()
		mutate(&c)
		if err := c.Validate(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestSearchUSD(t *testing.T) {
	cases := []struct {
		cfg  WebSearchConfig
		want float64
	}{
		{WebSearchConfig{Provider: "brave"}, 0.005},
		{WebSearchConfig{Provider: " Brave "}, 0.005},
		{WebSearchConfig{Provider: "brave", USDPer1K: 3}, 0.003},
		{WebSearchConfig{Provider: "searxng"}, 0},
		{WebSearchConfig{Provider: "searxng", USDPer1K: 1}, 0.001},
		{WebSearchConfig{}, 0},
	}
	for _, c := range cases {
		if got := c.cfg.SearchUSD(); got < c.want-1e-12 || got > c.want+1e-12 {
			t.Errorf("%+v: SearchUSD = %v, want %v", c.cfg, got, c.want)
		}
	}
}

// The generic BRAVE_API_KEY is only picked up when brave is the configured
// provider, so a key in the environment for some other program does not end
// up in gcrab's config by accident.
func TestBraveKeyEnv(t *testing.T) {
	t.Setenv("GCRAB_BRAVE_API_KEY", "")
	t.Setenv("BRAVE_API_KEY", "generic-key")
	c := Default()
	applyEnv(&c)
	if c.Web.Search.APIKey != "" {
		t.Error("BRAVE_API_KEY was adopted with no provider configured")
	}
	c.Web.Search.Provider = "brave"
	applyEnv(&c)
	if c.Web.Search.APIKey != "generic-key" {
		t.Errorf("BRAVE_API_KEY not adopted for provider=brave: %q", c.Web.Search.APIKey)
	}
	t.Setenv("GCRAB_BRAVE_API_KEY", "specific-key")
	applyEnv(&c)
	if c.Web.Search.APIKey != "specific-key" {
		t.Errorf("GCRAB_BRAVE_API_KEY should win: %q", c.Web.Search.APIKey)
	}
}

// The key lives in config.json like the other credentials, and Save writes
// that file 0600. This pins the JSON shape the docs describe.
func TestWebConfigJSONShape(t *testing.T) {
	c := Default()
	c.Policy.WebMode = "ask"
	c.Web.Search.Provider = "brave"
	c.Web.AllowHosts = []string{"docs.example.com"}
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"web_mode":"ask"`, `"web":{"search":{"provider":"brave"`, `"daily_searches":30`, `"allow_hosts":["docs.example.com"]`, `"deny_hosts":null`, `"timeout_seconds":20`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("config JSON lacks %s:\n%s", want, b)
		}
	}
}
