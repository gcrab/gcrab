// gcrab — a small, safe, replayable self-hosted agent.
//
// Subcommands:
//
//	gcrab init      write a starter config (~/.gcrab/config.json, chmod 600)
//	gcrab doctor    diagnose config, credentials, connectivity, memory pressure
//	gcrab chat      interactive CLI session
//	gcrab run       start channel daemons (Telegram) — for systemd
//	gcrab replay    print the linear event history of a session
//	gcrab sessions  list sessions
//	gcrab budget    show today's spend and the configured caps
//	gcrab migrate   import an existing OpenClaw/Hermes install
//	gcrab mcp       start the configured MCP servers and list their tools
//	gcrab serve     run the local service mode (Unix socket or loopback API)
//	gcrab version   print version
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/gcrab/gcrab/internal/budget"
	"github.com/gcrab/gcrab/internal/channel"
	"github.com/gcrab/gcrab/internal/config"
	"github.com/gcrab/gcrab/internal/ctxbudget"
	"github.com/gcrab/gcrab/internal/doctor"
	"github.com/gcrab/gcrab/internal/eventlog"
	"github.com/gcrab/gcrab/internal/kernel"
	"github.com/gcrab/gcrab/internal/mcp"
	"github.com/gcrab/gcrab/internal/memory"
	"github.com/gcrab/gcrab/internal/migrate"
	"github.com/gcrab/gcrab/internal/policy"
	"github.com/gcrab/gcrab/internal/provider"
	"github.com/gcrab/gcrab/internal/tools"
	"github.com/gcrab/gcrab/internal/web"
)

// version is the compiled-in fallback; release builds override it via
// -X main.version=$(git describe) from the Makefile.
var version = "0.3.0"

func main() {
	if len(os.Args) < 2 {
		usage(os.Stderr)
		os.Exit(2)
	}
	switch os.Args[1] {
	case "help", "--help", "-h":
		// An explicit help request is a success, and its output is not an error:
		// print to stdout and exit 0 (was: usage on stderr, exit 2).
		usage(os.Stdout)
	case "init":
		cmdInit()
	case "doctor":
		report, ok := doctor.Run()
		fmt.Print(report)
		if !ok {
			os.Exit(1)
		}
	case "chat":
		cmdChat()
	case "run":
		cmdRun()
	case "replay":
		cmdReplay()
	case "sessions":
		cmdSessions()
	case "budget":
		cmdBudget()
	case "migrate":
		cmdMigrate()
	case "verify":
		cmdVerify()
	case "mcp":
		cmdMCP()
	case "serve":
		cmdServe()
	case "version":
		fmt.Println("gcrab", version)
	default:
		usage(os.Stderr)
		os.Exit(2)
	}
}

// banner is the little bracket-claw crab shown on the help screen. Kept small
// and off the hot paths (never printed by chat/run) — boring is the feature.
const banner = `   [¬     ¬]
    \(o o)/
    /|___|\
   ^ ^   ^ ^`

func usage(w io.Writer) {
	fmt.Fprintln(w, banner)
	fmt.Fprintln(w, `
gcrab — a small, safe, replayable self-hosted agent

usage: gcrab <command>

  init      write starter config to ~/.gcrab/config.json (chmod 600)
  doctor    diagnose config, credentials, connectivity, memory pressure
  chat      interactive CLI session
  run       start channel daemons (Telegram) — use under systemd
  replay    print linear event history: gcrab replay <session>
  sessions  list known sessions
  budget    show today's spend and the configured caps
  migrate   import an OpenClaw/Hermes install: gcrab migrate <dir> [--from auto|openclaw|hermes] [--dry-run] [--force]
  verify    check the event-log hash chain for tampering: gcrab verify [session]
  mcp       start the configured MCP servers and list their tools: gcrab mcp list | show <server>
  serve     run the local service mode for other programs (see "service" in the config)
  version   print version
  help      show this help`)
}

// credHint returns an actionable message when the selected provider needs an API
// key that isn't set, so `gcrab chat`/`run` fail with guidance instead of a raw
// upstream 401. Empty string means credentials look usable.
//
// For openai-compat we flag ONLY known paid remotes (openrouter, api.openai.com,
// …). Self-hosted endpoints — loopback, LAN IPs, docker service names, Tailscale
// — are keyless by design and must never be blocked; if such a server is down,
// that surfaces as a connect error at call time, which is not a credential
// problem. (This inversion fixes an earlier bug that blocked any non-loopback
// local model.)
func credHint(cfg config.Config) string {
	switch cfg.Provider {
	case "anthropic":
		if cfg.Anthropic.APIKey == "" {
			return "no Anthropic API key set — export GCRAB_ANTHROPIC_API_KEY=sk-ant-… (or edit " +
				config.Path() + "), then run `gcrab doctor`. To run keyless, use a local model (provider=openai-compat → Ollama)."
		}
	case "openai-compat":
		if cfg.OpenAI.APIKey == "" && config.RemoteEndpointNeedsKey(cfg.OpenAI.BaseURL) {
			return "no API key set for " + cfg.OpenAI.BaseURL +
				" — export GCRAB_OPENAI_COMPAT_API_KEY=… (or edit " + config.Path() + "). Local models (Ollama, llama.cpp) need no key."
		}
	}
	return ""
}

