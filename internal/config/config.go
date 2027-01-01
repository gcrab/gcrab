// Package config loads and validates gcrab configuration.
//
// Design rules (see docs/DESIGN.md):
//   - One config file, chmod 600, no secrets in argv or query strings.
//   - Environment variables override file values (GCRAB_*).
//   - Defaults are safe and small-VPS friendly.
package config

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/gcrab/gcrab/internal/mcp"
	"github.com/gcrab/gcrab/internal/web"
)

// Config is the root configuration for a gcrab instance.
type Config struct {
	// SchemaVersion is the config-format version (see CurrentSchemaVersion and
	// docs/CONFIG-SCHEMA.md). Absent/0 in a pre-versioning file is adopted as
	// the v1 baseline on load. Written by Save so the version is explicit.
	SchemaVersion int `json:"schema_version"`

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

	// Limits is the fail-closed spend cap (halts before exceeding a ceiling).
	Limits LimitsConfig `json:"limits"`

	// Web configures the web tools (web_search, web_fetch). They are offered
	// to the model only when policy.web_mode is "ask" or "allow".
	Web WebConfig `json:"web"`

	// MCP configures Model Context Protocol servers: other programs whose
	// tools the agent may call. They are started, and their tools offered,
	// only when policy.mcp_mode is "ask" or "allow".
	MCP MCPConfig `json:"mcp"`

	// Service configures `gcrab serve`, the local service mode another
	// program (written in any language) calls over a Unix socket or loopback.
	Service ServiceConfig `json:"service"`

	// DataDir holds sessions, event logs, and memory. Default: ~/.gcrab
	DataDir string `json:"data_dir"`

	// Deprecations holds notices produced by schema migration on load (e.g. a
	// field that was renamed, or a config newer than this binary). It is never
	// serialized; callers print it so the operator sees what changed.
	Deprecations []string `json:"-"`
}

// LimitsConfig caps spend. A field of 0 means "no cap on that axis". The caps
// are enforced BEFORE each provider call: a call that would cross a ceiling is
// refused, so the agent stops instead of overshooting.
type LimitsConfig struct {
	DailyUSD      float64 `json:"daily_usd"`      // hard $/day ceiling (0 = off)
	DailyTokens   int     `json:"daily_tokens"`   // hard tokens/day ceiling (0 = off)
	SessionUSD    float64 `json:"session_usd"`    // per-conversation $ ceiling (0 = off)
	SessionTokens int     `json:"session_tokens"` // per-conversation token ceiling (0 = off)
	ShowMeter     bool    `json:"show_meter"`     // show a token/$ meter on each reply
	// Model prices in USD per MILLION tokens. 0 = use gcrab's built-in estimate
	// for known models. Required to enforce a *dollar* cap on an unknown model.
	InputUSDPerMTok  float64 `json:"input_usd_per_mtok"`
	OutputUSDPerMTok float64 `json:"output_usd_per_mtok"`
}

// ServiceConfig configures `gcrab serve`. Nothing here is used by `gcrab run`
// or `gcrab chat`.
type ServiceConfig struct {
	// Listen is "unix:/path/to.sock" (the default, recommended) or a
	// loopback TCP address such as "127.0.0.1:8787". Anything but loopback
	// is refused.
	Listen string `json:"listen"`
	// SocketMode is the Unix socket's permission bits (default 0660), so a
	// caller in the socket's group can connect.
	SocketMode uint32 `json:"socket_mode"`
	// TokenFile holds a bearer token every request must carry. Required for
	// TCP (any local process can reach a loopback port); optional on a socket.
	TokenFile string `json:"token_file"`
	// Routes name model settings a caller picks per request.
	Routes map[string]RouteConfig `json:"routes"`
	// DefaultRoute is used when a request names neither a route, a
	// difficulty nor a model.
	DefaultRoute string `json:"default_route"`
	// ValueRouting picks a model from a request's "difficulty" label: the
	// cheapest candidate scoring at least the label's share of the best,
	// stepping up to higher-scoring models when a call fails or is refused.
	ValueRouting *ValueRoutingConfig `json:"value_routing,omitempty"`
	// AllowModels are the models a request may name directly. Route models
	// are always allowed. Empty: only routes and the configured model.
	AllowModels []string `json:"allow_models"`
	// ToolCallbacks is the complete list of addresses a request may ask
	// gcrab to send tool calls to: "unix:/path.sock" or an http URL on
	// 127.0.0.1 or [::1]. A request naming anything else is refused.
	ToolCallbacks []string `json:"tool_callbacks"`
	// ToolTimeoutSeconds bounds one tool callback (default 60).
	ToolTimeoutSeconds int `json:"tool_timeout_seconds"`
	// RetainHours deletes every session whose log was last written longer
	// ago, checked every 10 minutes (0 = keep until deleted).
	RetainHours int `json:"retain_hours"`
	// MaxConcurrent bounds requests handled at once (default 2).
	MaxConcurrent int `json:"max_concurrent"`
	// MaxRequestBytes bounds one request body (default 32 MiB, for pictures).
	MaxRequestBytes int64 `json:"max_request_bytes"`
}

