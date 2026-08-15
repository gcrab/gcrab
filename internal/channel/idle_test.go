package channel

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/gcrab/gcrab/internal/budget"
	"github.com/gcrab/gcrab/internal/config"
	"github.com/gcrab/gcrab/internal/kernel"
	"github.com/gcrab/gcrab/internal/memory"
	"github.com/gcrab/gcrab/internal/policy"
	"github.com/gcrab/gcrab/internal/provider"
	"github.com/gcrab/gcrab/internal/tools"
)

// countingProvider records how many times the LLM was actually called. The idle
// story ("cents/week, not $250") only holds if this stays at zero when there is
// no input — the failure mode the incumbents have (heartbeat keep-warm and
// per-poll context re-injection).
type countingProvider struct{ calls int64 }

func (c *countingProvider) Name() string { return "counting" }
func (c *countingProvider) Chat(_ context.Context, _ string, _ []provider.Message,
	_ []provider.ToolDef, _ int) (*provider.Response, error) {
	atomic.AddInt64(&c.calls, 1)
	return &provider.Response{Text: "ok", StopReason: "end_turn", InputTokens: 3, OutputTokens: 1}, nil
}

// idleFixture wires a real kernel + Telegram channel with a counting provider
// and an in-memory send hook, so the actual drain path can run with zero
// network and zero real spend.
func idleFixture(t *testing.T) (*Telegram, *countingProvider) {
	t.Helper()
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	cfg.Agent.WorkspaceDir = t.TempDir()
	cfg.Policy.ExecMode = "deny"

	prov := &countingProvider{}
	mem := memory.New(cfg.DataDir, cfg.Agent.MemoryMaxBytes)
	reg := tools.NewRegistry(cfg.Agent, policy.New(cfg.Policy), nil, mem)
	led := budget.New(cfg.DataDir, "claude-sonnet-4-6", budget.Limits{})
	k := kernel.New(cfg, prov, reg, mem, led)

	tg := NewTelegram(cfg.Telegram, k, cfg.DataDir)
	sp, err := openSpool(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sp.close() })
	tg.spool = sp
	tg.sendHook = func(context.Context, int64, string) error { return nil } // swallow replies
	return tg, prov
}

// drainOnce runs exactly one wake of the drainer's inner loop: process whatever
// is pending (nothing, when idle) and commit each. This is the real per-wake
// body from drain(), minus the blocking select.
func drainOnce(tg *Telegram, ctx context.Context) int {
	n := 0
	for _, it := range tg.spool.pending() {
		tg.handleSpooled(ctx, it.ChatID, it.Text)
		tg.spool.commit()
		n++
	}
	return n
}

// The core guarantee: an idle wake — no messages spooled — invokes the handler
// zero times and therefore spends zero provider calls / zero tokens. Repeated
// many times, idle cost stays flat at zero (no keep-warm drift).
func TestIdleWakeCostsZero(t *testing.T) {
	tg, prov := idleFixture(t)
	ctx := context.Background()
	for i := 0; i < 1000; i++ {
		if handled := drainOnce(tg, ctx); handled != 0 {
			t.Fatalf("idle wake handled %d messages (want 0)", handled)
		}
	}
	if got := atomic.LoadInt64(&prov.calls); got != 0 {
		t.Fatalf("idle made %d provider calls (want 0) — idle-cost guarantee broken", got)
	}
}

// A real message triggers exactly one provider round-trip — so the cost is paid
// per actual input, never per idle tick. This is the other half of the claim.
func TestRealInputCostsExactlyOneCall(t *testing.T) {
	tg, prov := idleFixture(t)
	ctx := context.Background()
	if err := tg.spool.append(spoolItem{UpdateID: 1, ChatID: 42, Text: "hello"}); err != nil {
		t.Fatal(err)
	}
	if handled := drainOnce(tg, ctx); handled != 1 {
		t.Fatalf("expected 1 message handled, got %d", handled)
	}
	if got := atomic.LoadInt64(&prov.calls); got != 1 {
		t.Fatalf("one message caused %d provider calls (want exactly 1)", got)
	}
	// And once drained, further idle wakes remain free.
	for i := 0; i < 100; i++ {
		drainOnce(tg, ctx)
	}
	if got := atomic.LoadInt64(&prov.calls); got != 1 {
		t.Fatalf("idle wakes after draining cost %d extra calls (want 0)", got-1)
	}
}

// BenchmarkIdleWake measures the cost of a single idle wake. It performs no
// provider call and no token estimation — the reported ns/op and 0 B/op are the
// measured idle-cost figure that backs the site claim.
func BenchmarkIdleWake(b *testing.B) {
	cfg := config.Default()
	cfg.DataDir = b.TempDir()
	sp, err := openSpool(cfg.DataDir)
	if err != nil {
		b.Fatal(err)
	}
	defer sp.close()
	tg := &Telegram{spool: sp}
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = drainOnce(tg, ctx)
	}
}