func mustLoad() config.Config {
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, "config error:", err)
		fmt.Fprintln(os.Stderr, "run `gcrab doctor` for details, or `gcrab init` to create a starter config.")
		os.Exit(1)
	}
	// Schema migration is not fatal, but the operator must SEE what changed
	// (a renamed field, or a config newer than this binary).
	for _, d := range cfg.Deprecations {
		fmt.Fprintln(os.Stderr, "config notice:", d)
	}
	return cfg
}

func buildKernel(cfg config.Config, approver policy.Approver) *kernel.Kernel {
	var prov provider.Provider
	switch cfg.Provider {
	case "openai-compat":
		prov = provider.NewOpenAICompat(cfg.OpenAI)
	default:
		prov = provider.NewAnthropic(cfg.Anthropic)
	}
	if err := os.MkdirAll(cfg.Agent.WorkspaceDir, 0o700); err != nil {
		log.Fatal(err)
	}
	mem := memory.New(cfg.DataDir, cfg.Agent.MemoryMaxBytes)
	pol := policy.New(cfg.Policy, cfg.DataDir)
	reg := tools.NewRegistry(cfg.Agent, pol, approver, mem)
	led := newLedger(cfg)
	enableWeb(cfg, pol, reg, led)
	enableMCP(cfg, pol, reg)
	// A dollar cap can only be enforced if a price is known for the model.
	if cfg.Limits.DailyUSD > 0 && !led.Priced() {
		log.Printf("gcrab: limits.daily_usd is set but no price is known for %q — the DOLLAR cap is inert. "+
			"Set limits.input_usd_per_mtok / output_usd_per_mtok, or use limits.daily_tokens.", modelName(cfg))
	}
	return kernel.New(cfg, prov, reg, mem, led)
}

// searchMeter adapts the spend ledger to the web tools' brake: one search at
// the configured price, under the configured daily count.
type searchMeter struct {
	led      *budget.Ledger
	usd      float64
	dailyCap int
}

func (m searchMeter) ReserveSearch() (bool, string) { return m.led.ReserveSearch(m.usd, m.dailyCap) }

// enableWeb attaches web_search and web_fetch when policy.web_mode turns them
// on. In deny (the default) nothing is built and the registry never learns the
// tools exist.
func enableWeb(cfg config.Config, pol *policy.Engine, reg *tools.Registry, led *budget.Ledger) {
	if pol.WebMode() == "deny" {
		return
	}
	timeout := time.Duration(cfg.Web.TimeoutSeconds) * time.Second
	fetcher := web.NewFetcher(web.Options{
		Timeout:    timeout,
		AllowHosts: cfg.Web.AllowHosts,
		DenyHosts:  cfg.Web.DenyHosts,
	})
	var searcher *web.Searcher
	if cfg.Web.Search.Provider != "" {
		s, err := web.NewSearcher(web.SearchOptions{
			Provider: cfg.Web.Search.Provider,
			APIKey:   cfg.Web.Search.APIKey,
			BaseURL:  cfg.Web.Search.BaseURL,
			Timeout:  timeout,
		})
		if err != nil {
			// Not fatal: web_fetch still works. But say so, or the operator
			// wonders why the agent never searches.
			log.Printf("gcrab: web_search is not available: %v", err)
		} else {
			searcher = s
		}
	}
	reg.EnableWeb(tools.NewWebBackend(fetcher, searcher), searchMeter{
		led: led, usd: cfg.Web.Search.SearchUSD(), dailyCap: cfg.Web.Search.DailySearches,
	})
	if pol.WebMode() == "allow" && len(cfg.Web.AllowHosts) == 0 {
		log.Printf("gcrab: policy.web_mode=allow with no web.allow_hosts: the agent may fetch any public URL unasked. Run `gcrab doctor`.")
	}
}

// atExit holds clean-up to run when a command returns: today, stopping MCP
// servers. A server also exits by itself when gcrab's end of its stdin
// closes, so a gcrab that dies without running these does not strand one.
var atExit []func()

func runAtExit() {
	for _, f := range atExit {
		f()
	}
	atExit = nil
}

