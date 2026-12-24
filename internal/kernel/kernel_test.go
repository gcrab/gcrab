package kernel

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/gcrab/gcrab/internal/budget"
	"github.com/gcrab/gcrab/internal/config"
	"github.com/gcrab/gcrab/internal/ctxbudget"
	"github.com/gcrab/gcrab/internal/eventlog"
	"github.com/gcrab/gcrab/internal/memory"
	"github.com/gcrab/gcrab/internal/policy"
	"github.com/gcrab/gcrab/internal/provider"
	"github.com/gcrab/gcrab/internal/tools"
)

type scriptedProvider struct {
	mu        sync.Mutex
	rounds    int
	maxRounds int
	sizes     []int
}

func (s *scriptedProvider) Name() string { return "scripted" }

func (s *scriptedProvider) Chat(ctx context.Context, system string, msgs []provider.Message,
	_ []provider.ToolDef, _ int) (*provider.Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	total := ctxbudget.EstimateTokens(system)
	for _, m := range msgs {
		total += ctxbudget.EstimateTokens(m.Text)
		for _, o := range m.ToolOutcomes {
			total += ctxbudget.EstimateTokens(o.Content)
		}
	}
	s.sizes = append(s.sizes, total)

	s.rounds++
	if s.rounds > s.maxRounds {
		return &provider.Response{Text: "done", StopReason: "end_turn"}, nil
	}
	return &provider.Response{
		StopReason: "tool_use",
		ToolUses: []provider.ToolUse{{
			ID: fmt.Sprintf("call_%d", s.rounds), Name: "exec",
			Input: map[string]any{"command": "printf 'A%.0s' $(seq 1 8000)"},
		}},
	}, nil
}

type okApprover struct{}

func (okApprover) Approve(string, string) bool { return true }