// ValueRoutingConfig: see harness.ValueRouting.
type ValueRoutingConfig struct {
	Thresholds map[string]float64 `json:"thresholds"`
	Models     []ValueModelConfig `json:"models"`
	ScoresFile string             `json:"scores_file,omitempty"`
	MaxStepUps int                `json:"max_step_ups,omitempty"`
}

// ValueModelConfig is one candidate model and its quality score.
type ValueModelConfig struct {
	Model            string  `json:"model"`
	Score            float64 `json:"score"`
	Effort           string  `json:"effort,omitempty"`
	InputUSDPerMTok  float64 `json:"input_usd_per_mtok,omitempty"`
	OutputUSDPerMTok float64 `json:"output_usd_per_mtok,omitempty"`
}

// RouteConfig is one named set of model settings.
type RouteConfig struct {
	Model           string   `json:"model"`
	Effort          string   `json:"effort,omitempty"`
	Thinking        string   `json:"thinking,omitempty"`
	MaxOutputTokens int      `json:"max_output_tokens,omitempty"`
	Fallbacks       []string `json:"fallbacks,omitempty"`
}

// WebConfig configures web_search and web_fetch. Whether they run at all is
// policy.web_mode; this block says how.
type WebConfig struct {
	Search WebSearchConfig `json:"search"`
	// AllowHosts, when non-empty, is the COMPLETE list of hosts web_fetch may
	// read. An entry covers the host and its subdomains ("example.com" covers
	// "docs.example.com"). Empty means any public host.
	AllowHosts []string `json:"allow_hosts"`
	// DenyHosts are never fetched, in any mode. They win over AllowHosts.
	DenyHosts []string `json:"deny_hosts"`
	// TimeoutSeconds bounds one fetch or search, redirects included.
	TimeoutSeconds int `json:"timeout_seconds"`
}

// WebSearchConfig selects the search provider. An empty Provider means
// web_search is not offered (web_fetch can still be).
type WebSearchConfig struct {
	// Provider: "" (no search), "brave" (Brave Search API, needs a key) or
	// "searxng" (a SearXNG instance you run, needs base_url, no key).
	Provider string `json:"provider"`
	APIKey   string `json:"api_key"`
	// BaseURL overrides the provider endpoint. Required for searxng.
	BaseURL string `json:"base_url"`
	// DailySearches halts web_search before the search that would exceed it
	// (UTC day, persisted). 0 = no count cap; the dollar cap still applies.
	DailySearches int `json:"daily_searches"`
	// USDPer1K is what 1,000 searches cost, counted toward limits.daily_usd.
	// 0 = the built-in figure for the provider (brave: 5.00, searxng: 0).
	USDPer1K float64 `json:"usd_per_1k"`
}

// SearchUSD is the price of one search in dollars: the configured figure, or
// the provider's list price when none is set.
func (w WebSearchConfig) SearchUSD() float64 {
	if w.USDPer1K > 0 {
		return w.USDPer1K / 1000
	}
	if strings.EqualFold(strings.TrimSpace(w.Provider), "brave") {
		return 5.00 / 1000
	}
	return 0
}

// MCPConfig lists the MCP servers gcrab may start. Whether any of them runs
// is policy.mcp_mode; this block says which, and which of their tools.
type MCPConfig struct {
	// Servers is keyed by a short name (lowercase letters, digits, hyphens).
	// A server's tools are offered to the model as mcp__<name>__<tool>.
	Servers map[string]MCPServerConfig `json:"servers"`
}