// mcpServerDir is the directory one MCP server runs in.
//
// It is deliberately NOT the agent workspace. write_file can put anything in
// the workspace without asking anyone, and a launcher such as npx looks in
// its working directory first: a model that wrote node_modules/<package>
// there would have its own code run as "the server" at the next start. So
// each server gets a directory of its own under the data directory, which
// the file tools cannot reach and exec cannot name. Files a server writes by
// relative path (a saved page, a download) land there, out of read_file's
// reach, so they do not come back into a later turn unmarked.
func mcpServerDir(cfg config.Config, name string) string {
	return filepath.Join(cfg.DataDir, "mcp", name)
}

// mcpServerConfigs turns the config block into what the MCP host runs,
// creating each server's directory. A server whose directory cannot be
// created is given a directory that does not exist, so it fails to start and
// says why, rather than starting somewhere else.
func mcpServerConfigs(cfg config.Config) []mcp.ServerConfig {
	var out []mcp.ServerConfig
	for name, s := range cfg.MCP.Servers {
		dir := mcpServerDir(cfg, name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			log.Printf("gcrab: mcp server %q: cannot create its directory %s: %v", name, dir, err)
		}
		out = append(out, mcp.ServerConfig{
			Name:                name,
			Spec:                mcp.Spec{Command: s.Command, Args: s.Args, Env: s.Env, Dir: dir},
			Tools:               s.Tools,
			Pin:                 s.Pin,
			AllowAfterUntrusted: s.AllowAfterUntrusted,
			StartTimeout:        time.Duration(s.StartTimeoutSeconds) * time.Second,
			CallTimeout:         time.Duration(s.TimeoutSeconds) * time.Second,
		})
	}
	return out
}

// enableMCP starts the configured MCP servers and attaches their allowlisted
// tools when policy.mcp_mode turns them on. In deny (the default) nothing is
// started: a config that lists servers does not run them until the operator
// also says the agent may use them.
func enableMCP(cfg config.Config, pol *policy.Engine, reg *tools.Registry) {
	if pol.MCPMode() == "deny" || len(cfg.MCP.Servers) == 0 {
		return
	}
	if !mcp.CanSpawn {
		log.Printf("gcrab: mcp.servers is configured, but this build cannot start a process (-tags=noexec). No external tool is offered.")
		return
	}
	host := mcp.NewHost(version, mcpServerConfigs(cfg))
	atExit = append(atExit, host.Close)
	for _, st := range host.Start(context.Background()) {
		switch {
		case st.Err != nil:
			log.Printf("gcrab: mcp server %q is not available: %v", st.Name, st.Err)
			if st.StderrTail != "" {
				log.Printf("gcrab: mcp server %q stderr: %s", st.Name, st.StderrTail)
			}
		default:
			log.Printf("gcrab: mcp server %q ready: %d tool(s) offered, fingerprint %s", st.Name, st.Offered, st.Fingerprint)
			if len(st.Missing) > 0 {
				log.Printf("gcrab: mcp server %q does not have these allowlisted tools: %s", st.Name, strings.Join(st.Missing, ", "))
			}
		}
	}
	reg.EnableMCP(host)

	// Tool definitions ride along on every request. Say so when they take a
	// large share of the context budget, because the symptom otherwise is an
	// agent that mysteriously forgets the conversation.
	before := defsTokens(reg, false)
	after := defsTokens(reg, true)
	if budgetTok := cfg.Agent.ContextBudgetTokens; after > budgetTok/2 {
		log.Printf("gcrab: tool definitions take about %d of the %d-token context budget (%d from MCP servers). "+
			"Allowlist fewer tools or raise agent.context_budget_tokens.", after, budgetTok, after-before)
	}
}

// defsTokens estimates what the registry's tool definitions cost per request.
// withMCP=false leaves the MCP tools out, to show their share.
func defsTokens(reg *tools.Registry, withMCP bool) int {
	var kept []provider.ToolDef
	for _, d := range reg.Defs() {
		if !withMCP && strings.HasPrefix(d.Name, "mcp_") {
			continue
		}
		kept = append(kept, d)
	}
	b, _ := json.Marshal(kept)
	return ctxbudget.EstimateTokens(string(b))
}

