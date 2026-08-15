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
//	gcrab version   print version
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/gcrab/gcrab/internal/budget"
	"github.com/gcrab/gcrab/internal/channel"
	"github.com/gcrab/gcrab/internal/config"
	"github.com/gcrab/gcrab/internal/doctor"
	"github.com/gcrab/gcrab/internal/eventlog"
	"github.com/gcrab/gcrab/internal/kernel"
	"github.com/gcrab/gcrab/internal/memory"
	"github.com/gcrab/gcrab/internal/policy"
	"github.com/gcrab/gcrab/internal/provider"
	"github.com/gcrab/gcrab/internal/tools"
)

// version is the compiled-in fallback; release builds override it via
// -X main.version=$(git describe) from the Makefile.
var version = "0.1.3"

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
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
	case "version":
		fmt.Println("gcrab", version)
	default:
		usage()
		os.Exit(2)
	}
}

// banner is the little bracket-claw crab shown on the help screen. Kept small
// and off the hot paths (never printed by chat/run) — boring is the feature.
const banner = `   [¬     ¬]
    \(o o)/
    /|___|\
   ^ ^   ^ ^`

func usage() {
	fmt.Fprintln(os.Stderr, banner)
	fmt.Fprintln(os.Stderr, `
gcrab — a small, safe, replayable self-hosted agent

usage: gcrab <command>

  init      write starter config to ~/.gcrab/config.json (chmod 600)
  doctor    diagnose config, credentials, connectivity, memory pressure
  chat      interactive CLI session
  run       start channel daemons (Telegram) — use under systemd
  replay    print linear event history: gcrab replay <session>
  sessions  list known sessions
  budget    show today's spend and the configured caps
  version   print version`)
}

func mustLoad() config.Config {
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, "config error:", err)
		fmt.Fprintln(os.Stderr, "run `gcrab doctor` for details, or `gcrab init` to create a starter config.")
		os.Exit(1)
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
	pol := policy.New(cfg.Policy)
	reg := tools.NewRegistry(cfg.Agent, pol, approver, mem)
	led := newLedger(cfg)
	// A dollar cap can only be enforced if a price is known for the model.
	if cfg.Limits.DailyUSD > 0 && !led.Priced() {
		log.Printf("gcrab: limits.daily_usd is set but no price is known for %q — the DOLLAR cap is inert. "+
			"Set limits.input_usd_per_mtok / output_usd_per_mtok, or use limits.daily_tokens.", modelName(cfg))
	}
	return kernel.New(cfg, prov, reg, mem, led)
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
	// The CLI is both REPL and approver; wire the approver first, then give it
	// the kernel, avoiding a struct copy of a type holding live state.
	cli := &channel.CLI{}
	k := buildKernel(cfg, cli)
	cli.Attach(k)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := cli.Run(ctx); err != nil && ctx.Err() == nil {
		log.Fatal(err)
	}
}

func cmdRun() {
	cfg := mustLoad()
	if !cfg.Telegram.Enabled {
		fmt.Fprintln(os.Stderr, "no channels enabled: set telegram.enabled=true in", config.Path())
		os.Exit(1)
	}
	// Telegram supplies a per-chat approver at call time, so the kernel needs
	// no global one. This also removes the old init dance (*tg = *New(...)),
	// which copied a struct containing a live mutex and map.
	k := buildKernel(cfg, nil)
	tg := channel.NewTelegram(cfg.Telegram, k)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log.Printf("gcrab %s starting (provider=%s)", version, cfg.Provider)
	// Run blocks until ctx is cancelled and waits for in-flight handlers, so a
	// SIGTERM during an approved exec still gets its result written to the log.
	if err := tg.Run(ctx); err != nil && ctx.Err() == nil {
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

func cmdBudget() {
	cfg := mustLoad()
	tok, usd, priced, lim := newLedger(cfg).Status()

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
	if lim.DailyUSD <= 0 && lim.DailyTokens <= 0 {
		fmt.Println("\n  no cap set. gcrab won't stop on spend until you set limits.daily_usd")
		fmt.Println("  (or limits.daily_tokens) in " + config.Path() + ".")
	}
}
