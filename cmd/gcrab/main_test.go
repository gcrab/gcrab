package main

import (
	"strings"
	"testing"

	"github.com/gcrab/gcrab/internal/config"
)

// credHint must produce a clear, actionable message exactly when the selected
// provider needs a key that isn't set — and stay silent when credentials are
// usable, including keyless local models.
func TestCredHint(t *testing.T) {
	base := func() config.Config { return config.Default() }

	// anthropic + no key -> hint
	c := base()
	c.Provider = "anthropic"
	c.Anthropic.APIKey = ""
	if h := credHint(c); h == "" || !strings.Contains(h, "GCRAB_ANTHROPIC_API_KEY") {
		t.Fatalf("anthropic w/o key should hint about the env var, got %q", h)
	}

	// anthropic + key -> silent
	c = base()
	c.Provider = "anthropic"
	c.Anthropic.APIKey = "sk-ant-xxx"
	if h := credHint(c); h != "" {
		t.Fatalf("anthropic with key should be silent, got %q", h)
	}

	// openai-compat + keyless self-hosted endpoints MUST stay silent. These are
	// the exact cases an earlier loopback-only heuristic wrongly blocked
	// (regression guard): loopback, LAN IP, docker service name, tailscale,
	// uppercase host, trailing dot.
	for _, base := range []string{
		"http://127.0.0.1:11434/v1",
		"http://localhost:8080/v1",
		"http://192.168.1.50:11434/v1", // LAN box
		"http://10.0.0.5:11434/v1",     // LAN box
		"http://ollama:11434/v1",       // docker-compose service name
		"http://host.docker.internal:11434/v1",
		"http://100.100.1.1:11434/v1", // tailscale CGNAT
		"http://LOCALHOST:11434/v1",   // uppercase
		"http://my-gpu-rig.lan/v1",
	} {
		c = config.Default()
		c.Provider = "openai-compat"
		c.OpenAI.APIKey = ""
		c.OpenAI.BaseURL = base
		if h := credHint(c); h != "" {
			t.Fatalf("keyless self-hosted %q must NOT be flagged, got %q", base, h)
		}
	}

	// openai-compat + KNOWN paid remote + no key -> hint
	for _, base := range []string{
		"https://openrouter.ai/api/v1",
		"https://api.openai.com/v1",
		"https://api.groq.com/openai/v1",
	} {
		c = config.Default()
		c.Provider = "openai-compat"
		c.OpenAI.APIKey = ""
		c.OpenAI.BaseURL = base
		if h := credHint(c); h == "" || !strings.Contains(h, "GCRAB_OPENAI_COMPAT_API_KEY") {
			t.Fatalf("known remote %q w/o key should hint, got %q", base, h)
		}
	}

	// known remote + key -> silent
	c = config.Default()
	c.Provider = "openai-compat"
	c.OpenAI.APIKey = "sk-or-xxx"
	c.OpenAI.BaseURL = "https://openrouter.ai/api/v1"
	if h := credHint(c); h != "" {
		t.Fatalf("known remote with key should be silent, got %q", h)
	}
}