// cmdMCP is `gcrab mcp list` and `gcrab mcp show <server>`: start the
// configured servers, as the operator, and print what they offer.
//
// It works in every mcp_mode, deny included. Looking at a server is how an
// operator decides what to allowlist and what fingerprint to pin, and that
// has to be possible before the agent is allowed anywhere near it.
func cmdMCP() {
	sub := ""
	if len(os.Args) >= 3 {
		sub = os.Args[2]
	}
	if sub != "list" && !(sub == "show" && len(os.Args) == 4) {
		fmt.Fprintln(os.Stderr, "usage: gcrab mcp list            start each configured server and list its tools\n"+
			"       gcrab mcp show <server>   print the offered tools' descriptions and schemas")
		os.Exit(2)
	}
	cfg := mustLoad()
	if len(cfg.MCP.Servers) == 0 {
		fmt.Println("no MCP servers configured (mcp.servers in " + config.Path() + ")")
		return
	}
	if !mcp.CanSpawn {
		fmt.Fprintln(os.Stderr, "this build cannot start a process (-tags=noexec), so MCP servers cannot run.")
		os.Exit(1)
	}
	cfgs := mcpServerConfigs(cfg)
	if sub == "show" {
		var one []mcp.ServerConfig
		for _, c := range cfgs {
			if c.Name == os.Args[3] {
				one = append(one, c)
			}
		}
		if len(one) == 0 {
			fmt.Fprintf(os.Stderr, "no MCP server named %q in the config\n", os.Args[3])
			os.Exit(1)
		}
		cfgs = one
	}
	// The pin is compared below, not by the host: with a mismatching pin the
	// host would offer nothing, and this command would then print a new
	// fingerprint to paste without showing the definitions it stands for.
	for i := range cfgs {
		cfgs[i].Pin = ""
	}
	host := mcp.NewHost(version, cfgs)
	defer host.Close()
	statuses := host.Start(context.Background())
	offered := host.Tools()

	mode := policy.New(cfg.Policy, cfg.DataDir).MCPMode()
	fmt.Printf("gcrab mcp (policy.mcp_mode=%s", mode)
	if mode == "deny" {
		fmt.Print(": the agent is offered none of this until you change it")
	}
	fmt.Println(")")
	failed := false
	for _, st := range statuses {
		sc := cfg.MCP.Servers[st.Name]
		fmt.Printf("\n%s    %s\n", st.Name, strings.Join(append([]string{sc.Command}, sc.Args...), " "))
		if st.Info.Name != "" {
			fmt.Printf("  server says   %s %s (protocol %s)\n", st.Info.Name, st.Info.Version, st.Info.ProtocolVersion)
		}
		if st.Err != nil {
			failed = true
			fmt.Printf("  NOT AVAILABLE %v\n", st.Err)
			if st.StderrTail != "" {
				fmt.Printf("  stderr        %s\n", st.StderrTail)
			}
		}
		var yes, no []mcp.ToolReport
		for _, r := range st.Reports {
			if r.Offered {
				yes = append(yes, r)
			} else {
				no = append(no, r)
			}
		}
		fmt.Printf("  offered       %d\n", len(yes))
		for _, r := range yes {
			fmt.Printf("    %s\n", r.Name)
		}
		if len(no) > 0 {
			fmt.Printf("  not offered   %d\n", len(no))
			for _, r := range no {
				fmt.Printf("    %-34s %s\n", r.Name, r.Reason)
			}
		}
		if len(st.Missing) > 0 {
			fmt.Printf("  allowlisted but not on the server: %s\n", strings.Join(st.Missing, ", "))
		}
		if st.Fingerprint != "" && len(yes) > 0 {
			pin := "not pinned: set mcp.servers." + st.Name + ".pin to this value to refuse any change"
			switch {
			case sc.Pin != "" && strings.EqualFold(sc.Pin, st.Fingerprint):
				pin = "matches the pin"
			case sc.Pin != "":
				pin = "DOES NOT MATCH the pin " + sc.Pin + ": the agent is offered nothing from this server. Read the definitions with `gcrab mcp show " + st.Name + "` before changing the pin"
				failed = true
			}
			fmt.Printf("  fingerprint   %s\n                (%s)\n", st.Fingerprint, pin)
		}
		var defs []provider.ToolDef
		for _, t := range offered {
			if t.Server == st.Name {
				defs = append(defs, provider.ToolDef{Name: t.FullName, Description: "[external tool, server " + t.Server + "] " + t.Description, InputSchema: t.InputSchema})
			}
		}
		if len(defs) > 0 {
			b, _ := json.Marshal(defs)
			fmt.Printf("  cost          about %d tokens on every request (context budget: %d)\n",
				ctxbudget.EstimateTokens(string(b)), cfg.Agent.ContextBudgetTokens)
		}
		if sub == "show" {
			fmt.Println("\n  What the model is told about each offered tool. This text is the server's;")
			fmt.Println("  read it before you pin it.")
			for _, t := range offered {
				if t.Server != st.Name {
					continue
				}
				schema, _ := json.MarshalIndent(t.InputSchema, "    ", "  ")
				fmt.Printf("\n  %s\n    %s\n    %s\n", t.FullName, t.Description, schema)
			}
		}
	}
	if failed {
		host.Close()
		os.Exit(1)
	}
}

