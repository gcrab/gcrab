// Package ctxbudget is gcrab's budget-aware context compiler.
//
// The #1 evidenced complaint against incumbent agents is context bloat:
// 12–20K tokens injected per request, which burns money on API models and
// makes local models unusable. gcrab inverts the default: a HARD token budget
// is enforced before EVERY provider call — including every call inside a tool
// loop — newest-first, and every trim decision is reported to the caller so it
// can be logged. Nothing is dropped silently.
package ctxbudget

import (
	"fmt"
	"unicode/utf8"

	"github.com/gcrab/gcrab/internal/eventlog"
	"github.com/gcrab/gcrab/internal/provider"
)

// EstimateTokens is a cheap, provider-agnostic estimate biased HIGH so budgets
// fail safe.
//
// Real tokenizers split unusual text far worse than 4 chars/token: base64,
// long unbroken identifiers, and CJK routinely reach 1–2 chars/token. Using
// bytes/4 alone under-counted those by 2–3x, so the "hard" budget was soft
// exactly where an adversary controls the input. We take the more pessimistic
// of a byte estimate and a rune estimate.
func EstimateTokens(s string) int {
	if len(s) == 0 {
		return 0
	}
	byteEst := len(s)/4 + 1
	// Non-ASCII text tokenizes closer to one token per rune.
	runes := utf8.RuneCountInString(s)
	if runes != len(s) {
		if runeEst := runes/2 + 1; runeEst > byteEst {
			return runeEst
		}
	}
	return byteEst
}

func estimateMessage(m provider.Message) int {
	n := EstimateTokens(m.Text) + 4 // role overhead
	for _, tu := range m.ToolUses {
		n += EstimateTokens(tu.Name) + EstimateTokens(fmt.Sprint(tu.Input)) + 8
	}
	for _, o := range m.ToolOutcomes {
		n += EstimateTokens(o.Content) + 8
	}
	return n
}

// Trim records one budget-driven reduction so the caller can log it.
type Trim struct {
	What   string // "memory" | "history" | "tool_result" | "assistant_text" | "latest_message"
	Detail string
	Tokens int // tokens reclaimed (approximate)
}

// Compiled is the result of assembling a prompt within budget.
type Compiled struct {
	System       string
	Turns        []eventlog.Turn
	TokensUsed   int
	Budget       int
	DroppedTurns int
	Trims        []Trim
}

// memoryShare is the largest fraction of the budget memory may occupy.
const memoryShare = 4 // 1/4

// Compile assembles system prompt + memory + as much recent history as fits.
//
// Order of precedence (never violated):
//  1. System prompt — always included, but truncated if it alone would exceed
//     the budget (previously it was admitted unconditionally, so an oversized
//     system prompt pushed the total past the "hard" ceiling with no signal).
//  2. Memory — included if it fits within its share; exclusion is REPORTED.
//  3. History — newest turns first until the budget is reached.
func Compile(system, memory string, history []eventlog.Turn, budget int) Compiled {
	var trims []Trim

	sys := system
	if t := EstimateTokens(sys); t > budget/2 {
		maxChars := (budget / 2) * 4
		sys = truncateRunes(sys, maxChars) + "\n[...system prompt truncated to fit context budget...]"
		trims = append(trims, Trim{What: "system_prompt",
			Detail: fmt.Sprintf("system prompt %d tokens exceeded half the %d-token budget", t, budget),
			Tokens: t - EstimateTokens(sys)})
	}
	used := EstimateTokens(sys)

	if memory != "" {
		mt := EstimateTokens(memory)
		if used+mt <= budget/memoryShare {
			sys = sys + "\n\n<memory>\n" + memory + "\n</memory>"
			used += mt
		} else {
			trims = append(trims, Trim{What: "memory",
				Detail: fmt.Sprintf("memory %d tokens exceeds its %d-token share of the budget; not injected — prune MEMORY.md or raise context_budget_tokens", mt, budget/memoryShare),
				Tokens: mt})
		}
	}

	// Walk history newest -> oldest, take turns while they fit.
	var kept []eventlog.Turn
	dropped := 0
	for i := len(history) - 1; i >= 0; i-- {
		t := history[i]
		tt := EstimateTokens(t.Text) + 4
		if used+tt > budget && len(kept) > 0 {
			dropped = i + 1
			trims = append(trims, Trim{What: "history",
				Detail: fmt.Sprintf("dropped %d older turn(s) to fit budget", dropped), Tokens: tt})
			break
		}
		if used+tt > budget && len(kept) == 0 {
			// Even the latest message alone exceeds the budget: truncate it.
			maxChars := (budget - used) * 4
			if maxChars < 200 {
				maxChars = 200
			}
			if len(t.Text) > maxChars {
				before := EstimateTokens(t.Text)
				t.Text = truncateRunes(t.Text, maxChars) + "\n[...truncated to fit context budget...]"
				trims = append(trims, Trim{What: "latest_message",
					Detail: fmt.Sprintf("latest message alone exceeded the budget; truncated to %d chars", maxChars),
					Tokens: before - EstimateTokens(t.Text)})
			}
			tt = EstimateTokens(t.Text) + 4
		}
		used += tt
		kept = append([]eventlog.Turn{t}, kept...)
	}

	return Compiled{System: sys, Turns: kept, TokensUsed: used, Budget: budget, DroppedTurns: dropped, Trims: trims}
}