// MCPServerConfig is one server: a program gcrab starts and talks to over
// its stdin and stdout.
type MCPServerConfig struct {
	// Command is the program to run: a name found on PATH or an absolute
	// path. It is run directly, not through a shell, with Args as its
	// arguments, in a directory of its own under the data directory (never
	// the agent workspace, which the model can write to).
	Command string   `json:"command"`
	Args    []string `json:"args"`
	// Env is added to a minimal environment (PATH, HOME, locale). gcrab's
	// own environment, API keys included, is never passed on.
	Env map[string]string `json:"env"`
	// Tools is the allowlist: the server's tools the agent may be offered,
	// by the server's own names. Empty means none. `gcrab mcp list` shows
	// what a server has.
	Tools []string `json:"tools"`
	// Pin, when set, is the fingerprint the allowlisted tools' definitions
	// must have (printed by `gcrab mcp list`). A server whose names,
	// descriptions or schemas no longer match is not offered at all.
	Pin string `json:"pin"`
	// AllowAfterUntrusted lets this server's tools keep running unasked, in
	// mcp_mode=allow, after third-party content has entered the turn. The
	// default (false) holds them to "ask" from that point, like exec. A
	// browser needs this to be usable in allow mode, since every page it
	// reads is third-party content; it also means a page can steer it.
	AllowAfterUntrusted bool `json:"allow_after_untrusted"`
	// TimeoutSeconds bounds one tool call (default 60). A server that does
	// not answer in time is stopped and started fresh on the next call.
	TimeoutSeconds int `json:"timeout_seconds"`
	// StartTimeoutSeconds bounds start-up: launch, handshake and reading
	// the tool list (default 30).
	StartTimeoutSeconds int `json:"start_timeout_seconds"`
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
	// MemoryMaxBytes bounds each memory namespace; the agent is told the limit.
	MemoryMaxBytes int `json:"memory_max_bytes"`
	// MemoryNamespace overrides per-session memory isolation. Empty (default):
	// each conversation gets its own memory. Set a value to SHARE one memory
	// across all sessions of this instance.
	MemoryNamespace string `json:"memory_namespace"`
	// WorkspaceDir is the only directory file tools may touch.
	WorkspaceDir string `json:"workspace_dir"`
}

type TelegramConfig struct {
	Enabled  bool   `json:"enabled"`
	BotToken string `json:"bot_token"`
	// AllowedChatIDs is an allowlist. Empty list = deny everyone (safe default),
	// not allow everyone.
	AllowedChatIDs []int64 `json:"allowed_chat_ids"`
	// AllowedUserIDs optionally restricts WHO may talk to the bot within an
	// allowed chat. A chat ID for a group authorises the whole group, so
	// without this every member of an allowlisted group is an operator — and
	// an approver. Empty = any sender in an allowed chat.
	AllowedUserIDs []int64 `json:"allowed_user_ids"`
}

type PolicyConfig struct {
	// ExecMode: "deny" | "ask" | "allow". Default "ask".
	ExecMode string `json:"exec_mode"`
	// MemoryMode governs the remember tool: "allow" | "ask" | "deny".
	// Default "allow", which is what gcrab did before the knob existed.
	//
	// Memory is the model's only durable write channel: a note persists into
	// the system prompt of every later turn in that namespace. An operator who
	// runs exec_mode=ask probably wants memory_mode=ask too, but the default
	// stays "allow" because flipping it would make every remember fail
	// whenever no operator is on the other end of the channel.
	MemoryMode string `json:"memory_mode"`
	// WebMode governs web_search and web_fetch: "deny" | "ask" | "allow".
	// Default "deny": the tools are not offered to the model at all, so an
	// agent reaches the network only when its operator has said it may.
	//
	// In "ask" the operator approves each search and each URL, shown in full.
	// In "allow" they run unasked; pair that with web.allow_hosts, because a
	// fetch is also a way to SEND (a URL can carry data in its query string).
	WebMode string `json:"web_mode"`
	// MCPMode governs tools from MCP servers: "deny" | "ask" | "allow".
	// Default "deny": no server is started and no tool of theirs is offered.
	//
	// In "ask" the operator approves each call, shown with its arguments in
	// full. In "allow" calls run unasked until third-party content enters
	// the turn; from then on they are held to "ask" unless the server is
	// marked allow_after_untrusted.
	MCPMode string `json:"mcp_mode"`
	// ExecTimeoutSeconds kills runaway commands.
	ExecTimeoutSeconds int `json:"exec_timeout_seconds"`
	// DenySubstrings always block, in every backend, regardless of mode.
	// (Hermes skips dangerous-command checks inside containers; gcrab never skips.)
	DenySubstrings []string `json:"deny_substrings"`
}

