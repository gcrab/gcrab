// Package doctor implements `gcrab doctor`: fast, actionable diagnostics.
package doctor

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/gcrab/gcrab/internal/budget"
	"github.com/gcrab/gcrab/internal/config"
	"github.com/gcrab/gcrab/internal/ctxbudget"
	"github.com/gcrab/gcrab/internal/eventlog"
	"github.com/gcrab/gcrab/internal/mcp"
	"github.com/gcrab/gcrab/internal/memory"
	"github.com/gcrab/gcrab/internal/policy"
	"github.com/gcrab/gcrab/internal/tools"
)

type check struct {
	name string
	ok   bool
	warn bool
	msg  string
}

// Run executes all checks and returns a human-readable report and pass/fail.
func Run() (string, bool) {
	var checks []check
	add := func(name string, ok, warn bool, msg string) {
		checks = append(checks, check{name, ok, warn, msg})
	}

	// Config load + validation
	cfg, err := config.Load()
	if err != nil {
		add("config", false, false, err.Error())
	} else {
		add("config", true, false, config.Path())
	}

	// Config schema version + any migration notices (renamed fields, or a config
	// written by a newer gcrab and being loaded on this one).
	if len(cfg.Deprecations) > 0 {
		add("config schema", true, true, fmt.Sprintf("v%d — %s", cfg.SchemaVersion, strings.Join(cfg.Deprecations, "; ")))
	} else {
		add("config schema", true, false, fmt.Sprintf("v%d (current: v%d)", cfg.SchemaVersion, config.CurrentSchemaVersion))
	}

	// Config file permissions (secrets live there)
	if fi, err := os.Stat(config.Path()); err == nil {
		if fi.Mode().Perm()&0o077 != 0 {
			add("config permissions", false, true, fmt.Sprintf("%s is %v — run: chmod 600 %s", config.Path(), fi.Mode().Perm(), config.Path()))
		} else {
			add("config permissions", true, false, "0600")
		}
	} else {
		add("config permissions", true, true, "no config file yet (defaults in use) — run: gcrab init")
	}

	// Provider credentials
	switch cfg.Provider {
	case "anthropic":
		if cfg.Anthropic.APIKey == "" {
			add("provider credentials", false, false, "anthropic api_key missing (set GCRAB_ANTHROPIC_API_KEY or config)")
		} else {
			add("provider credentials", true, false, "anthropic key present ("+mask(cfg.Anthropic.APIKey)+")")
		}
	case "openai-compat":
		// Local/self-hosted endpoints are keyless by design; only a known paid
		// remote without a key is a failure (kept consistent with the chat/run
		// preflight so doctor actually corroborates that hint).
		if cfg.OpenAI.APIKey == "" && config.RemoteEndpointNeedsKey(cfg.OpenAI.BaseURL) {
			add("provider credentials", false, false, "openai-compat endpoint "+cfg.OpenAI.BaseURL+" requires an API key but none is set (export GCRAB_OPENAI_COMPAT_API_KEY)")
		} else {
			add("provider credentials", true, false, "openai-compat endpoint "+cfg.OpenAI.BaseURL)
		}
	}

	// Provider reachability (HEAD/TCP-level; no tokens spent)
	base := cfg.Anthropic.BaseURL
	if cfg.Provider == "openai-compat" {
		base = cfg.OpenAI.BaseURL
	}
	client := &http.Client{Timeout: 5 * time.Second}
	if resp, err := client.Get(base); err != nil {
		add("provider reachability", false, true, fmt.Sprintf("%s: %v", base, err))
	} else {
		_ = resp.Body.Close()
		add("provider reachability", true, false, fmt.Sprintf("%s (HTTP %d)", base, resp.StatusCode))
	}

	// Effective deny backstop: operators must be able to SEE that their config
	// extended the defaults rather than replacing them.
	pol := policy.New(cfg.Policy, cfg.DataDir)
	// Two different things can mean "exec is off": the policy says no, or the
	// binary has no exec in it at all. An operator auditing a host needs to
	// tell them apart, so both are printed.
	execNote := fmt.Sprintf("exec_mode=%s", pol.ExecMode())
	if !tools.ExecCompiledIn() {
		execNote = "exec NOT COMPILED IN (-tags=noexec); exec_mode=" + string(pol.ExecMode()) + " is moot"
	}
	add("policy", true, false, fmt.Sprintf("%s, memory_mode=%s, %d deny rules active (defaults are always included)",
		execNote, pol.MemoryMode(), len(pol.DenyRules())))

	// Web tools: are they on, and if so, is the configuration one the operator
	// would choose with the trade-offs in front of them?
	for _, c := range webChecks(cfg, pol) {
		add(c.name, c.ok, c.warn, c.msg)
	}

	// MCP servers: static checks only. doctor never starts one; `gcrab mcp
	// list` does, when the operator asks.
	for _, c := range mcpChecks(cfg, pol) {
		add(c.name, c.ok, c.warn, c.msg)
	}

	// Spend cap: is there a brake, and can a $ cap actually be enforced?
	model := cfg.Anthropic.Model
	if cfg.Provider == "openai-compat" {
		model = cfg.OpenAI.Model
	}
	led := budget.New(cfg.DataDir, model, budget.Limits{
		DailyUSD: cfg.Limits.DailyUSD, DailyTokens: cfg.Limits.DailyTokens,
		InputUSDPerMTok: cfg.Limits.InputUSDPerMTok, OutputUSDPerMTok: cfg.Limits.OutputUSDPerMTok,
	})
	switch {
	case cfg.Limits.DailyUSD <= 0 && cfg.Limits.DailyTokens <= 0:
		add("spend cap", true, true, "no daily cap set — gcrab won't halt on spend. Set limits.daily_usd (or daily_tokens) to enable the brake.")
	case cfg.Limits.DailyUSD > 0 && !led.Priced():
		add("spend cap", false, false, fmt.Sprintf("limits.daily_usd is set but no price is known for %q — the DOLLAR cap is INERT. Set limits.input/output_usd_per_mtok.", model))
	default:
		parts := []string{}
		if cfg.Limits.DailyUSD > 0 {
			parts = append(parts, fmt.Sprintf("$%.2f/day", cfg.Limits.DailyUSD))
		}
		if cfg.Limits.DailyTokens > 0 {
			parts = append(parts, fmt.Sprintf("%d tok/day", cfg.Limits.DailyTokens))
		}
		add("spend cap", true, false, "active: "+strings.Join(parts, ", ")+" (fail-closed)")
	}

	// Workspace / data-dir separation: the workspace is model-writable.
	if ws, err := filepath.Abs(cfg.Agent.WorkspaceDir); err == nil {
		if dd, err := filepath.Abs(cfg.DataDir); err == nil {
			if ws == dd || strings.HasPrefix(ws, dd+string(filepath.Separator)) || strings.HasPrefix(dd, ws+string(filepath.Separator)) {
				add("workspace isolation", false, false,
					fmt.Sprintf("workspace %s overlaps data dir %s — file tools could reach config.json and the event log", ws, dd))
			} else {
				add("workspace isolation", true, false, ws+" (disjoint from "+dd+")")
			}
		}
	}

	// Telegram sanity
	if cfg.Telegram.Enabled {
		if cfg.Telegram.BotToken == "" {
			add("telegram", false, false, "enabled but bot_token missing")
		} else if len(cfg.Telegram.AllowedChatIDs) == 0 {
			add("telegram", false, false, "enabled but allowed_chat_ids empty — gcrab refuses to run an open bot")
		} else {
			add("telegram", true, false, fmt.Sprintf("token present (%s), %d allowlisted chats", mask(cfg.Telegram.BotToken), len(cfg.Telegram.AllowedChatIDs)))
		}
	} else {
		add("telegram", true, true, "disabled")
	}

	// Data dir writable
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		add("data dir", false, false, err.Error())
	} else {
		add("data dir", true, false, cfg.DataDir)
	}

	// Memory pressure vs context budget. Mirror ctxbudget.Compile exactly:
	// memory is injected only if system-prompt tokens + memory tokens fit within
	// a quarter of the budget. Ignoring the system prompt (as this once did)
	// reports memory green while Compile silently drops it.
	mem := memory.New(cfg.DataDir, cfg.Agent.MemoryMaxBytes)
	// Memory is per-namespace; check the largest one against the budget (that is
	// the one at risk of being excluded). With no config override, namespaces
	// are per-session.
	ns := cfg.Agent.MemoryNamespace
	nsList := mem.Namespaces()
	if ns != "" {
		nsList = []string{ns}
	}
	worstNS, worstTok := "", 0
	for _, n := range nsList {
		// Recall with an empty query returns the most recent notes within the
		// budget, which is the worst case a turn can actually inject.
		recalled, _ := mem.Recall(n, "", cfg.Agent.MemoryMaxBytes)
		if tk := ctxbudget.EstimateTokens(recalled); tk > worstTok {
			worstNS, worstTok = n, tk
		}
	}
	// One turn ranks a bounded number of notes. Past that, older notes are
	// not considered at all, which the operator should hear from doctor rather
	// than discover as an agent that has forgotten things.
	for _, n := range nsList {
		if total, considered := mem.NoteCount(n); total > considered {
			add("memory notes", false, true, fmt.Sprintf("namespace %s holds %d notes; a turn searches only %d of them (the agent's own notes first, newest first, then imported ones) — archive or merge old notes", n, total, considered))
		}
	}
	sysT := ctxbudget.EstimateTokens(cfg.Agent.SystemPrompt)
	scope := "per-session"
	if ns != "" {
		scope = "namespace " + ns
	}
	if sysT+worstTok > cfg.Agent.ContextBudgetTokens/4 {
		add("memory size", false, true, fmt.Sprintf("memory (%s) ≈%d tokens + system prompt ≈%d exceeds the %d-token quarter-budget and will be EXCLUDED — prune %s or shorten the system prompt", worstNS, worstTok, sysT, cfg.Agent.ContextBudgetTokens/4, mem.Path(worstNS)))
	} else {
		add("memory size", true, false, fmt.Sprintf("%s, largest ≈%d tokens (budget %d)", scope, worstTok, cfg.Agent.ContextBudgetTokens))
	}

	// Sessions overview
	if sessions, err := eventlog.Sessions(cfg.DataDir); err == nil {
		add("sessions", true, false, fmt.Sprintf("%d session logs", len(sessions)))
	}

	// Runtime footprint
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	add("runtime", true, false, fmt.Sprintf("go %s, heap %d KB", runtime.Version(), ms.HeapAlloc/1024))

	// Render
	var b strings.Builder
	allOK := true
	for _, c := range checks {
		icon := "✔"
		if !c.ok && c.warn {
			icon = "⚠"
		} else if !c.ok {
			icon = "✘"
			allOK = false
		}
		fmt.Fprintf(&b, " %s %-22s %s\n", icon, c.name, c.msg)
	}
	if allOK {
		b.WriteString("\ngcrab doctor: all critical checks passed.\n")
	} else {
		b.WriteString("\ngcrab doctor: FAILURES above must be fixed before `gcrab run`.\n")
	}
	return b.String(), allOK
}