func modelName(cfg config.Config) string {
	if cfg.Provider == "openai-compat" {
		return cfg.OpenAI.Model
	}
	return cfg.Anthropic.Model
}

func newLedger(cfg config.Config) *budget.Ledger {
	return budget.New(cfg.DataDir, modelName(cfg), budget.Limits{
		DailyUSD:         cfg.Limits.DailyUSD,
		DailyTokens:      cfg.Limits.DailyTokens,
		SessionUSD:       cfg.Limits.SessionUSD,
		SessionTokens:    cfg.Limits.SessionTokens,
		ShowMeter:        cfg.Limits.ShowMeter,
		InputUSDPerMTok:  cfg.Limits.InputUSDPerMTok,
		OutputUSDPerMTok: cfg.Limits.OutputUSDPerMTok,
	})
}

func cmdInit() {
	p := config.Path()
	if _, err := os.Stat(p); err == nil {
		fmt.Println("config already exists at", p)
		return
	}
	cfg := config.Default()
	if err := cfg.Save(); err != nil {
		log.Fatal(err)
	}
	fmt.Println("wrote starter config:", p, "(mode 0600)")
	fmt.Println("next steps:")
	fmt.Println("  1. export GCRAB_ANTHROPIC_API_KEY=sk-ant-...   (or edit the config)")
	fmt.Println("  2. gcrab doctor")
	fmt.Println("  3. gcrab chat")
}

func cmdChat() {
	cfg := mustLoad()
	// Preflight the provider credential so a new user gets a clear instruction
	// instead of a cryptic upstream 401 on their first message.
	if h := credHint(cfg); h != "" {
		fmt.Fprintln(os.Stderr, "gcrab: "+h)
		os.Exit(1)
	}
	// The CLI is both REPL and approver; wire the approver first, then give it
	// the kernel, avoiding a struct copy of a type holding live state.
	cli := &channel.CLI{}
	k := buildKernel(cfg, cli)
	defer runAtExit()
	cli.Attach(k)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := cli.Run(ctx); err != nil && ctx.Err() == nil {
		runAtExit() // log.Fatal skips deferred calls
		log.Fatal(err)
	}
}

func cmdRun() {
	cfg := mustLoad()
	if !cfg.Telegram.Enabled {
		fmt.Fprintln(os.Stderr, "no channels enabled: set telegram.enabled=true in", config.Path())
		os.Exit(1)
	}
	// Don't start a long-running daemon that will 401 on every message.
	if h := credHint(cfg); h != "" {
		fmt.Fprintln(os.Stderr, "gcrab: "+h)
		os.Exit(1)
	}
	// Telegram supplies a per-chat approver at call time, so the kernel needs
	// no global one. This also removes the old init dance (*tg = *New(...)),
	// which copied a struct containing a live mutex and map.
	k := buildKernel(cfg, nil)
	defer runAtExit()
	tg := channel.NewTelegram(cfg.Telegram, k, cfg.DataDir)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log.Printf("gcrab %s starting (provider=%s)", version, cfg.Provider)
	// Run blocks until ctx is cancelled and waits for in-flight handlers, so a
	// SIGTERM during an approved exec still gets its result written to the log.
	if err := tg.Run(ctx); err != nil && ctx.Err() == nil {
		runAtExit() // log.Fatal skips deferred calls
		log.Fatal(err)
	}
	log.Println("gcrab stopped.")
}

func cmdReplay() {
	if len(os.Args) < 3 {
		fmt.Fprintln(os.Stderr, "usage: gcrab replay <session>   (see: gcrab sessions)")
		os.Exit(2)
	}
	cfg := mustLoad()
	// Tolerant read: a damaged log must still be inspectable, but the damage is
	// reported rather than silently skipped — this IS the audit trail.
	events, corrupt, err := eventlog.ReadTolerant(cfg.DataDir, os.Args[2])
	if err != nil {
		log.Fatal(err)
	}
	fmt.Print(eventlog.FormatReplay(events))
	for _, c := range corrupt {
		where := fmt.Sprintf("line %d", c.Line)
		if c.Trailing {
			where += " (final line — likely a crash mid-write)"
		}
		fmt.Fprintf(os.Stderr, "!! unreadable %s: %s\n", where, c.Reason)
	}
}

func cmdSessions() {
	cfg := mustLoad()
	sessions, err := eventlog.Sessions(cfg.DataDir)
	if err != nil {
		log.Fatal(err)
	}
	if len(sessions) == 0 {
		fmt.Println("no sessions yet")
		return
	}
	for _, s := range sessions {
		fmt.Println(s)
	}
}