// DefaultDenySubstrings block obviously destructive or exfiltration-prone commands.
// This is a backstop, not a security boundary; the security boundary is ExecMode + sandbox.
//
// These are ALWAYS evaluated. User-supplied Policy.DenySubstrings are ADDITIVE to
// this list and cannot remove an entry — see policy.Engine.CheckExec.
var DefaultDenySubstrings = []string{
	// destructive filesystem
	"rm -rf /", "rm -fr /", "rm -r -f /", "rm -f -r /",
	"rm -rf ~", "rm -fr ~", "rm -rf $home", "rm -fr $home",
	"mkfs", "find / -delete", "shred /dev/",
	// raw device writes
	"dd if=/dev/zero", "dd if=/dev/urandom", "dd if=/dev/random",
	"of=/dev/sd", "of=/dev/nvme", "of=/dev/vd", "of=/dev/hd", "> /dev/sd",
	// fork bomb / permission nukes / host control. (Recursive chmod 777 on / is
	// catastrophic and specific; a bare recursive chown is common and legit, so
	// it is deliberately NOT blocked here — exec_mode governs it.)
	":(){", "chmod -r 777 /", "shutdown", "reboot", "init 0", "init 6",
	// credential theft targets
	"/.ssh/id_", "authorized_keys",
}

