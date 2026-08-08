// Package kernel is gcrab's deterministic agent loop.
//
// One user message → context compile (budgeted) → provider call → zero or
// more tool rounds (each policy-checked, each RE-budgeted) → one assistant
// reply. Every step is an event-log entry. Linear history, no hidden state,
// fully replayable.
package kernel

import (
	"context"
	"fmt"
	"log"
	"sync"

	"github.com/gcrab/gcrab/internal/config"
	"github.com/gcrab/gcrab/internal/ctxbudget"
	"github.com/gcrab/gcrab/internal/eventlog"
	"github.com/gcrab/gcrab/internal/memory"
	"github.com/gcrab/gcrab/internal/policy"
	"github.com/gcrab/gcrab/internal/provider"
	"github.com/gcrab/gcrab/internal/tools"
)

type Kernel struct {
	cfg   config.Config
	prov  provider.Provider
	tools *tools.Registry
	mem   *memory.Store

	// One in-flight turn per session. Concurrent messages in the same chat
	// otherwise interleave their event-log writes and each re-derives history
	// from a log the other is still mutating, producing a transcript whose
	// order never happened.
	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

func New(cfg config.Config, prov provider.Provider, reg *tools.Registry, mem *memory.Store) *Kernel {
	return &Kernel{cfg: cfg, prov: prov, tools: reg, mem: mem, locks: map[string]*sync.Mutex{}}
}

func (k *Kernel) sessionLock(session string) *sync.Mutex {
	k.mu.Lock()
	defer k.mu.Unlock()
	if l, ok := k.locks[session]; ok {
		return l
	}
	l := &sync.Mutex{}
	k.locks[session] = l
	return l
}

// Handle processes one user message using the registry's default approver.
func (k *Kernel) Handle(ctx context.Context, session, userText string) (string, error) {
	return k.HandleWithApprover(ctx, session, userText, nil)
}

// HandleWithApprover processes one user message with a turn-scoped approver, so
// a multi-conversation channel can bind approval to the exact chat that asked.
func (k *Kernel) HandleWithApprover(ctx context.Context, session, userText string, ap policy.Approver) (string, error) {
	sl := k.sessionLock(session)
	sl.Lock()
	defer sl.Unlock()

	elog, err := eventlog.Open(k.cfg.DataDir, session)
	if err != nil {
		return "", err
	}
	defer elog.Close()

	// The event log is the audit trail AND the source of history. A failed
	// write is fatal to both guarantees, so it aborts the turn rather than
	// being discarded.
	if err := elog.Append(eventlog.UserMessage, userText, nil); err != nil {
		return "", err
	}

	events, err := eventlog.Read(k.cfg.DataDir, session)
	if err != nil {
		return "", err
	}
	history := eventlog.History(events)
	compiled := ctxbudget.Compile(k.cfg.Agent.SystemPrompt, k.mem.Read(), history, k.cfg.Agent.ContextBudgetTokens)
	if err := elog.Append(eventlog.ContextAssembled, "", map[string]any{
		"tokens": compiled.TokensUsed, "budget": compiled.Budget, "dropped_turns": compiled.DroppedTurns,
	}); err != nil {
		return "", err
	}
	// Trims are logged, never silent — including memory exclusion and
	// latest-message truncation, which previously produced no event at all.
	logTrims(elog, compiled.Trims)

	msgs := make([]provider.Message, 0, len(compiled.Turns))
	for _, t := range compiled.Turns {
		msgs = append(msgs, provider.Message{Role: t.Role, Text: t.Text})
	}

	defs := k.tools.Defs()
	var finalText string
	for turn := 0; ; turn++ {
		if turn >= k.cfg.Agent.MaxToolTurns {
			_ = elog.Append(eventlog.Error, "max tool turns reached", nil)
			finalText += "\n[stopped: reached max tool turns]"
			break
		}

		// HARD BUDGET, EVERY CALL. Compile bounds the first request; without
		// this the tool loop grew the prompt without limit (measured 1.8x over
		// an 8K budget after 8 rounds, and linear in max_tool_turns).
		fitted, used, trims := ctxbudget.FitMessages(compiled.System, msgs, k.cfg.Agent.ContextBudgetTokens)
		logTrims(elog, trims)

		// Backstop: the ceiling is a guarantee, so trust nothing. If the
		// compiler could not get the prompt under budget (a pathological turn),
		// stop rather than send an over-budget request. This makes any future
		// "some component wasn't trimmed" gap a safe failure, not a breach.
		if used > k.cfg.Agent.ContextBudgetTokens {
			_ = elog.Append(eventlog.Error, "context budget exceeded after compaction; stopping turn", map[string]any{
				"tokens": used, "budget": k.cfg.Agent.ContextBudgetTokens,
			})
			finalText += "\n[stopped: could not fit the conversation within the context budget]"
			break
		}

		if err := elog.Append(eventlog.ProviderRequest, "", map[string]any{
			"provider": k.prov.Name(), "messages": len(fitted), "tokens": used, "budget": k.cfg.Agent.ContextBudgetTokens, "turn": turn,
		}); err != nil {
			return "", err
		}

		resp, err := k.prov.Chat(ctx, compiled.System, fitted, defs, k.cfg.Agent.MaxOutputTokens)
		if err != nil {
			_ = elog.Append(eventlog.Error, err.Error(), nil)
			return "", err
		}
		msgs = fitted

		if err := elog.Append(eventlog.ProviderResponse, resp.Text, map[string]any{
			"stop_reason": resp.StopReason, "input_tokens": resp.InputTokens,
			"output_tokens": resp.OutputTokens, "tool_uses": len(resp.ToolUses),
		}); err != nil {
			return "", err
		}

		if resp.Text != "" {
			if finalText != "" {
				finalText += "\n"
			}
			finalText += resp.Text
		}
		if len(resp.ToolUses) == 0 {
			break
		}

		msgs = append(msgs, provider.Message{Role: "assistant", Text: resp.Text, ToolUses: resp.ToolUses})

		var outcomes []provider.ToolOutcome
		for _, tu := range resp.ToolUses {
			if err := elog.Append(eventlog.ToolCall, fmt.Sprintf("%v", tu.Input),
				map[string]any{"tool": tu.Name, "id": tu.ID}); err != nil {
				return "", err
			}
			res := k.tools.RunWith(ctx, tu.Name, tu.Input, ap)
			status := "ok"
			if res.IsError {
				status = "error"
			}
			meta := map[string]any{"tool": tu.Name, "status": status, "id": tu.ID}
			for mk, mv := range res.Meta {
				meta[mk] = mv
			}
			// Policy decisions carry the tool-call id so a replay can tie an
			// approval to the exact command it authorised.
			if d, ok := res.Meta["decision"]; ok {
				if err := elog.Append(eventlog.PolicyDecision, tu.Name, map[string]any{
					"decision": d, "reason": res.Meta["reason"], "id": tu.ID,
				}); err != nil {
					return "", err
				}
			}
			if err := elog.Append(eventlog.ToolResult, res.Content, meta); err != nil {
				return "", err
			}
			outcomes = append(outcomes, provider.ToolOutcome{ID: tu.ID, Content: res.Content, IsError: res.IsError})
		}
		msgs = append(msgs, provider.Message{Role: "user", ToolOutcomes: outcomes})
	}

	if err := elog.Append(eventlog.AssistantMessage, finalText, nil); err != nil {
		return "", err
	}
	return finalText, nil
}

func logTrims(elog *eventlog.Log, trims []ctxbudget.Trim) {
	for _, t := range trims {
		if err := elog.Append(eventlog.ContextTrim, t.Detail,
			map[string]any{"what": t.What, "tokens_reclaimed": t.Tokens}); err != nil {
			log.Printf("gcrab: failed to log context trim: %v", err)
		}
	}
}
