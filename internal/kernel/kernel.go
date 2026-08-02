// Package kernel is gcrab's deterministic agent loop.
//
// One user message → context compile (budgeted) → provider call → zero or
// more tool rounds (each policy-checked) → one assistant reply. Every step is
// an event-log entry. Linear history, no hidden state, fully replayable.
package kernel

import (
	"context"
	"fmt"

	"github.com/gcrab/gcrab/internal/config"
	"github.com/gcrab/gcrab/internal/ctxbudget"
	"github.com/gcrab/gcrab/internal/eventlog"
	"github.com/gcrab/gcrab/internal/memory"
	"github.com/gcrab/gcrab/internal/provider"
	"github.com/gcrab/gcrab/internal/tools"
)

type Kernel struct {
	cfg   config.Config
	prov  provider.Provider
	tools *tools.Registry
	mem   *memory.Store
}

func New(cfg config.Config, prov provider.Provider, reg *tools.Registry, mem *memory.Store) *Kernel {
	return &Kernel{cfg: cfg, prov: prov, tools: reg, mem: mem}
}

// Handle processes one user message in a session and returns the reply text.
func (k *Kernel) Handle(ctx context.Context, session, userText string) (string, error) {
	log, err := eventlog.Open(k.cfg.DataDir, session)
	if err != nil {
		return "", err
	}
	defer log.Close()

	_ = log.Append(eventlog.UserMessage, userText, nil)

	// Derive history from the event log (single source of truth), then compile
	// within the hard token budget.
	events, err := eventlog.Read(k.cfg.DataDir, session)
	if err != nil {
		return "", err
	}
	history := eventlog.History(events)
	compiled := ctxbudget.Compile(k.cfg.Agent.SystemPrompt, k.mem.Read(), history, k.cfg.Agent.ContextBudgetTokens)
	_ = log.Append(eventlog.ContextAssembled, "", map[string]any{
		"tokens": compiled.TokensUsed, "budget": compiled.Budget, "dropped_turns": compiled.DroppedTurns,
	})

	// Build provider messages from compiled turns.
	msgs := make([]provider.Message, 0, len(compiled.Turns))
	for _, t := range compiled.Turns {
		msgs = append(msgs, provider.Message{Role: t.Role, Text: t.Text})
	}

	defs := k.tools.Defs()
	var finalText string
	for turn := 0; ; turn++ {
		if turn >= k.cfg.Agent.MaxToolTurns {
			_ = log.Append(eventlog.Error, "max tool turns reached", nil)
			finalText += "\n[stopped: reached max tool turns]"
			break
		}

		_ = log.Append(eventlog.ProviderRequest, "", map[string]any{"provider": k.prov.Name(), "messages": len(msgs)})
		resp, err := k.prov.Chat(ctx, compiled.System, msgs, defs, k.cfg.Agent.MaxOutputTokens)
		if err != nil {
			_ = log.Append(eventlog.Error, err.Error(), nil)
			return "", err
		}
		_ = log.Append(eventlog.ProviderResponse, resp.Text, map[string]any{
			"stop_reason": resp.StopReason, "input_tokens": resp.InputTokens, "output_tokens": resp.OutputTokens, "tool_uses": len(resp.ToolUses),
		})

		if resp.Text != "" {
			if finalText != "" {
				finalText += "\n"
			}
			finalText += resp.Text
		}
		if len(resp.ToolUses) == 0 {
			break
		}

		// Assistant turn carrying the tool calls.
		msgs = append(msgs, provider.Message{Role: "assistant", Text: resp.Text, ToolUses: resp.ToolUses})

		// Execute each tool call through the registry (policy inside).
		var outcomes []provider.ToolOutcome
		for _, tu := range resp.ToolUses {
			_ = log.Append(eventlog.ToolCall, fmt.Sprintf("%v", tu.Input), map[string]any{"tool": tu.Name, "id": tu.ID})
			res := k.tools.Run(ctx, tu.Name, tu.Input)
			status := "ok"
			if res.IsError {
				status = "error"
			}
			meta := map[string]any{"tool": tu.Name, "status": status}
			for mk, mv := range res.Meta {
				meta[mk] = mv
			}
			if d, ok := res.Meta["decision"]; ok {
				_ = log.Append(eventlog.PolicyDecision, tu.Name, map[string]any{"decision": d, "reason": res.Meta["reason"]})
			}
			_ = log.Append(eventlog.ToolResult, res.Content, meta)
			outcomes = append(outcomes, provider.ToolOutcome{ID: tu.ID, Content: res.Content, IsError: res.IsError})
		}
		msgs = append(msgs, provider.Message{Role: "user", ToolOutcomes: outcomes})
	}

	_ = log.Append(eventlog.AssistantMessage, finalText, nil)
	return finalText, nil
}