func newTestKernel(t *testing.T, p provider.Provider, maxTurns int) (*Kernel, config.Config) {
	t.Helper()
	base := t.TempDir()
	data := filepath.Join(base, "data")
	ws := filepath.Join(base, "ws")
	if err := os.MkdirAll(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{
		DataDir: data,
		Agent: config.AgentConfig{
			SystemPrompt: "You are gcrab.", ContextBudgetTokens: 8000,
			MaxOutputTokens: 512, MaxToolTurns: maxTurns,
			MemoryMaxBytes: 2048, WorkspaceDir: ws,
		},
		Policy: config.PolicyConfig{ExecMode: "allow", ExecTimeoutSeconds: 30},
	}
	mem := memory.New(data, cfg.Agent.MemoryMaxBytes)
	reg := tools.NewRegistry(cfg.Agent, policy.New(cfg.Policy), okApprover{}, mem)
	return New(cfg, p, reg, mem, nil), cfg
}

// The headline claim: the budget is enforced before EVERY provider call, not
// just the first. Previously the tool loop grew the prompt without limit.
func TestBudgetEnforcedOnEveryProviderCall(t *testing.T) {
	p := &scriptedProvider{maxRounds: 7}
	k, cfg := newTestKernel(t, p, 8)

	if _, err := k.Handle(context.Background(), "budget", "hello"); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(p.sizes) < 3 {
		t.Fatalf("expected several provider calls, got %d", len(p.sizes))
	}
	for i, sz := range p.sizes {
		if sz > cfg.Agent.ContextBudgetTokens {
			t.Errorf("call %d exceeded the hard budget: %d > %d (sizes=%v)",
				i, sz, cfg.Agent.ContextBudgetTokens, p.sizes)
		}
	}
}

// The spend cap must HALT the tool loop before overshooting — the agent stops
// making provider calls once the cap is reached (fail-closed), and the reply
// says so.
func TestSpendCapHaltsTheLoop(t *testing.T) {
	if !tools.ExecCompiledIn() {
		t.Skip("drives the tool loop through exec, which this build leaves out (-tags=noexec)")
	}

	p := &scriptedProvider{maxRounds: 100} // would loop until MaxToolTurns
	base := t.TempDir()
	data := filepath.Join(base, "data")
	ws := filepath.Join(base, "ws")
	_ = os.MkdirAll(ws, 0o700)
	cfg := config.Config{
		DataDir: data,
		Agent: config.AgentConfig{
			SystemPrompt: "You are gcrab.", ContextBudgetTokens: 8000,
			MaxOutputTokens: 512, MaxToolTurns: 8,
			MemoryMaxBytes: 2048, WorkspaceDir: ws,
		},
		Policy: config.PolicyConfig{ExecMode: "allow", ExecTimeoutSeconds: 30},
	}
	mem := memory.New(data, 2048)
	reg := tools.NewRegistry(cfg.Agent, policy.New(cfg.Policy), okApprover{}, mem)
	// Low daily token cap so the loop is cut off well before MaxToolTurns.
	led := budget.New(data, "some-local-model", budget.Limits{DailyTokens: 9000})
	k := New(cfg, p, reg, mem, led)

	reply, err := k.Handle(context.Background(), "s", "hello")
	if err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(p.sizes) >= cfg.Agent.MaxToolTurns {
		t.Errorf("cap did not cut the loop short: %d calls (MaxToolTurns=%d)", len(p.sizes), cfg.Agent.MaxToolTurns)
	}
	if !strings.Contains(reply, "cap") {
		t.Errorf("reply should explain the halt; got %q", reply)
	}
	// And the daily ledger recorded the spend up to the cap.
	tok, _, _, _ := led.Status()
	if tok == 0 {
		t.Error("ledger recorded no spend")
	}
	t.Logf("halted after %d calls, %d tokens recorded", len(p.sizes), tok)
}

// Trims must be visible in the log, never silent.
func TestTrimsAreLogged(t *testing.T) {
	if !tools.ExecCompiledIn() {
		t.Skip("drives the tool loop through exec, which this build leaves out (-tags=noexec)")
	}

	p := &scriptedProvider{maxRounds: 7}
	k, cfg := newTestKernel(t, p, 8)
	if _, err := k.Handle(context.Background(), "trims", "hello"); err != nil {
		t.Fatal(err)
	}
	events, err := eventlog.Read(cfg.DataDir, "trims")
	if err != nil {
		t.Fatal(err)
	}
	var trims int
	for _, e := range events {
		if e.Kind == eventlog.ContextTrim {
			trims++
		}
	}
	if trims == 0 {
		t.Error("budget trims occurred but no context_trim event was written")
	}
}

// Concurrent messages in one session must not interleave into an event order
// that never happened, and must never produce a torn JSON line.
func TestConcurrentHandlesProduceValidLog(t *testing.T) {
	p := &scriptedProvider{maxRounds: 0}
	k, cfg := newTestKernel(t, p, 4)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _ = k.Handle(context.Background(), "shared", strings.Repeat("x", 500)+fmt.Sprint(i))
		}(i)
	}
	wg.Wait()

	path := filepath.Join(cfg.DataDir, "sessions", "shared.jsonl")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var seqs []uint64
	for n, line := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
		if line == "" {
			continue
		}
		var ev eventlog.Event
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("TORN LINE %d: %v\n%.200s", n+1, err, line)
		}
		seqs = append(seqs, ev.Seq)
	}
	// Sequence numbers must be unique and strictly increasing.
	for i := 1; i < len(seqs); i++ {
		if seqs[i] <= seqs[i-1] {
			t.Errorf("sequence not monotonic at %d: %d after %d", i, seqs[i], seqs[i-1])
		}
	}
}

// A failing event log must abort the turn rather than let the agent keep
// executing tools with no audit trail.
func TestFailedLogWriteAbortsTurn(t *testing.T) {
	p := &scriptedProvider{maxRounds: 0}
	k, cfg := newTestKernel(t, p, 4)

	// Make the sessions directory unwritable by replacing it with a file.
	sessions := filepath.Join(cfg.DataDir, "sessions")
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sessions, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := k.Handle(context.Background(), "broken", "hello"); err == nil {
		t.Error("a turn whose audit trail cannot be written must fail, not proceed silently")
	}
}