func mask(s string) string {
	if len(s) <= 8 {
		return "****"
	}
	return s[:4] + "…" + s[len(s)-4:]
}

// webChecks reports the state of web_search and web_fetch.
//
// Off is a pass, not a warning: off is the default and a perfectly good place
// to stay. On, it names each setting that widens what a web page could do, so
// the operator sees the combination they chose rather than discovering it.
func webChecks(cfg config.Config, pol *policy.Engine) []check {
	mode := pol.WebMode()
	if mode == "deny" {
		return []check{{"web tools", true, false, "off (policy.web_mode=deny): web_search and web_fetch are not offered to the model"}}
	}
	var out []check

	hosts := "any public host"
	if n := len(cfg.Web.AllowHosts); n > 0 {
		hosts = fmt.Sprintf("%d allowlisted host(s)", n)
	}
	if n := len(cfg.Web.DenyHosts); n > 0 {
		hosts += fmt.Sprintf(", %d denied", n)
	}
	out = append(out, check{"web tools", true, false, fmt.Sprintf("web_mode=%s, web_fetch may read %s", mode, hosts)})

	switch prov := strings.ToLower(strings.TrimSpace(cfg.Web.Search.Provider)); {
	case prov == "":
		out = append(out, check{"web search", true, true, "no provider set (web.search.provider): web_fetch works, web_search is not offered"})
	case prov == "brave" && cfg.Web.Search.APIKey == "":
		out = append(out, check{"web search", false, false, "provider is brave but no API key is set (web.search.api_key or GCRAB_BRAVE_API_KEY): web_search is not offered"})
	default:
		capNote := "no daily search cap"
		if cfg.Web.Search.DailySearches > 0 {
			capNote = fmt.Sprintf("%d searches/day (fail-closed)", cfg.Web.Search.DailySearches)
		}
		key := ""
		if cfg.Web.Search.APIKey != "" {
			key = ", key present (" + mask(cfg.Web.Search.APIKey) + ")"
		}
		// No daily cap is a warning, not a note: it renders as ⚠.
		noCap := cfg.Web.Search.DailySearches == 0
		out = append(out, check{"web search", !noCap, noCap,
			fmt.Sprintf("%s%s, %s, $%.4f per search counted toward limits.daily_usd", prov, key, capNote, cfg.Web.Search.SearchUSD())})
	}

	// The checks below are warnings: ok=false with warn=true, which doctor
	// renders as ⚠ and does not count as a failure. (ok=true with warn=true
	// is a note and renders as a plain pass, which is not what a risky
	// combination should look like.)
	//
	// A fetch is also a way to send: the URL carries whatever the model puts
	// in it. In allow mode with no host list, nobody sees that URL first.
	if mode == "allow" && len(cfg.Web.AllowHosts) == 0 {
		out = append(out, check{"web exposure", false, true,
			"web_mode=allow with no web.allow_hosts: the agent can request any public URL unasked, and a URL can carry data out. Use web_mode=ask, or list the hosts it needs."})
	}
	// The taint rule holds exec and remember to ask for the rest of a turn
	// that saw web content. It does not follow content into later turns, so
	// the durable-write and command gates should not be on allow at all.
	if pol.MemoryMode() == "allow" {
		out = append(out, check{"web + memory", false, true,
			"memory_mode=allow with web on: within a turn that read the web, remember is held to ask, but a later turn is not. Set policy.memory_mode=ask."})
	}
	if tools.ExecCompiledIn() && pol.ExecMode() == "allow" {
		out = append(out, check{"web + exec", false, true,
			"exec_mode=allow with web on: within a turn that read the web, exec is held to ask, but a later turn is not. Set policy.exec_mode=ask."})
	}
	return out
}

