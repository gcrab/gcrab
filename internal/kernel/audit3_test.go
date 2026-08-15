//go:build audit

package kernel

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/gcrab/gcrab/internal/config"
	"github.com/gcrab/gcrab/internal/memory"
	"github.com/gcrab/gcrab/internal/policy"
	"github.com/gcrab/gcrab/internal/provider"
	"github.com/gcrab/gcrab/internal/tools"
)

// capturingProvider records the message list it is asked to send and returns a
// plain reply (no tools), optionally erroring the first N calls.
type capturingProvider struct {
	seen     [][]provider.Message
	errFirst int
	calls    int
}

func (c *capturingProvider) Name() string { return "capturing" }
func (c *capturingProvider) Chat(ctx context.Context, system string, msgs []provider.Message,
	_ []provider.ToolDef, _ int) (*provider.Response, error) {
	c.calls++
	snap := make([]provider.Message, len(msgs))
	copy(snap, msgs)
	c.seen = append(c.seen, snap)
	if c.calls <= c.errFirst {
		return nil, fmt.Errorf("transient upstream error")
	}
	return &provider.Response{Text: "ok", StopReason: "end_turn"}, nil
}

func newKernelWith(t *testing.T, p provider.Provider) (*Kernel, config.Config) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Config{
		DataDir: dir,
		Agent: config.AgentConfig{
			SystemPrompt: "sys", ContextBudgetTokens: 8000, MaxOutputTokens: 512,
			MaxToolTurns: 4, MemoryMaxBytes: 2048, WorkspaceDir: dir + "-ws",
		},
		Policy: config.PolicyConfig{ExecMode: "deny"},
	}
	mem := memory.New(dir, 2048)
	reg := tools.NewRegistry(cfg.Agent, policy.New(cfg.Policy), nil, mem)
	return New(cfg, p, reg, mem, nil), cfg
}

func assertUserFirstAlternating(t *testing.T, msgs []provider.Message) {
	t.Helper()
	if len(msgs) == 0 {
		return
	}
	if msgs[0].Role != "user" {
		t.Errorf("first message role is %q, Anthropic requires 'user'", msgs[0].Role)
	}
	for i := 1; i < len(msgs); i++ {
		// tool-loop pairs are assistant(tool_use)->user(tool_result); those
		// still alternate by role. Only flag two consecutive identical roles.
		if msgs[i].Role == msgs[i-1].Role {
			t.Errorf("consecutive %q messages at %d — Anthropic rejects this", msgs[i].Role, i)
		}
	}
}

// B5: a transient provider error must not brick the session. The next turn must
// still send a user-first, alternating list.
func TestProviderErrorDoesNotBrickSession(t *testing.T) {
	p := &capturingProvider{errFirst: 1}
	k, _ := newKernelWith(t, p)

	// First turn errors.
	if _, err := k.Handle(context.Background(), "s", "hello"); err == nil {
		t.Fatal("expected the first turn to error")
	}
	// Second turn must succeed and see a valid message list.
	if _, err := k.Handle(context.Background(), "s", "are you there?"); err != nil {
		t.Fatalf("session bricked after a transient error: %v", err)
	}
	last := p.seen[len(p.seen)-1]
	assertUserFirstAlternating(t, last)
}

// B4: newest-first budget trimming that leaves a leading assistant turn must be
// normalized to start with a user turn.
func TestLeadingAssistantTurnNormalized(t *testing.T) {
	p := &capturingProvider{}
	k, cfg := newKernelWith(t, p)
	// Build a multi-turn history so the compiled suffix can begin on an
	// assistant turn.
	for i := 0; i < 6; i++ {
		if _, err := k.Handle(context.Background(), "s", strings.Repeat("x", 50)+fmt.Sprint(i)); err != nil {
			t.Fatal(err)
		}
	}
	_ = cfg
	for _, msgs := range p.seen {
		assertUserFirstAlternating(t, msgs)
	}
}