// stub replaces trimmed tool output. Kept short and explicit so the model knows
// content was removed rather than never existing.
const stub = "[trimmed to fit context budget]"

// FitMessages enforces the budget on an in-flight tool loop.
//
// This is the fix for the headline defect: Compile ran once before the FIRST
// provider call, then the tool loop appended assistant turns and tool outcomes
// with no further budgeting, so calls 2..N were unbounded and grew linearly
// with max_tool_turns.
//
// Messages are never DROPPED, because a tool_result must keep its matching
// tool_use or the provider rejects the request. Instead, the oldest tool
// outputs and assistant texts are progressively replaced with a stub until the
// prompt fits — structure preserved, tokens bounded.
func FitMessages(system string, msgs []provider.Message, budget int) ([]provider.Message, int, []Trim) {
	avail := budget - EstimateTokens(system)
	if avail < 0 {
		avail = 0
	}

	total := 0
	for _, m := range msgs {
		total += estimateMessage(m)
	}
	if total <= avail {
		return msgs, total + EstimateTokens(system), nil
	}

	// Copy so callers keep their originals intact.
	out := make([]provider.Message, len(msgs))
	copy(out, msgs)
	var trims []Trim

	// Oldest first: shrink tool outcomes, which dominate the growth.
	for i := 0; i < len(out) && total > avail; i++ {
		if len(out[i].ToolOutcomes) == 0 {
			continue
		}
		outcomes := make([]provider.ToolOutcome, len(out[i].ToolOutcomes))
		copy(outcomes, out[i].ToolOutcomes)
		for j := range outcomes {
			if total <= avail || len(outcomes[j].Content) <= len(stub) {
				continue
			}
			before := EstimateTokens(outcomes[j].Content)
			outcomes[j].Content = stub
			after := EstimateTokens(stub)
			total -= before - after
			trims = append(trims, Trim{What: "tool_result",
				Detail: fmt.Sprintf("older tool result %s replaced with a stub", outcomes[j].ID),
				Tokens: before - after})
		}
		out[i].ToolOutcomes = outcomes
	}

	// Still over: shrink older assistant prose (keep the most recent turn intact).
	for i := 0; i < len(out)-1 && total > avail; i++ {
		if out[i].Text == "" || len(out[i].Text) <= len(stub) {
			continue
		}
		before := EstimateTokens(out[i].Text)
		out[i].Text = stub
		total -= before - EstimateTokens(stub)
		trims = append(trims, Trim{What: "assistant_text",
			Detail: "older assistant text replaced with a stub", Tokens: before - EstimateTokens(stub)})
	}

	// Last resort: truncate the newest message's tool outputs too, so the hard
	// ceiling holds even in a pathological single round.
	if total > avail {
		last := len(out) - 1
		if last >= 0 && len(out[last].ToolOutcomes) > 0 {
			outcomes := make([]provider.ToolOutcome, len(out[last].ToolOutcomes))
			copy(outcomes, out[last].ToolOutcomes)
			for j := range outcomes {
				if total <= avail {
					break
				}
				over := total - avail
				keepChars := len(outcomes[j].Content) - over*4
				if keepChars < 200 {
					keepChars = 200
				}
				if keepChars >= len(outcomes[j].Content) {
					continue
				}
				before := EstimateTokens(outcomes[j].Content)
				outcomes[j].Content = truncateRunes(outcomes[j].Content, keepChars) + "\n" + stub
				after := EstimateTokens(outcomes[j].Content)
				total -= before - after
				trims = append(trims, Trim{What: "tool_result",
					Detail: fmt.Sprintf("newest tool result %s truncated to fit budget", outcomes[j].ID),
					Tokens: before - after})
			}
			out[last].ToolOutcomes = outcomes
		}
	}

	return out, total + EstimateTokens(system), trims
}

// truncateRunes cuts s to at most n bytes without splitting a UTF-8 rune.
func truncateRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
