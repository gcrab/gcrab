// Package kernel is gcrab's deterministic agent loop.
//
// One user message → context compile (budgeted) → provider call → zero or
// more tool rounds (each policy-checked, each RE-budgeted) → one assistant
// reply. Every step is an event-log entry. Linear history, no hidden state,
// fully replayable.
package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"

	"github.com/gcrab/gcrab/internal/budget"
	"github.com/gcrab/gcrab/internal/config"
	"github.com/gcrab/gcrab/internal/ctxbudget"
	"github.com/gcrab/gcrab/internal/eventlog"
	"github.com/gcrab/gcrab/internal/memory"
	"github.com/gcrab/gcrab/internal/policy"
	"github.com/gcrab/gcrab/internal/provider"
	"github.com/gcrab/gcrab/internal/tools"
)

// ToolRunner is what the loop needs from a tool set: the definitions to send
// the model and a way to run one call. *tools.Registry satisfies it; embedders
// (the public harness package) supply their own allowlisted set.
type ToolRunner interface {
	Defs() []provider.ToolDef
	RunWith(ctx context.Context, name string, input map[string]any, ap policy.Approver, memNS string) tools.Result
}

type Kernel struct {
	cfg    config.Config
	prov   provider.Provider
	tools  ToolRunner
	mem    *memory.Store
	ledger *budget.Ledger

	// One in-flight turn per session. Concurrent messages in the same chat
	// otherwise interleave their event-log writes and each re-derives history
	// from a log the other is still mutating, producing a transcript whose
	// order never happened.
	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

func New(cfg config.Config, prov provider.Provider, reg ToolRunner, mem *memory.Store, ledger *budget.Ledger) *Kernel {
	return &Kernel{cfg: cfg, prov: prov, tools: reg, mem: mem, ledger: ledger, locks: map[string]*sync.Mutex{}}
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

	topts := turnOptionsFrom(ctx)
	report := topts.Report
	if report == nil {
		report = &TurnReport{}
	}
	maxOut := k.cfg.Agent.MaxOutputTokens
	if topts.MaxOutputTokens > 0 {
		maxOut = topts.MaxOutputTokens
	}
	maxTurns := k.cfg.Agent.MaxToolTurns
	if topts.MaxToolTurns > 0 && topts.MaxToolTurns < maxTurns {
		maxTurns = topts.MaxToolTurns
	}
	callModel := topts.Call.Model // "" = the configured model
	callCtx := provider.WithCallOptions(ctx, topts.Call)

	elog, err := eventlog.Open(k.cfg.DataDir, session)
	if err != nil {
		return "", err
	}
	defer elog.Close()

	// The event log is the audit trail AND the source of history. A failed
	// write is fatal to both guarantees, so it aborts the turn rather than
	// being discarded.
	if err := elog.Append(eventlog.UserMessage, userText, imageMeta(topts.Images)); err != nil {
		return "", err
	}

	events, err := eventlog.Read(k.cfg.DataDir, session)
	if err != nil {
		return "", err
	}
	// Memory is isolated per namespace so two conversations don't cross-
	// contaminate. Default namespace is the session (each Telegram chat is
	// separate); an explicit agent.memory_namespace shares one across sessions.
	memNS := k.cfg.Agent.MemoryNamespace
	if memNS == "" {
		memNS = session
	}
	history := eventlog.History(events)
	// Memory is RETRIEVED against what was actually said, not injected whole.
	// agent.memory_max_bytes is the per-turn recall budget: the corpus on disk
	// is unbounded, and only the notes relevant to this message come in.
	recalled, notesUsed := k.mem.Recall(memNS, userText, k.cfg.Agent.MemoryMaxBytes)
	system := k.cfg.Agent.SystemPrompt
	if topts.System != "" {
		system = topts.System
	}
	compiled := ctxbudget.Compile(system, recalled, history, k.cfg.Agent.ContextBudgetTokens)
	// Which notes entered the prompt is logged. Retrieval that cannot be
	// audited is worse than no retrieval: when an agent behaves oddly, the
	// first question is what it was reading.
	//
	// Like every other record, a failed write aborts the turn: the model must
	// not be handed memory the log does not account for.
	if len(notesUsed) > 0 {
		if err := elog.Append(eventlog.ContextAssembled, "memory recalled", map[string]any{
			"memory_notes": notesUsed, "memory_bytes": len(recalled), "memory_namespace": memNS,
		}); err != nil {
			return "", err
		}
	}
	if err := elog.Append(eventlog.ContextAssembled, "", map[string]any{
		"tokens": compiled.TokensUsed, "budget": compiled.Budget, "dropped_turns": compiled.DroppedTurns,
	}); err != nil {
		return "", err
	}
	// Trims are logged, never silent — including memory exclusion and
	// latest-message truncation, which previously produced no event at all.
	logTrims(elog, compiled.Trims)

	// Normalize the history-derived turns into a provider-safe sequence: the
	// Anthropic Messages API (the default backend) requires the first message to
	// be a user turn and rejects two consecutive same-role turns. Newest-first
	// budget trimming can leave a leading assistant turn (B4), and a prior turn
	// that failed before recording a reply can leave two consecutive user turns
	// (B5); both would 400. Drop leading assistant turns and coalesce
	// consecutive same-role turns.
	msgs := make([]provider.Message, 0, len(compiled.Turns))
	for _, t := range compiled.Turns {
		if len(msgs) == 0 && t.Role != "user" {
			continue // must start with a user turn
		}
		if n := len(msgs); n > 0 && msgs[n-1].Role == t.Role {
			msgs[n-1].Text = strings.TrimSpace(msgs[n-1].Text + "\n" + t.Text)
			continue
		}
		msgs = append(msgs, provider.Message{Role: t.Role, Text: t.Text})
	}
	// Pictures belong to this turn's message, the last user turn. They are
	// never in the log, so a later turn does not resend them.
	if n := len(msgs); n > 0 && len(topts.Images) > 0 && msgs[n-1].Role == "user" {
		msgs[n-1].Images = topts.Images
	}

	toolset := k.tools
	if topts.Tools != nil {
		toolset = topts.Tools
	}
	defs := toolset.Defs()
	// Tool schemas are sent on EVERY call but were counted in neither the
	// context budget nor the spend estimate, so both under-reported by a fixed
	// amount per call. (This is the same fixed-overhead blind spot that makes
	// tool-heavy agents expensive — gcrab only ships four tools, but the honest
	// number is the one that includes them.)
	defsTokens := ctxbudget.EstimateTokens(summarizeDefs(defs))
	var finalText string
	var msgIn, msgOut int // token usage accumulated across this message's turns
	// tainted flips, once, when a tool result marked Untrusted (web content)
	// enters this message's tool loop. From then on every tool call in the
	// loop runs under tools.WithTaint, which holds exec and remember to "ask".
	// It is kernel state, set from the tool's own result: nothing the model
	// writes can clear it.
	tainted := false
	for turn := 0; ; turn++ {
		if turn >= maxTurns {
			_ = elog.Append(eventlog.Error, "max tool turns reached", nil)
			finalText += "\n[stopped: reached max tool turns]"
			break
		}

		// HARD BUDGET, EVERY CALL. Compile bounds the first request; without
		// this the tool loop grew the prompt without limit (measured 1.8x over
		// an 8K budget after 8 rounds, and linear in max_tool_turns).
		fitted, msgTokens, trims := ctxbudget.FitMessages(compiled.System, msgs, k.cfg.Agent.ContextBudgetTokens)
		logTrims(elog, trims)
		// What actually goes on the wire = messages + tool schemas.
		used := msgTokens + defsTokens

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

		// HARD SPEND CAP, FAIL-CLOSED. Before making the call, ask the ledger
		// whether this call's estimated usage would push the day's (or session's)
		// spend past a configured ceiling. If so, stop BEFORE the call — the cap
		// is a brake, not a gauge. This is the market's #1 unmet ask.
		if k.ledger != nil {
			if ok, reason := k.ledger.AllowModel(session, callModel, used, maxOut); !ok {
				_ = elog.Append(eventlog.Error, "spend cap reached: "+reason, nil)
				finalText += "\n[stopped: " + reason + " — raise the cap in config or wait for the daily reset]"
				report.Stopped = reason
				break
			}
		}
		// The caller's cap on this one turn, checked the same way.
		if reason := turnCapReason(k.ledger, topts, report, callModel, used, maxOut); reason != "" {
			_ = elog.Append(eventlog.Error, "turn cap reached: "+reason, nil)
			finalText += "\n[stopped: " + reason + "]"
			report.Stopped = reason
			break
		}

		if err := elog.Append(eventlog.ProviderRequest, "", map[string]any{
			"provider": k.prov.Name(), "model": callModel, "messages": len(fitted), "tokens": used, "budget": k.cfg.Agent.ContextBudgetTokens, "turn": turn,
		}); err != nil {
			return "", err
		}

		resp, err := k.prov.Chat(callCtx, compiled.System, fitted, defs, maxOut)
		var ee *provider.EarlierError
		if errors.As(err, &ee) {
			k.recordEarlier(session, ee.Earlier, report)
		} else if err == nil {
			k.recordEarlier(session, resp.Earlier, report)
		}
		if err != nil {
			_ = elog.Append(eventlog.Error, err.Error(), nil)
			// Close the turn in the log with an assistant marker. Without this
			// the user message is orphaned, and the next turn derives two
			// consecutive user turns — which the Anthropic backend rejects,
			// bricking the session on a single transient provider error (B5).
			_ = elog.Append(eventlog.AssistantMessage, "[turn did not complete: "+err.Error()+"]", nil)
			return "", err
		}
		msgs = fitted

		if err := elog.Append(eventlog.ProviderResponse, resp.Text, map[string]any{
			"stop_reason": resp.StopReason, "input_tokens": resp.InputTokens,
			"output_tokens": resp.OutputTokens, "tool_uses": len(resp.ToolUses),
			"cache_read_tokens": resp.CacheReadTokens, "cache_write_tokens": resp.CacheWriteTokens,
			"model": resp.Model,
		}); err != nil {
			return "", err
		}

		// Record actual spend for this call. Local servers sometimes report no
		// usage; fall back to the estimate so the meter and cap still work.
		callIn, callOut := resp.InputTokens, resp.OutputTokens
		if callIn == 0 && callOut == 0 && resp.CacheReadTokens == 0 && resp.CacheWriteTokens == 0 {
			callIn, callOut = used, ctxbudget.EstimateTokens(resp.Text)
		}
		msgIn += callIn + resp.CacheReadTokens + resp.CacheWriteTokens
		msgOut += callOut
		answered := resp.Model
		if answered == "" {
			answered = callModel
		}
		usage := budget.Usage{Model: answered, Input: callIn, Output: callOut,
			CacheRead: resp.CacheReadTokens, CacheWrite: resp.CacheWriteTokens}
		if k.ledger != nil {
			k.ledger.RecordUsage(session, usage)
			report.USD += k.ledger.CostOf(usage)
		}
		report.Calls++
		report.Input += callIn
		report.Output += callOut
		report.CacheRead += resp.CacheReadTokens
		report.CacheWrite += resp.CacheWriteTokens
		report.StopReason = resp.StopReason
		if answered != "" && (len(report.Models) == 0 || report.Models[len(report.Models)-1] != answered) {
			report.Models = append(report.Models, answered)
		}

		// Reconcile estimate vs actual. The cap is pre-checked against an
		// ESTIMATE, so a provider that returns far more than we predicted can
		// overshoot inside a single call — the spend is already made and cannot
		// be un-made. Two things keep that honest: the ledger records the ACTUAL
		// (so every later call is checked against truth, and the cap still
		// halts), and a material overshoot is written to the audit trail instead
		// of disappearing. Never claim gcrab "cannot overshoot" — claim it
		// cannot KEEP overshooting.
		if est := used + maxOut; est > 0 && usage.Tokens() > 2*est {
			_ = elog.Append(eventlog.Error, "budget estimate overshoot: provider usage far exceeded the pre-call estimate", map[string]any{
				"estimated_tokens": est,
				"actual_tokens":    usage.Tokens(),
				"overshoot_ratio":  float64(usage.Tokens()) / float64(est),
			})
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
		// A refused reply, one that did not meet its JSON schema, or one cut
		// off by max_tokens may still carry tool calls. None of them runs.
		if blocksTools(resp.StopReason) {
			_ = elog.Append(eventlog.Error, "tool calls not run: reply stopped with "+resp.StopReason, nil)
			report.Stopped = "reply stopped with " + resp.StopReason
			break
		}

		msgs = append(msgs, provider.Message{Role: "assistant", Text: resp.Text, ToolUses: resp.ToolUses, Raw: resp.Raw})

		var outcomes []provider.ToolOutcome
		for _, tu := range resp.ToolUses {
			// Log a readable one-line summary (e.g. the exec command, or the
			// file path) rather than a raw Go map dump, so `gcrab replay` shows
			// what actually happened.
			if err := elog.Append(eventlog.ToolCall, summarizeToolInput(tu.Name, tu.Input),
				map[string]any{"tool": tu.Name, "id": tu.ID}); err != nil {
				return "", err
			}
			runCtx := ctx
			if tainted {
				runCtx = tools.WithTaint(ctx)
			}
			res := toolset.RunWith(runCtx, tu.Name, tu.Input, ap, memNS)
			status := "ok"
			if res.IsError {
				status = "error"
			}
			meta := map[string]any{"tool": tu.Name, "status": status, "id": tu.ID}
			for mk, mv := range res.Meta {
				meta[mk] = mv
			}
			if res.Untrusted {
				// Recorded on the result itself, so a replay shows exactly
				// which result tainted the turn.
				meta["untrusted"] = true
				tainted = true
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

	// Log the clean reply as history (no meter — it must not pollute future
	// context), then append the meter only to what the operator sees.
	if err := elog.Append(eventlog.AssistantMessage, finalText, nil); err != nil {
		return "", err
	}
	reply := finalText
	if k.ledger != nil {
		if m := k.ledger.Meter(session, msgIn, msgOut); m != "" {
			reply += "\n" + m
		}
	}
	return reply, nil
}

// summarizeDefs renders the tool schemas the way they are sent to the provider,
// so their token cost can be estimated and charged to the budget rather than
// silently omitted from it.
func summarizeDefs(defs []provider.ToolDef) string {
	b, err := json.Marshal(defs)
	if err != nil {
		return ""
	}
	return string(b)
}

// summarizeToolInput renders a tool call as one readable line for the event log
// and replay: the command for exec, the path for file tools, the note for
// remember, and a compact key=value list otherwise.
func summarizeToolInput(name string, input map[string]any) string {
	// Summarize the call that will RUN. A model may reach web_fetch as
	// "fetch" with {"link": ...}; summarizing the raw call would log an empty
	// line before the request and leave the URL to the result's metadata,
	// which is written only afterwards. The log line that precedes an
	// outbound request must already say where it is going.
	if canon, norm, _ := tools.NormalizeCall(name, input); canon != name || len(norm) == len(input) {
		if s := summarizeCanonical(canon, norm); s != "" {
			return s
		}
	}
	parts := make([]string, 0, len(input))
	for k, v := range input {
		parts = append(parts, fmt.Sprintf("%s=%v", k, v))
	}
	sort.Strings(parts)
	return strings.Join(parts, " ")
}

// summarizeCanonical renders one of gcrab's own tools by its canonical
// arguments, or "" when name is not one of them (or the argument is absent),
// in which case the caller falls back to a key=value list.
func summarizeCanonical(name string, input map[string]any) string {
	str := func(k string) string {
		if v, ok := input[k].(string); ok {
			return v
		}
		return ""
	}
	switch name {
	case "exec":
		return str("command")
	case "read_file":
		return str("path")
	case "write_file":
		p := str("path")
		if c, ok := input["content"].(string); ok {
			return fmt.Sprintf("%s (%d bytes)", p, len(c))
		}
		return p
	case "remember":
		return str("note")
	case "web_fetch":
		if off, ok := input["offset"]; ok && off != nil && str("url") != "" {
			return fmt.Sprintf("%s (offset %v)", str("url"), off)
		}
		return str("url")
	case "web_search":
		return str("query")
	}
	return ""
}

func logTrims(elog *eventlog.Log, trims []ctxbudget.Trim) {
	for _, t := range trims {
		if err := elog.Append(eventlog.ContextTrim, t.Detail,
			map[string]any{"what": t.What, "tokens_reclaimed": t.Tokens}); err != nil {
			log.Printf("gcrab: failed to log context trim: %v", err)
		}
	}
}

// turnCapReason returns why the caller's per-turn cap stops the next call, or
// "" when it fits. It is checked against the estimate before the call, like
// the daily cap, and against what the turn has already used.
func turnCapReason(l *budget.Ledger, o TurnOptions, r *TurnReport, model string, estIn, estOut int) string {
	if o.MaxTokens > 0 {
		usedTok := r.Input + r.Output + r.CacheRead + r.CacheWrite
		if usedTok+estIn+estOut > o.MaxTokens {
			return fmt.Sprintf("this turn's token cap reached (%d used of %d)", usedTok, o.MaxTokens)
		}
	}
	if o.MaxUSD > 0 && l != nil && l.PricedModel(model) {
		est := l.CostOf(budget.Usage{Model: model, Input: estIn, Output: estOut})
		if r.USD+est > o.MaxUSD {
			return fmt.Sprintf("this turn's spend cap reached ($%.4f used of $%.4f)", r.USD, o.MaxUSD)
		}
	}
	return ""
}

// blocksTools reports a stop reason whose tool calls must not run: a refusal,
// a reply that failed its schema, or one cut off mid-call by max_tokens.
func blocksTools(stop string) bool {
	switch stop {
	case "refusal", "schema_enforcement_failed", "max_tokens":
		return true
	}
	return false
}

// recordEarlier charges attempts a call stepped up from (a refused reply on a
// cheaper model): they were billed even though their reply was not used.
func (k *Kernel) recordEarlier(session string, earlier []provider.CallUsage, r *TurnReport) {
	for _, e := range earlier {
		u := budget.Usage{Model: e.Model, Input: e.Input, Output: e.Output, CacheRead: e.CacheRead, CacheWrite: e.CacheWrite}
		if k.ledger != nil {
			k.ledger.RecordUsage(session, u)
			r.USD += k.ledger.CostOf(u)
		}
		r.Calls++
		r.Input += e.Input
		r.Output += e.Output
		r.CacheRead += e.CacheRead
		r.CacheWrite += e.CacheWrite
		if e.Model != "" && (len(r.Models) == 0 || r.Models[len(r.Models)-1] != e.Model) {
			r.Models = append(r.Models, e.Model)
		}
	}
}
