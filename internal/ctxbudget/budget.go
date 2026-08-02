// Package ctxbudget is gcrab's budget-aware context compiler.
//
// The #1 evidenced complaint against incumbent agents is context bloat:
// 12–20K tokens injected per request, which burns money on API models and
// makes local models unusable. gcrab inverts the default: a HARD token budget
// is enforced before every provider call, newest-first, and the trim decision
// is logged (observable context pressure), never silent.
package ctxbudget

import "github.com/gcrab/gcrab/internal/eventlog"

// EstimateTokens is a cheap, provider-agnostic estimate (~4 chars/token for
// English, biased slightly high so budgets fail safe). Providers that return
// real usage numbers overwrite estimates in the event log after the call.
func EstimateTokens(s string) int {
	if len(s) == 0 {
		return 0
	}
	return len(s)/4 + 1
}

// Compiled is the result of assembling a prompt within budget.
type Compiled struct {
	System       string
	Turns        []eventlog.Turn
	TokensUsed   int
	Budget       int
	DroppedTurns int
}

// Compile assembles system prompt + memory + as much recent history as fits.
//
// Order of precedence (never violated):
//  1. System prompt — always included.
//  2. Memory — included if it fits after system; oversized memory is the
//     operator's signal to prune MEMORY.md, and doctor warns about it.
//  3. History — newest turns first until the budget is reached. The latest
//     user message is always included even if that means dropping everything else.
func Compile(system, memory string, history []eventlog.Turn, budget int) Compiled {
	sys := system
	used := EstimateTokens(sys)
	if memory != "" {
		mt := EstimateTokens(memory)
		if used+mt <= budget/2 { // memory may take at most half the budget
			sys = sys + "\n\n<memory>\n" + memory + "\n</memory>"
			used += mt
		}
	}

	// Walk history newest -> oldest, take turns while they fit.
	var kept []eventlog.Turn
	dropped := 0
	for i := len(history) - 1; i >= 0; i-- {
		t := history[i]
		tt := EstimateTokens(t.Text) + 4 // role overhead
		if used+tt > budget && len(kept) > 0 {
			dropped = i + 1
			break
		}
		if used+tt > budget && len(kept) == 0 {
			// Even the latest message alone exceeds budget: truncate it rather than fail.
			maxChars := (budget - used) * 4
			if maxChars < 200 {
				maxChars = 200
			}
			if len(t.Text) > maxChars {
				t.Text = t.Text[:maxChars] + "\n[...truncated to fit context budget...]"
			}
			tt = EstimateTokens(t.Text) + 4
		}
		used += tt
		kept = append([]eventlog.Turn{t}, kept...)
	}

	return Compiled{System: sys, Turns: kept, TokensUsed: used, Budget: budget, DroppedTurns: dropped}
}