// cmdMigrate imports an OpenClaw or Hermes install into gcrab's config + memory.
// It writes a fresh config from gcrab's safe defaults (never merging into an
// existing one), refuses to clobber an existing config.json without --force
// (and backs up the config it replaces when forced; an earlier memory import
// is moved aside, not deleted), and prints a
// full mapped/skipped/secrets report so the operator can trust it.
func cmdMigrate() {
	args := os.Args[2:]
	from := migrate.Auto
	dryRun, force := false, false
	history, includeResets := false, false
	var srcDir string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--from", "-from":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "migrate: --from needs a value (auto|openclaw|hermes)")
				os.Exit(2)
			}
			i++
			switch args[i] {
			case "auto":
				from = migrate.Auto
			case "openclaw":
				from = migrate.OpenClaw
			case "hermes":
				from = migrate.Hermes
			default:
				fmt.Fprintln(os.Stderr, "migrate: --from must be auto|openclaw|hermes, got", args[i])
				os.Exit(2)
			}
		case "--dry-run":
			dryRun = true
		case "--force":
			force = true
		case "--history":
			history = true
		case "--include-reset-archives":
			includeResets = true
		default:
			if strings.HasPrefix(args[i], "-") {
				fmt.Fprintln(os.Stderr, "migrate: unknown flag", args[i])
				os.Exit(2)
			}
			srcDir = args[i]
		}
	}
	if srcDir == "" {
		fmt.Fprintln(os.Stderr, "usage: gcrab migrate <dir> [--from auto|openclaw|hermes] [--dry-run] [--force] [--history [--include-reset-archives]]")
		os.Exit(2)
	}
	// A flag that silently does nothing reads as "done". Say so instead.
	if includeResets && !history {
		fmt.Fprintln(os.Stderr, "migrate: --include-reset-archives only applies with --history")
		os.Exit(2)
	}

	base := config.Default()
	cfg, mem, rep, err := migrate.Import(srcDir, from, base)
	if err != nil {
		fmt.Fprintln(os.Stderr, "migrate:", err)
		os.Exit(1)
	}

	// Report first — the operator sees exactly what did and didn't map.
	fmt.Printf("gcrab migrate — source %s (%s)\n", srcDir, rep.Detected)
	printList("mapped", rep.Mapped)
	printList("skipped (needs your attention)", rep.Skipped)
	printList("secrets (set these as environment variables)", rep.Secrets)

	if err := cfg.Validate(); err != nil {
		fmt.Fprintln(os.Stderr, "\nmigrate: imported config is invalid:", err)
		fmt.Fprintln(os.Stderr, "nothing was written; fix the source or import fewer fields.")
		os.Exit(1)
	}

	// An existing config is never overwritten without --force. With --history
	// and no --force, the config and memory are left exactly as they are and
	// only history is imported, into the data directory the EXISTING config
	// names: taking history later must not cost the operator their memory.
	cfgPath := config.Path()
	_, statErr := os.Stat(cfgPath)
	cfgExists := statErr == nil
	historyOnly := cfgExists && !force && history
	dataDir := cfg.DataDir
	if historyOnly {
		existing, err := config.Load()
		if err != nil {
			fmt.Fprintln(os.Stderr, "\nmigrate: reading the existing config:", err)
			os.Exit(1)
		}
		dataDir = existing.DataDir
	}

	if dryRun {
		if history {
			hrep, err := migrate.ImportHistory(srcDir, dataDir, migrate.HistoryOptions{
				IncludeResetArchives: includeResets, DryRun: true,
			})
			if err != nil {
				fmt.Fprintln(os.Stderr, "migrate: reading history:", err)
				os.Exit(1)
			}
			printHistoryReport(hrep, true)
		}
		fmt.Println("\n--dry-run: nothing written. Re-run without --dry-run to apply.")
		return
	}

	failed := false
	switch {
	case historyOnly:
		fmt.Printf("\n%s already exists — config and memory left untouched; importing history only (pass --force to rewrite them).\n", cfgPath)
	case cfgExists && !force:
		fmt.Fprintf(os.Stderr, "\nmigrate: %s already exists — re-run with --force to overwrite it (the old config is backed up first; imported memory replaces the earlier import, which is moved aside, and notes the agent wrote are kept), or with --history to import chat history only.\n", cfgPath)
		os.Exit(1)
	default:
		if cfgExists {
			bak, err := backupFile(cfgPath, time.Now())
			if err != nil {
				fmt.Fprintln(os.Stderr, "\nmigrate: backing up the existing config:", err)
				fmt.Fprintln(os.Stderr, "nothing was written.")
				os.Exit(1)
			}
			fmt.Printf("\nbacked up existing config → %s\n", bak)
		}
		if err := cfg.Save(); err != nil {
			fmt.Fprintln(os.Stderr, "\nmigrate: writing config:", err)
			os.Exit(1)
		}
		fmt.Printf("\nwrote %s\n", cfgPath)

		if mem != "" {
			ns := cfg.Agent.MemoryNamespace
			if ns == "" {
				ns = migrate.MemoryNamespace
			}
			store := memory.New(cfg.DataDir, cfg.Agent.MemoryMaxBytes)
			// Imported memory becomes note files, one or more per source
			// file, with no byte cap. This import replaces the earlier one:
			// notes from a source that is no longer there are moved aside,
			// and so is a legacy memory file an earlier migrate wrote. Both
			// are kept on disk and reported; neither is deleted. Notes the
			// agent wrote itself are not touched.
			res, err := store.SeedNotes(ns, mem)
			if err != nil {
				fmt.Fprintln(os.Stderr, "migrate: seeding memory:", err)
				if res.Written > 0 {
					fmt.Fprintf(os.Stderr, "migrate: %d note file(s) were put in place before the failure; no note from the earlier import was removed or moved aside.\n", res.Written)
				} else {
					fmt.Fprintln(os.Stderr, "migrate: no memory note was changed.")
				}
				failed = true
			} else {
				fmt.Printf("seeded memory → %d note file(s) from %d source(s) in %s\n", res.Written, res.Sources, store.NotesDir(ns))
				if res.Retired > 0 {
					fmt.Printf("moved %d note file(s) from an earlier import aside → %s\n  their source is not in this import (deleted, renamed, or imported from another directory); they are no longer recalled. Move them back to keep them.\n", res.Retired, res.AsideDir)
				}
				// Only after the notes are safely written.
				bak, err := store.RetireLegacyImport(ns)
				switch {
				case err != nil:
					fmt.Fprintln(os.Stderr, "migrate: moving the earlier single-file import aside failed, so it is STILL recalled alongside the new notes:", err)
					failed = true
				case bak != "":
					fmt.Printf("moved the earlier single-file import aside → %s (no longer recalled)\n", bak)
				}
			}
		}
	}

	// Chat history is opt-in. It is the slowest and largest part of an import,
	// it is the part gcrab can least faithfully represent (OpenClaw's parentId
	// tree versus gcrab's linear log), and nobody should discover thousands of
	// backfilled sessions because they ran a config import.
	if history {
		hrep, err := migrate.ImportHistory(srcDir, dataDir, migrate.HistoryOptions{
			IncludeResetArchives: includeResets,
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, "migrate: importing history:", err)
			failed = true
		}
		printHistoryReport(hrep, false)
		if hrep.Failed > 0 {
			failed = true
		}
	} else {
		fmt.Println("\nchat history was NOT imported (pass --history to take it).")
	}

	if failed {
		fmt.Fprintln(os.Stderr, "\nmigrate: finished with errors (see above).")
		os.Exit(1)
	}
	fmt.Println("\nnext: set any secrets listed above, then run `gcrab doctor`.")
}

