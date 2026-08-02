// Package config loads and validates gcrab configuration.
//
// Design rules (see docs/DESIGN.md):
//   - One config file, chmod 600, no secrets in argv or query strings.
//   - Environment variables override file values (GCRAB_*).
//   - Defaults are safe and small-VPS friendly.
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Config is the root configuration for a gcrab instance.
type Config struct {
	// Provider selects the LLM backend: "anthropic" or "openai-compat" (Ollama, llama.cpp, vLLM...).
	Provider string `json:"provider"`

	Anthropic AnthropicConfig `json:"anthropic"`
	OpenAI    OpenAIConfig    `json:"openai_compat"`

	// Agent behavior
	Agent AgentConfig `json:"agent"`

	// Channels
	Telegram TelegramConfig `json:"telegram"`

	// Policy governs tool execution safety.
	Policy PolicyConfig `json:"policy"`

	// DataDir holds sessions, event logs, and memory. Default: ~/.gcrab
	DataDir string `json:"data_dir"`
}

type AnthropicConfig struct {
	APIKey  string `json:"api_key"`
	Model   string `json:"model"`
	BaseURL string `json:"base_url"`
}

type OpenAIConfig struct {
	// BaseURL e.g. http://127.0.0.1:11434/v1 for Ollama.
	BaseURL string `json:"base_url"`
	APIKey  string `json:"api_key"`
	Model   string `json:"model"`
}

type AgentConfig struct {
	// SystemPrompt is the base instruction. Kept deliberately short; gcrab does
	// not inject workspace dumps into every request.
	SystemPrompt string `json:"system_prompt"`
	// ContextBudgetTokens caps the assembled prompt (system + memory + history).
	// Local-model-safe default. This is a HARD budget: the context compiler
	// trims history before ever exceeding it.
	ContextBudgetTokens int `json:"context_budget_tokens"`
	// MaxOutputTokens caps model output per turn.
	MaxOutputTokens int `json:"max_output_tokens"`
	// MaxToolTurns caps tool-use iterations per user message (runaway guard).
	MaxToolTurns int `json:"max_tool_turns"`
	// MemoryMaxBytes bounds MEMORY.md; the agent is told the limit.
	MemoryMaxBytes int `json:"memory_max_bytes"`
	// WorkspaceDir is the only directory file tools may touch.
	WorkspaceDir string `json:"workspace_dir"`
}

type TelegramConfig struct {
	Enabled  bool   `json:"enabled"`
	BotToken string `json:"bot_token"`
	// AllowedChatIDs is an allowlist. Empty list = deny everyone (safe default),
	// not allow everyone.
	AllowedChatIDs []int64 `json:"allowed_chat_ids"`
}

type PolicyConfig struct {
	// ExecMode: "deny" | "ask" | "allow". Default "ask".
	ExecMode string `json:"exec_mode"`
	// ExecTimeoutSeconds kills runaway commands.
	ExecTimeoutSeconds int `json:"exec_timeout_seconds"`
	// DenySubstrings always block, in every backend, regardless of mode.
	// (Hermes skips dangerous-command checks inside containers; gcrab never skips.)
	DenySubstrings []string `json:"deny_substrings"`
}

// DefaultDenySubstrings block obviously destructive or exfiltration-prone commands.
// This is a backstop, not a security boundary; the security boundary is ExecMode + sandbox.
var DefaultDenySubstrings = []string{
	"rm -rf /", "mkfs", ":(){", "dd if=/dev/zero", "> /dev/sda",
	"chmod -R 777 /", "shutdown", "reboot",
}

// Default returns a safe, small-footprint configuration.
func Default() Config {
	home, _ := os.UserHomeDir()
	return Config{
		Provider: "anthropic",
		Anthropic: AnthropicConfig{
			Model:   "claude-sonnet-4-6",
			BaseURL: "https://api.anthropic.com",
		},
		OpenAI: OpenAIConfig{
			BaseURL: "http://127.0.0.1:11434/v1",
			Model:   "qwen3:8b",
		},
		Agent: AgentConfig{
			SystemPrompt:        "You are gcrab, a concise personal agent. Prefer short answers. Use tools only when needed.",
			ContextBudgetTokens: 8000,
			MaxOutputTokens:     1024,
			MaxToolTurns:        8,
			MemoryMaxBytes:      16 * 1024,
			WorkspaceDir:        filepath.Join(home, ".gcrab", "workspace"),
		},
		Telegram: TelegramConfig{Enabled: false},
		Policy: PolicyConfig{
			ExecMode:           "ask",
			ExecTimeoutSeconds: 60,
			DenySubstrings:     DefaultDenySubstrings,
		},
		DataDir: filepath.Join(home, ".gcrab"),
	}
}

// Path returns the config file path (~/.gcrab/config.json unless GCRAB_CONFIG set).
func Path() string {
	if p := os.Getenv("GCRAB_CONFIG"); p != "" {
		return p
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".gcrab", "config.json")
}

// Load reads config from disk, applies env overrides, and validates.
func Load() (Config, error) {
	cfg := Default()
	p := Path()
	b, err := os.ReadFile(p)
	if err == nil {
		if err := json.Unmarshal(b, &cfg); err != nil {
			return cfg, fmt.Errorf("parse %s: %w", p, err)
		}
	} else if !os.IsNotExist(err) {
		return cfg, err
	}
	applyEnv(&cfg)
	if err := cfg.Validate(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

func applyEnv(c *Config) {
	if v := os.Getenv("GCRAB_ANTHROPIC_API_KEY"); v != "" {
		c.Anthropic.APIKey = v
	}
	if v := os.Getenv("ANTHROPIC_API_KEY"); v != "" && c.Anthropic.APIKey == "" {
		c.Anthropic.APIKey = v
	}
	if v := os.Getenv("GCRAB_OPENAI_COMPAT_API_KEY"); v != "" {
		c.OpenAI.APIKey = v
	}
	if v := os.Getenv("OPENROUTER_API_KEY"); v != "" && c.OpenAI.APIKey == "" &&
		strings.Contains(c.OpenAI.BaseURL, "openrouter.ai") {
		c.OpenAI.APIKey = v
	}
	if v := os.Getenv("GCRAB_TELEGRAM_BOT_TOKEN"); v != "" {
		c.Telegram.BotToken = v
	}
	if v := os.Getenv("GCRAB_PROVIDER"); v != "" {
		c.Provider = v
	}
}

// Validate enforces invariants.
func (c *Config) Validate() error {
	switch c.Provider {
	case "anthropic", "openai-compat":
	default:
		return fmt.Errorf("provider must be anthropic or openai-compat, got %q", c.Provider)
	}
	switch c.Policy.ExecMode {
	case "deny", "ask", "allow":
	default:
		return fmt.Errorf("policy.exec_mode must be deny|ask|allow, got %q", c.Policy.ExecMode)
	}
	if c.Agent.ContextBudgetTokens < 1000 {
		return fmt.Errorf("agent.context_budget_tokens too small (min 1000)")
	}
	if c.Agent.MaxToolTurns < 1 || c.Agent.MaxToolTurns > 50 {
		return fmt.Errorf("agent.max_tool_turns must be 1..50")
	}
	return nil
}

// Save writes config with 0600 permissions (secrets live here).
func (c *Config) Save() error {
	p := Path()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(p, b, 0o600)
}