// unpinnedPackage returns the argument that makes a server's launch command
// fetch "whatever is newest", or "". It knows two shapes: any argument ending
// in @latest, and a package handed to npx or bunx with no @version at all.
func unpinnedPackage(command string, args []string) string {
	for _, a := range append([]string{command}, args...) {
		if strings.HasSuffix(a, "@latest") {
			return a
		}
	}
	switch filepath.Base(command) {
	case "npx", "bunx":
		for _, a := range args {
			if strings.HasPrefix(a, "-") {
				continue
			}
			// The first non-flag argument is the package. A scoped name
			// starts with @, so a version shows as an @ after the first byte.
			if len(a) > 0 && !strings.Contains(a[1:], "@") {
				return a
			}
			break
		}
	}
	return ""
}

// mcpChecks reports the state of the MCP servers without starting any.
//
// Starting a server means running a program, and `gcrab doctor` is the
// command an operator runs to find out what a config would do. So the checks
// here read the config and the filesystem only. What a server actually
// offers is `gcrab mcp list`.
func mcpChecks(cfg config.Config, pol *policy.Engine) []check {
	mode := pol.MCPMode()
	n := len(cfg.MCP.Servers)
	if mode == "deny" {
		msg := "off (policy.mcp_mode=deny): no MCP server is started and no external tool is offered"
		if n > 0 {
			msg = fmt.Sprintf("off (policy.mcp_mode=deny): %d server(s) configured, none started", n)
		}
		return []check{{"external tools", true, false, msg}}
	}
	if n == 0 {
		return []check{{"external tools", false, true, "mcp_mode=" + mode + " but mcp.servers is empty: nothing to offer"}}
	}
	if !mcp.CanSpawn {
		return []check{{"external tools", false, false,
			"mcp_mode=" + mode + " but this build cannot start a process (-tags=noexec): MCP servers will not run"}}
	}
	out := []check{{"external tools", true, false, fmt.Sprintf("mcp_mode=%s, %d server(s); run `gcrab mcp list` to see what each offers", mode, n)}}

	names := make([]string, 0, n)
	for name := range cfg.MCP.Servers {
		names = append(names, name)
	}
	sort.Strings(names)
	anyAfterUntrusted := false
	for _, name := range names {
		s := cfg.MCP.Servers[name]
		label := "external tools: " + name
		if _, found, checked := mcp.FindProgram(s.Command); checked && !found {
			out = append(out, check{label, false, false, fmt.Sprintf("command %q was not found or is not executable: the server will not start", s.Command)})
			continue
		}
		if len(s.Tools) == 0 {
			out = append(out, check{label, false, true, "no tools listed (mcp.servers." + name + ".tools): the server starts but nothing of it is offered"})
			continue
		}
		var notes []string
		warn := false
		if s.Pin == "" {
			warn = true
			notes = append(notes, "tool definitions are not pinned (set .pin from `gcrab mcp list`), so a server update can change what the model is told")
		}
		if a := unpinnedPackage(s.Command, s.Args); a != "" {
			warn = true
			notes = append(notes, "runs "+a+" with no fixed version: every start may run different code; name a version")
		}
		if s.AllowAfterUntrusted {
			anyAfterUntrusted = true
		}
		msg := fmt.Sprintf("%d tool(s) allowlisted", len(s.Tools))
		if len(notes) > 0 {
			msg += "; " + strings.Join(notes, "; ")
		}
		out = append(out, check{label, !warn, warn, msg})
	}

	if mode == "allow" {
		out = append(out, check{"external tools exposure", false, true,
			"mcp_mode=allow: calls run without asking until third-party content enters the turn. Use mcp_mode=ask unless every allowlisted tool is one you would let the model use unasked."})
		if anyAfterUntrusted {
			out = append(out, check{"external tools exposure", false, true,
				"a server is marked allow_after_untrusted: content it or the web returns can steer its tools with nobody asked. Keep that server isolated (no logged-in profiles, limited origins)."})
		}
	}
	// The same cross-turn gap the web checks describe. Said once: if web is
	// on, webChecks has already said it.
	if pol.WebMode() == "deny" {
		if pol.MemoryMode() == "allow" {
			out = append(out, check{"external tools + memory", false, true,
				"memory_mode=allow with external tools on: within a turn that saw their output, remember is held to ask, but a later turn is not. Set policy.memory_mode=ask."})
		}
		if tools.ExecCompiledIn() && pol.ExecMode() == "allow" {
			out = append(out, check{"external tools + exec", false, true,
				"exec_mode=allow with external tools on: within a turn that saw their output, exec is held to ask, but a later turn is not. Set policy.exec_mode=ask."})
		}
	}
	return out
}