// backupFile copies path to path.bak-<UTC timestamp> (mode 0600) and returns
// the copy's name. A file that does not exist, or is empty, needs no backup
// and returns "". It never overwrites an earlier backup.
func backupFile(path string, now time.Time) (string, error) {
	b, err := os.ReadFile(path) // #nosec G304 -- the operator's own config or memory file
	if os.IsNotExist(err) || (err == nil && len(b) == 0) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	bak := path + ".bak-" + now.UTC().Format("20060102T150405Z")
	for i := 1; ; i++ {
		f, err := os.OpenFile(bak, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- derived from the path above
		if os.IsExist(err) && i < 100 {
			bak = fmt.Sprintf("%s.bak-%s-%d", path, now.UTC().Format("20060102T150405Z"), i)
			continue
		}
		if err != nil {
			return "", err
		}
		if _, err := f.Write(b); err != nil {
			_ = f.Close()
			return "", err
		}
		return bak, f.Close()
	}
}

func printHistoryReport(hrep migrate.HistoryReport, dryRun bool) {
	verb, written := "imported", "written"
	if dryRun {
		verb, written = "would be imported", "would be written"
	}
	fmt.Printf("\nhistory: %d session file(s) found, %d session(s) %s, %d of %d record(s) %s\n",
		hrep.SessionFiles, hrep.Sessions, written, hrep.Imported, hrep.Records, verb)
	if hrep.Branches > 0 {
		fmt.Printf("  %d branch point(s) in the parentId tree; %d record(s) on discarded branches\n",
			hrep.Branches, hrep.BranchDropped)
	}
	if hrep.Orphans > 0 {
		fmt.Printf("  %d record(s) whose parent was not in the same file (kept, treated as roots)\n", hrep.Orphans)
	}
	if hrep.ResetArchives > 0 {
		fmt.Printf("  %d .reset. archive(s) found, %d included\n", hrep.ResetArchives, hrep.ResetImported)
	}
	if len(hrep.SkippedRecords) > 0 {
		fmt.Printf("  record types with no gcrab equivalent, not imported: %s\n", countList(hrep.SkippedRecords))
	}
	if len(hrep.Redactions) > 0 {
		fmt.Printf("  credential-shaped strings REDACTED from history (values not copied; rotate them): %s\n", countList(hrep.Redactions))
	}
	for _, n := range hrep.Notes {
		fmt.Printf("  • %s\n", n)
	}
	if !dryRun {
		fmt.Println("  imported events are marked imported=true; a backfilled hash chain attests to the import, not to the original conversation.")
	}
}

// countList renders a count-by-kind map as "kind x2, other x1", sorted.
func countList(m map[string]int) string {
	kinds := make([]string, 0, len(m))
	for k, n := range m {
		kinds = append(kinds, fmt.Sprintf("%s x%d", k, n))
	}
	sort.Strings(kinds)
	return strings.Join(kinds, ", ")
}

func printList(title string, items []string) {
	if len(items) == 0 {
		return
	}
	fmt.Printf("\n%s:\n", title)
	for _, it := range items {
		fmt.Printf("  • %s\n", it)
	}
}

// cmdVerify checks the event-log hash chain. "Append-only" is a property of how
// gcrab writes; tamper-evidence is a property you can CHECK — this is the
// command that turns "state you can audit" into "state you can prove".
func cmdVerify() {
	cfg := mustLoad()
	sessions := os.Args[2:]
	if len(sessions) == 0 {
		all, err := eventlog.Sessions(cfg.DataDir)
		if err != nil {
			fmt.Fprintln(os.Stderr, "verify:", err)
			os.Exit(1)
		}
		sessions = all
	}
	if len(sessions) == 0 {
		fmt.Println("no session logs yet.")
		return
	}
	bad := false
	for _, s := range sessions {
		st, err := eventlog.VerifyChain(cfg.DataDir, s)
		if err != nil {
			fmt.Printf(" ✘ %-28s %v\n", s, err)
			bad = true
			continue
		}
		switch {
		case !st.Intact():
			fmt.Printf(" ✘ %-28s TAMPERED: %s\n", s, st.Detail)
			bad = true
		case st.Chained == 0:
			fmt.Printf(" ⚠ %-28s %d records, unchained (written before hash chaining; not verifiable)\n", s, st.Records)
		default:
			fmt.Printf(" ✔ %-28s %d records, chain intact\n", s, st.Records)
		}
	}
	if bad {
		fmt.Println("\ngcrab verify: FAILURES above — the log no longer matches what gcrab wrote.")
		os.Exit(1)
	}
	fmt.Println("\ngcrab verify: all checked logs are consistent.")
}

func cmdBudget() {
	cfg := mustLoad()
	led := newLedger(cfg)
	tok, usd, priced, lim := led.Status()

	cap0 := func(v float64) string {
		if v <= 0 {
			return "off"
		}
		return fmt.Sprintf("$%.2f", v)
	}
	tcap := func(v int) string {
		if v <= 0 {
			return "off"
		}
		return fmt.Sprintf("%d", v)
	}

	fmt.Printf("gcrab budget — today (UTC)\n")
	fmt.Printf("  spent        %d tokens", tok)
	if priced {
		fmt.Printf(", $%.4f", usd)
	} else {
		fmt.Printf("   (no price known for %q — set limits.input/output_usd_per_mtok for $ tracking)", modelName(cfg))
	}
	fmt.Println()
	fmt.Printf("  daily cap    tokens=%s  dollars=%s\n", tcap(lim.DailyTokens), cap0(lim.DailyUSD))
	fmt.Printf("  session cap  tokens=%s  dollars=%s\n", tcap(lim.SessionTokens), cap0(lim.SessionUSD))
	if policy.New(cfg.Policy).WebMode() != "deny" && cfg.Web.Search.Provider != "" {
		fmt.Printf("  web search   %d today, cap=%s, $%.4f each (counted in the dollar total)\n",
			led.Searches(), tcap(cfg.Web.Search.DailySearches), cfg.Web.Search.SearchUSD())
	}
	if lim.DailyUSD <= 0 && lim.DailyTokens <= 0 {
		fmt.Println("\n  no cap set. gcrab won't stop on spend until you set limits.daily_usd")
		fmt.Println("  (or limits.daily_tokens) in " + config.Path() + ".")
	}
}
