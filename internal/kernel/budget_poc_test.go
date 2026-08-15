//go:build audit

// Security-audit proof-of-concept tests (2026-08-05).
// These FAIL on purpose: each one demonstrates a real defect found during the
// audit. Run with:  go test -tags=audit ./...
package kernel

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/gcrab/gcrab/internal/config"
	"github.com/gcrab/gcrab/internal/ctxbudget"
	"github.com/gcrab/gcrab/internal/memory"
	"github.com/gcrab/gcrab/internal/policy"
	"github.com/gcrab/gcrab/internal/provider"
	"github.com/gcrab/gcrab/internal/tools"
)

// measuringProvider records the estimated token size of every prompt it is
// asked to send, then drives a tool loop by requesting exec each round.
type measuringProvider struct {
	rounds    int
	maxRounds int
	sizes     []int
}

func (m *measuringProvider) Name() string { return "measuring" }

func (m *measuringProvider) Chat(ctx context.Context, system string, msgs []provider.Message,
	tds []provider.ToolDef, maxOut int) (*provider.Response, error) {

	// Estimate what this request actually costs, the same way gcrab does.
	total := ctxbudget.EstimateTokens(system)
	for _, msg := range msgs {
		total += ctxbudget.EstimateTokens(msg.Text)
		for _, o := range msg.ToolOutcomes {
			total += ctxbudget.EstimateTokens(o.Content)
		}
	}
	m.sizes = append(m.sizes, total)

	m.rounds++
	if m.rounds > m.maxRounds {
		return &provider.Response{Text: "done", StopReason: "end_turn"}, nil
	}
	// Ask for a command whose output is large (simulating a real file read/log dump).
	return &provider.Response{
		StopReason: "tool_use",
		ToolUses: []provider.ToolUse{{
			ID:    fmt.Sprintf("call_%d", m.rounds),
			Name:  "exec",
			Input: map[string]any{"command": "printf 'A%.0s' $(seq 1 8000)"},
		}},
	}, nil
}

type yesApprover struct{}

func (yesApprover) Approve(action, detail string) bool { return true }

// PoC — the "hard context budget, enforced before EVERY provider call" claim.
// kernel.go:48 compiles within budget ONCE. The tool loop (kernel.go:61-111)
// appends assistant turns and tool outcomes to msgs with no further budgeting,
// so calls 2..N are unbounded.
func TestPoC_ContextBudgetOnlyEnforcedOnFirstCall(t *testing.T) {
	dir := t.TempDir()
	const budget = 8000

	cfg := config.Config{
		DataDir: dir,
		Agent: config.AgentConfig{
			SystemPrompt:        "You are gcrab.",
			ContextBudgetTokens: budget,
			MaxOutputTokens:     1024,
			MaxToolTurns:        8,
			MemoryMaxBytes:      4096,
			WorkspaceDir:        dir,
		},
		Policy: config.PolicyConfig{ExecMode: "allow", ExecTimeoutSeconds: 30},
	}

	mp := &measuringProvider{maxRounds: 7}
	pol := policy.New(cfg.Policy)
	mem := memory.New(dir, cfg.Agent.MemoryMaxBytes)
	reg := tools.NewRegistry(cfg.Agent, pol, yesApprover{}, mem)
	k := New(cfg, mp, reg, mem, nil)

	if _, err := k.Handle(context.Background(), "poc", "hello"); err != nil {
		t.Fatalf("Handle: %v", err)
	}

	if len(mp.sizes) < 2 {
		t.Fatalf("expected multiple provider calls, got %d", len(mp.sizes))
	}

	t.Logf("budget = %d tokens; per-call estimated prompt sizes: %v", budget, mp.sizes)

	worst := 0
	for _, s := range mp.sizes {
		if s > worst {
			worst = s
		}
	}
	if worst > budget {
		t.Errorf("BUDGET BREACH CONFIRMED: largest prompt was %d tokens against a 'hard' %d budget (%.1fx over) across %d calls",
			worst, budget, float64(worst)/float64(budget), len(mp.sizes))
	}
}

// PoC — the event log is re-read and re-parsed in full on every message.
func TestPoC_EventLogReReadEveryMessage(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Config{
		DataDir: dir,
		Agent: config.AgentConfig{
			SystemPrompt: "sys", ContextBudgetTokens: 8000, MaxOutputTokens: 256,
			MaxToolTurns: 2, MemoryMaxBytes: 4096, WorkspaceDir: dir,
		},
		Policy: config.PolicyConfig{ExecMode: "deny"},
	}
	mem := memory.New(dir, 4096)
	reg := tools.NewRegistry(cfg.Agent, policy.New(cfg.Policy), yesApprover{}, mem)
	k := New(cfg, &measuringProvider{maxRounds: 0}, reg, mem, nil)

	big := strings.Repeat("x", 4000)
	for i := 0; i < 25; i++ {
		if _, err := k.Handle(context.Background(), "growth", big); err != nil {
			t.Fatalf("turn %d: %v", i, err)
		}
	}
	t.Log("25 turns completed; each re-opened and re-parsed the entire session JSONL (O(n^2) in session length)")
}
