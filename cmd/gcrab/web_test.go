package main

import (
	"path/filepath"
	"testing"

	"github.com/gcrab/gcrab/internal/budget"
	"github.com/gcrab/gcrab/internal/config"
	"github.com/gcrab/gcrab/internal/memory"
	"github.com/gcrab/gcrab/internal/policy"
	"github.com/gcrab/gcrab/internal/tools"
)

func offered(reg *tools.Registry) map[string]bool {
	out := map[string]bool{}
	for _, d := range reg.Defs() {
		out[d.Name] = true
	}
	return out
}

// The wiring from config to tool list, which is where "off by default" either
// holds or does not.
func TestEnableWebFollowsConfig(t *testing.T) {
	build := func(mutate func(*config.Config)) map[string]bool {
		dir := t.TempDir()
		cfg := config.Default()
		cfg.DataDir = filepath.Join(dir, "data")
		cfg.Agent.WorkspaceDir = filepath.Join(dir, "ws")
		mutate(&cfg)
		pol := policy.New(cfg.Policy, cfg.DataDir)
		reg := tools.NewRegistry(cfg.Agent, pol, nil, memory.New(cfg.DataDir, 1024))
		enableWeb(cfg, pol, reg, budget.New(cfg.DataDir, "m", budget.Limits{}))
		return offered(reg)
	}

	got := build(func(*config.Config) {})
	if got["web_fetch"] || got["web_search"] {
		t.Errorf("default config offers web tools: %v", got)
	}

	got = build(func(c *config.Config) { c.Policy.WebMode = "ask" })
	if !got["web_fetch"] || got["web_search"] {
		t.Errorf("web_mode=ask with no search provider: want web_fetch only, got %v", got)
	}

	got = build(func(c *config.Config) {
		c.Policy.WebMode = "allow"
		c.Web.Search.Provider = "brave"
		c.Web.Search.APIKey = "k"
	})
	if !got["web_fetch"] || !got["web_search"] {
		t.Errorf("web_mode=allow with brave: want both, got %v", got)
	}

	// A provider that cannot be built (brave, no key) costs web_search only.
	got = build(func(c *config.Config) {
		c.Policy.WebMode = "allow"
		c.Web.Search.Provider = "brave"
	})
	if !got["web_fetch"] || got["web_search"] {
		t.Errorf("brave without a key: want web_fetch only, got %v", got)
	}

	// A provider configured while web_mode is deny changes nothing.
	got = build(func(c *config.Config) {
		c.Web.Search.Provider = "brave"
		c.Web.Search.APIKey = "k"
	})
	if got["web_fetch"] || got["web_search"] {
		t.Errorf("web_mode=deny must win over a configured provider: %v", got)
	}
}

func TestSearchMeterUsesConfiguredPriceAndCap(t *testing.T) {
	led := budget.New(t.TempDir(), "m", budget.Limits{})
	m := searchMeter{led: led, usd: 0.005, dailyCap: 2}
	for i := 0; i < 2; i++ {
		if ok, why := m.ReserveSearch(); !ok {
			t.Fatalf("search %d refused: %s", i+1, why)
		}
	}
	if ok, _ := m.ReserveSearch(); ok {
		t.Error("the cap of 2 did not halt the third search")
	}
	if _, usd, _, _ := led.Status(); usd < 0.0099 || usd > 0.0101 {
		t.Errorf("ledger USD = %v, want 0.01", usd)
	}
}
