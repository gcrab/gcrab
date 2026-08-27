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

	// openai-compat + local endpoint + no key -> silent (Ollama needs no key)
	c = base()
	c.Provider = "openai-compat"
	c.OpenAI.APIKey = ""
	c.OpenAI.BaseURL = "http://127.0.0.1:11434/v1"
	if h := credHint(c); h != "" {
		t.Fatalf("local openai-compat w/o key should be silent, got %q", h)
	}

	// openai-compat + remote endpoint + no key -> hint
	c = base()
	c.Provider = "openai-compat"
	c.OpenAI.APIKey = ""
	c.OpenAI.BaseURL = "https://openrouter.ai/api/v1"
	if h := credHint(c); h == "" || !strings.Contains(h, "GCRAB_OPENAI_COMPAT_API_KEY") {
		t.Fatalf("remote openai-compat w/o key should hint, got %q", h)
	}

	// openai-compat + remote endpoint + key -> silent
	c = base()
	c.Provider = "openai-compat"
	c.OpenAI.APIKey = "sk-or-xxx"
	c.OpenAI.BaseURL = "https://openrouter.ai/api/v1"
	if h := credHint(c); h != "" {
		t.Fatalf("remote openai-compat with key should be silent, got %q", h)
	}
}

func TestIsLocalEndpoint(t *testing.T) {
	local := []string{
		"http://127.0.0.1:11434/v1", "http://localhost:8080", "http://0.0.0.0:1234",
		"http://[::1]:11434/v1", "http://ollama.local/v1",
	}
	remote := []string{
		"https://openrouter.ai/api/v1", "https://api.openai.com/v1", "https://example.com",
	}
	for _, u := range local {
		if !isLocalEndpoint(u) {
			t.Errorf("%q should be local", u)
		}
	}
	for _, u := range remote {
		if isLocalEndpoint(u) {
			t.Errorf("%q should be remote", u)
		}
	}
}