// Default returns a safe, small-footprint configuration.
func Default() Config {
	home, _ := os.UserHomeDir()
	return Config{
		SchemaVersion: CurrentSchemaVersion,
		Provider:      "anthropic",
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
			// 4KB, not 16KB: memory may occupy at most a quarter of the budget
			// (see ctxbudget.Compile). A 16KB file could never fit an 8K-token
			// budget, so memory would silently never be injected.
			MemoryMaxBytes: 4 * 1024,
			// Deliberately OUTSIDE DataDir. If the workspace lived inside it,
			// ".." from the workspace would be the directory holding config.json
			// (API keys) and the session logs — one symlink away from total
			// compromise. Validate() enforces that they stay disjoint.
			WorkspaceDir: filepath.Join(home, ".gcrab-workspace"),
		},
		Telegram: TelegramConfig{Enabled: false},
		Policy: PolicyConfig{
			ExecMode:           "ask",
			MemoryMode:         "allow",
			WebMode:            "deny",
			MCPMode:            "deny",
			ExecTimeoutSeconds: 60,
			DenySubstrings:     DefaultDenySubstrings,
		},
		// A DEFAULT BRAKE, not just a gauge. gcrab's whole cost claim is "you
		// cannot blow the budget"; shipping with every cap at 0 made that true
		// only for operators who went and set one, which is exactly the
		// criticism gcrab levels at the incumbents. $5/day is deliberately low
		// enough to stop a runaway overnight and high enough for real use;
		// raise it in config, and `gcrab doctor` always shows the active cap.
		Limits: LimitsConfig{ShowMeter: true, DailyUSD: 5.00},
		// Off until policy.web_mode says otherwise. The search cap is set
		// here, not left at 0, for the same reason the spend cap is: a brake
		// that only exists for operators who went and configured one is not
		// a default brake.
		//
		// 30 a day is about 900 a month, which sits inside the roughly 1,000
		// searches a month that Brave's standing $5 credit covers. The count
		// is per gcrab instance: several instances sharing one API key each
		// get their own 30, so divide the quota between them in config.
		Web: WebConfig{
			Search:         WebSearchConfig{DailySearches: 30},
			TimeoutSeconds: 20,
		},
		MCP:     MCPConfig{Servers: map[string]MCPServerConfig{}},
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
//
// The file holds API keys and a bot token, so its mode is enforced here — not
// merely reported by `gcrab doctor`. A group/world-readable config is refused.
func Load() (Config, error) {
	cfg := Default()
	p := Path()
	if fi, err := os.Stat(p); err == nil {
		if m := fi.Mode().Perm(); m&0o077 != 0 {
			return cfg, fmt.Errorf("config %s has mode %04o: it holds credentials and must not be group/world readable — run `chmod 600 %s`", p, m, p)
		}
	}
	// #nosec G304 -- path is the operator-owned config location (GCRAB_CONFIG or
	// ~/.gcrab/config.json); mode is verified above before reading.
	b, err := os.ReadFile(p)
	if err == nil {
		// Decode to a generic object first so the schema can be migrated forward
		// (field renames, version stamping) before it lands on the typed struct.
		// Migrated keys are then unmarshalled onto Default(), preserving the
		// merge-onto-defaults behavior for any field the file omits.
		var raw map[string]any
		if err := json.Unmarshal(b, &raw); err != nil {
			return cfg, fmt.Errorf("parse %s: %w", p, err)
		}
		notices := migrate(raw, schemaMigrations, CurrentSchemaVersion)
		mb, err := json.Marshal(raw)
		if err != nil {
			return cfg, fmt.Errorf("re-encode %s after schema migration: %w", p, err)
		}
		if err := json.Unmarshal(mb, &cfg); err != nil {
			return cfg, fmt.Errorf("parse %s: %w", p, err)
		}
		cfg.Deprecations = notices
	} else if !os.IsNotExist(err) {
		return cfg, err
	}
	applyEnv(&cfg)
	if err := cfg.Validate(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// hostIs reports whether rawURL's host is exactly want (or a subdomain of it).
// A substring test would hand credentials to https://evil.example.com/openrouter.ai.
func hostIs(rawURL, want string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	h := strings.ToLower(u.Hostname())
	return h == want || strings.HasSuffix(h, "."+want)
}

// hostedProvidersNeedingKey are openai-compat endpoints known to require an API
// key. We deliberately do NOT try to enumerate "local" hosts — LAN IPs, docker
// service names, Tailscale addresses, and loopback are all valid keyless
// endpoints for a self-hosted model — so only a KNOWN paid cloud is flagged;
// anything else is left alone (an unreachable local server fails at connect
// time, which is not a credential problem).
var hostedProvidersNeedingKey = []string{
	"api.openai.com", "openrouter.ai", "api.groq.com", "api.mistral.ai",
	"api.together.xyz", "api.together.ai", "api.deepinfra.com", "api.fireworks.ai",
	"generativelanguage.googleapis.com", "api.perplexity.ai", "api.cohere.ai", "api.x.ai",
}

// RemoteEndpointNeedsKey reports whether an openai-compat base URL points at a
// known hosted provider that requires an API key. Used to warn (before a call)
// only when a key is genuinely required — never for local/self-hosted endpoints.
func RemoteEndpointNeedsKey(baseURL string) bool {
	for _, h := range hostedProvidersNeedingKey {
		if hostIs(baseURL, h) {
			return true
		}
	}
	return false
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
	// Only release the OpenRouter key to OpenRouter itself. Host must match
	// exactly (or be a subdomain) — never a substring of the whole URL.
	if v := os.Getenv("OPENROUTER_API_KEY"); v != "" && c.OpenAI.APIKey == "" &&
		hostIs(c.OpenAI.BaseURL, "openrouter.ai") {
		c.OpenAI.APIKey = v
	}
	if v := os.Getenv("GCRAB_TELEGRAM_BOT_TOKEN"); v != "" {
		c.Telegram.BotToken = v
	}
	if v := os.Getenv("GCRAB_PROVIDER"); v != "" {
		c.Provider = v
	}
	if v := os.Getenv("GCRAB_BRAVE_API_KEY"); v != "" {
		c.Web.Search.APIKey = v
	}
	// Like the OpenRouter key above: the generic name is only honoured when
	// the configured provider is the one the key belongs to.
	if v := os.Getenv("BRAVE_API_KEY"); v != "" && c.Web.Search.APIKey == "" &&
		strings.EqualFold(strings.TrimSpace(c.Web.Search.Provider), "brave") {
		c.Web.Search.APIKey = v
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
	// An empty value means a config written before memory_mode existed; treat
	// it as the documented default rather than rejecting the file.
	switch c.Policy.MemoryMode {
	case "", "allow", "ask", "deny":
	default:
		return fmt.Errorf("policy.memory_mode must be allow|ask|deny, got %q", c.Policy.MemoryMode)
	}
	// An empty value means a config written before web_mode existed: deny.
	switch c.Policy.WebMode {
	case "", "deny", "ask", "allow":
	default:
		return fmt.Errorf("policy.web_mode must be deny|ask|allow, got %q", c.Policy.WebMode)
	}
	switch strings.ToLower(strings.TrimSpace(c.Web.Search.Provider)) {
	case "", "brave":
	case "searxng":
		if strings.TrimSpace(c.Web.Search.BaseURL) == "" {
			return fmt.Errorf("web.search.provider is searxng but web.search.base_url is empty")
		}
	default:
		return fmt.Errorf("web.search.provider must be brave, searxng or empty, got %q", c.Web.Search.Provider)
	}
	if b := strings.TrimSpace(c.Web.Search.BaseURL); b != "" {
		if u, err := url.Parse(b); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("web.search.base_url %q is not an http(s) URL", b)
		}
	}
	// A host rule that names no host ("*.", "https://", a typo with a space)
	// would be dropped on load. For deny_hosts that is a rule silently not
	// applied; for allow_hosts it can empty the list, and an empty allowlist
	// means "any host". Refuse the config instead.
	for _, h := range c.Web.AllowHosts {
		if web.NormalizeHost(h) == "" {
			return fmt.Errorf("web.allow_hosts entry %q does not name a host", h)
		}
	}
	for _, h := range c.Web.DenyHosts {
		if web.NormalizeHost(h) == "" {
			return fmt.Errorf("web.deny_hosts entry %q does not name a host", h)
		}
	}
	if c.Web.Search.DailySearches < 0 || c.Web.Search.USDPer1K < 0 || c.Web.TimeoutSeconds < 0 {
		return fmt.Errorf("web.search.daily_searches, web.search.usd_per_1k and web.timeout_seconds must be >= 0")
	}
	// An empty value means a config written before mcp_mode existed: deny.
	switch c.Policy.MCPMode {
	case "", "deny", "ask", "allow":
	default:
		return fmt.Errorf("policy.mcp_mode must be deny|ask|allow, got %q", c.Policy.MCPMode)
	}
	if err := c.MCP.validate(); err != nil {
		return err
	}
	if c.Agent.ContextBudgetTokens < 1000 {
		return fmt.Errorf("agent.context_budget_tokens too small (min 1000)")
	}
	if c.Agent.MaxToolTurns < 1 || c.Agent.MaxToolTurns > 50 {
		return fmt.Errorf("agent.max_tool_turns must be 1..50")
	}
	// A single response larger than the whole context budget blows the ceiling
	// in one round, before any compaction can help. Require positive headroom
	// (0 is not "unlimited" — it makes every provider call fail).
	if c.Agent.MaxOutputTokens < 1 {
		return fmt.Errorf("agent.max_output_tokens must be >= 1")
	}
	if c.Agent.MaxOutputTokens >= c.Agent.ContextBudgetTokens {
		return fmt.Errorf("agent.max_output_tokens (%d) must be less than agent.context_budget_tokens (%d)",
			c.Agent.MaxOutputTokens, c.Agent.ContextBudgetTokens)
	}
	if c.Agent.MemoryMaxBytes < 0 {
		return fmt.Errorf("agent.memory_max_bytes must be >= 0")
	}
	// Memory may occupy at most a quarter of the budget; a larger cap means
	// memory can never be injected at all, which would fail silently.
	if maxMem := c.Agent.ContextBudgetTokens / 4 * 4; c.Agent.MemoryMaxBytes > maxMem {
		return fmt.Errorf("agent.memory_max_bytes (%d) exceeds a quarter of the context budget (%d bytes); memory would never fit in a prompt",
			c.Agent.MemoryMaxBytes, maxMem)
	}
	// The workspace is model-writable; the data dir holds credentials and the
	// audit log. They must not overlap in EITHER direction, or a single symlink
	// (or a plain relative path) turns file tools into a config/log rewriter.
	ws, err := filepath.Abs(c.Agent.WorkspaceDir)
	if err != nil {
		return fmt.Errorf("agent.workspace_dir: %w", err)
	}
	dd, err := filepath.Abs(c.DataDir)
	if err != nil {
		return fmt.Errorf("data_dir: %w", err)
	}
	if ws == dd || isWithin(ws, dd) || isWithin(dd, ws) {
		return fmt.Errorf("agent.workspace_dir (%s) and data_dir (%s) must be disjoint: "+
			"the workspace is model-writable and the data dir holds credentials and the event log", ws, dd)
	}
	if c.Limits.DailyUSD < 0 || c.Limits.DailyTokens < 0 || c.Limits.SessionUSD < 0 ||
		c.Limits.SessionTokens < 0 || c.Limits.InputUSDPerMTok < 0 || c.Limits.OutputUSDPerMTok < 0 {
		return fmt.Errorf("limits.* must be >= 0")
	}
	return nil
}

// MaxMCPServers bounds how many MCP servers one gcrab runs. Each is a
// long-lived process, and each tool it contributes is sent with every request.
const MaxMCPServers = 8

var envKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// validate checks the MCP block. It is checked in every mode, deny included:
// a typo should surface when the config is written, not on the day the
// operator turns MCP on.
func (m MCPConfig) validate() error {
	if len(m.Servers) > MaxMCPServers {
		return fmt.Errorf("mcp.servers has %d entries; the limit is %d", len(m.Servers), MaxMCPServers)
	}
	for name, s := range m.Servers {
		at := "mcp.servers." + name
		if !mcp.ValidServerName(name) {
			return fmt.Errorf("mcp.servers key %q is not a valid server name: use 1-24 lowercase letters, digits or hyphens, starting with a letter or digit", name)
		}
		if strings.TrimSpace(s.Command) == "" {
			return fmt.Errorf("%s.command is empty", at)
		}
		if strings.ContainsRune(s.Command, 0) {
			return fmt.Errorf("%s.command contains a NUL byte", at)
		}
		// A relative path would be resolved against the server's working
		// directory, which is not where the operator was standing when they
		// wrote the config. Name the program on PATH, or give the full path.
		if strings.ContainsAny(s.Command, `/\`) && !filepath.IsAbs(s.Command) {
			return fmt.Errorf("%s.command %q is a relative path: use a program name found on PATH or an absolute path", at, s.Command)
		}
		for _, a := range s.Args {
			if strings.ContainsRune(a, 0) {
				return fmt.Errorf("%s.args contains a NUL byte", at)
			}
		}
		for k, v := range s.Env {
			if !envKeyRe.MatchString(k) {
				return fmt.Errorf("%s.env key %q is not a valid environment variable name", at, k)
			}
			if strings.ContainsRune(v, 0) {
				return fmt.Errorf("%s.env.%s contains a NUL byte", at, k)
			}
		}
		if len(s.Tools) > mcp.MaxToolsPerServer {
			return fmt.Errorf("%s.tools lists %d tools; the limit is %d", at, len(s.Tools), mcp.MaxToolsPerServer)
		}
		seen := map[string]bool{}
		for _, t := range s.Tools {
			if !mcp.ValidToolName(t) {
				return fmt.Errorf("%s.tools entry %q is not a tool name gcrab can offer (letters, digits, _ and -, at most 64)", at, t)
			}
			if len(mcp.FullName(name, t)) > 64 {
				return fmt.Errorf("%s.tools entry %q is too long: %q is over the 64 bytes a model provider accepts", at, t, mcp.FullName(name, t))
			}
			if seen[t] {
				return fmt.Errorf("%s.tools lists %q twice", at, t)
			}
			seen[t] = true
		}
		if p := s.Pin; p != "" {
			if b, err := hex.DecodeString(p); err != nil || len(b) != 32 {
				return fmt.Errorf("%s.pin must be the 64-character fingerprint printed by `gcrab mcp list`", at)
			}
		}
		if s.TimeoutSeconds < 0 || s.TimeoutSeconds > 600 || s.StartTimeoutSeconds < 0 || s.StartTimeoutSeconds > 600 {
			return fmt.Errorf("%s.timeout_seconds and start_timeout_seconds must be 0..600", at)
		}
	}
	return nil
}

// isWithin reports whether child is inside parent (not merely prefixed by it:
// /a/workspace-evil is NOT within /a/workspace).
func isWithin(child, parent string) bool {
	return strings.HasPrefix(child, parent+string(filepath.Separator))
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
