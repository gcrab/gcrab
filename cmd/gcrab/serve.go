package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/gcrab/gcrab/harness"
	"github.com/gcrab/gcrab/internal/config"
	"github.com/gcrab/gcrab/internal/provider"
	"github.com/gcrab/gcrab/internal/service"
)

// cmdServe runs `gcrab serve`: the loop behind a local JSON API, for programs
// that are not written in Go. The caller supplies the tools per request; none
// of gcrab's own tools (exec, files, web, MCP) is offered in this mode.
func cmdServe() {
	cfg := mustLoad()
	if h := credHint(cfg); h != "" {
		fmt.Fprintln(os.Stderr, "gcrab: "+h)
		os.Exit(1)
	}
	agent, err := serveAgent(cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "gcrab serve:", err)
		os.Exit(1)
	}
	srv, err := service.New(agent, cfg.Service, modelName(cfg), version)
	if err != nil {
		fmt.Fprintln(os.Stderr, "gcrab serve:", err)
		os.Exit(1)
	}
	ln, err := srv.Listen()
	if err != nil {
		fmt.Fprintln(os.Stderr, "gcrab serve:", err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log.Printf("gcrab %s serving on %s (provider=%s)", version, cfg.Service.Listen, cfg.Provider)
	if err := srv.Serve(ctx, ln); err != nil && ctx.Err() == nil {
		log.Fatal(err)
	}
	log.Println("gcrab serve stopped.")
}

func serveAgent(cfg config.Config) (*harness.Agent, error) {
	var prov provider.Provider
	switch cfg.Provider {
	case "openai-compat":
		prov = provider.NewOpenAICompat(cfg.OpenAI)
	default:
		prov = provider.NewAnthropic(cfg.Anthropic)
	}
	lim := harness.Limits{
		DailyUSD:         cfg.Limits.DailyUSD,
		DailyTokens:      cfg.Limits.DailyTokens,
		SessionUSD:       cfg.Limits.SessionUSD,
		SessionTokens:    cfg.Limits.SessionTokens,
		InputUSDPerMTok:  cfg.Limits.InputUSDPerMTok,
		OutputUSDPerMTok: cfg.Limits.OutputUSDPerMTok,
	}
	return harness.New(harness.Options{
		DataDir:             cfg.DataDir,
		Provider:            prov,
		Model:               modelName(cfg),
		SystemPrompt:        cfg.Agent.SystemPrompt,
		ContextBudgetTokens: cfg.Agent.ContextBudgetTokens,
		MaxOutputTokens:     cfg.Agent.MaxOutputTokens,
		MaxToolTurns:        cfg.Agent.MaxToolTurns,
		MemoryMaxBytes:      cfg.Agent.MemoryMaxBytes,
		MemoryMode:          "deny",
		Limits:              lim,
		Routes:              service.Routes(cfg.Service),
		ValueRouting:        service.Value(cfg.Service),
	})
}
