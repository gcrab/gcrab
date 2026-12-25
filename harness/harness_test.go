package harness_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/gcrab/gcrab/harness"
)

// scripted asks for the given tool calls on its first turn, then answers.
type scripted struct {
	mu    sync.Mutex
	calls []harness.ToolUse
	turn  int
	seen  [][]harness.ToolDef
	last  []harness.Message
	sys   string
}

func (s *scripted) Name() string { return "scripted" }

func (s *scripted) Chat(_ context.Context, system string, msgs []harness.Message, defs []harness.ToolDef, _ int) (*harness.Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seen = append(s.seen, defs)
	s.sys = system
	s.last = msgs
	s.turn++
	if s.turn == 1 && len(s.calls) > 0 {
		return &harness.Response{ToolUses: s.calls, StopReason: "tool_use", InputTokens: 10, OutputTokens: 5}, nil
	}
	return &harness.Response{Text: "done", StopReason: "end_turn", InputTokens: 10, OutputTokens: 5}, nil
}

// outcomes returns the tool results the provider saw on its last call.
func (s *scripted) outcomes() []harness.ToolOutcome {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.last) - 1; i >= 0; i-- {
		if len(s.last[i].ToolOutcomes) > 0 {
			return s.last[i].ToolOutcomes
		}
	}
	return nil
}

type counter struct {
	name string
	mu   sync.Mutex
	runs int
}

func (c *counter) Def() harness.ToolDef {
	return harness.ToolDef{Name: c.name, Description: "test tool",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}}}
}

func (c *counter) Run(context.Context, map[string]any, harness.Approver) harness.Result {
	c.mu.Lock()
	c.runs++
	c.mu.Unlock()
	return harness.Result{Content: "ran " + c.name}
}

func (c *counter) count() int { c.mu.Lock(); defer c.mu.Unlock(); return c.runs }

type answer bool

func (a answer) Approve(string, string) bool { return bool(a) }

func call(name string) harness.ToolUse {
	return harness.ToolUse{ID: "t-" + name, Name: name, Input: map[string]any{}}
}

func newAgent(t *testing.T, opts harness.Options) *harness.Agent {
	t.Helper()
	if opts.DataDir == "" {
		opts.DataDir = t.TempDir()
	}
	opts.NoLimits = opts.NoLimits || opts.Limits == (harness.Limits{})
	a, err := harness.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestRequiredOptions(t *testing.T) {
	if _, err := harness.New(harness.Options{Provider: &scripted{}}); err == nil {
		t.Fatal("missing DataDir accepted")
	}
	if _, err := harness.New(harness.Options{DataDir: t.TempDir()}); err == nil {
		t.Fatal("missing Provider accepted")
	}
	dup := []harness.Tool{&counter{name: "a"}, &counter{name: "a"}}
	if _, err := harness.New(harness.Options{DataDir: t.TempDir(), Provider: &scripted{}, Tools: dup}); err == nil {
		t.Fatal("duplicate tool name accepted")
	}
	if _, err := harness.New(harness.Options{DataDir: t.TempDir(), Provider: &scripted{}, Tools: []harness.Tool{&counter{}}}); err == nil {
		t.Fatal("nameless tool accepted")
	}
}

// The model sees exactly the allowlist, and a call outside it never runs.
func TestOnlyListedToolsExist(t *testing.T) {
	listed := &counter{name: "listed"}
	p := &scripted{calls: []harness.ToolUse{call("listed"), call("exec")}}
	a := newAgent(t, harness.Options{Provider: p, Tools: []harness.Tool{listed}})

	if _, err := a.Handle(context.Background(), "s", "hi"); err != nil {
		t.Fatal(err)
	}
	if got := p.seen[0]; len(got) != 1 || got[0].Name != "listed" {
		t.Fatalf("model was offered %v, want only [listed]", got)
	}
	if listed.count() != 1 {
		t.Fatalf("listed tool ran %d times, want 1", listed.count())
	}
	out := p.outcomes()
	if len(out) != 2 || !out[1].IsError || !strings.Contains(out[1].Content, "unknown tool") {
		t.Fatalf("unlisted call was not refused: %+v", out)
	}
}

func TestNoToolsMeansNoTools(t *testing.T) {
	p := &scripted{calls: []harness.ToolUse{call("read_file")}}
	a := newAgent(t, harness.Options{Provider: p})
	if _, err := a.Handle(context.Background(), "s", "hi"); err != nil {
		t.Fatal(err)
	}
	if len(p.seen[0]) != 0 {
		t.Fatalf("model was offered tools: %v", p.seen[0])
	}
	if out := p.outcomes(); len(out) != 1 || !out[0].IsError {
		t.Fatalf("call with no tools was not refused: %+v", out)
	}
}

// A gate that denies everything (for example, no valid grant) keeps every
// tool from running, and the refusal is in the log.
func TestGateDenyStopsEveryTool(t *testing.T) {
	a1, a2 := &counter{name: "a"}, &counter{name: "b"}
	p := &scripted{calls: []harness.ToolUse{call("a"), call("b")}}
	dir := t.TempDir()
	a := newAgent(t, harness.Options{DataDir: dir, Provider: p, Tools: []harness.Tool{a1, a2},
		Gate: func(string, map[string]any) (harness.Decision, string) { return harness.Deny, "no grant" }})
	if _, err := a.Handle(context.Background(), "s", "hi"); err != nil {
		t.Fatal(err)
	}
	if a1.count()+a2.count() != 0 {
		t.Fatal("a tool ran despite Deny")
	}
	rep, err := harness.Replay(dir, "s")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rep, "no grant") {
		t.Fatalf("deny reason missing from replay:\n%s", rep)
	}
}

func TestUnknownDecisionFailsClosed(t *testing.T) {
	c := &counter{name: "a"}
	p := &scripted{calls: []harness.ToolUse{call("a")}}
	a := newAgent(t, harness.Options{Provider: p, Tools: []harness.Tool{c},
		Gate: func(string, map[string]any) (harness.Decision, string) { return "maybe", "" }})
	if _, err := a.Handle(context.Background(), "s", "hi"); err != nil {
		t.Fatal(err)
	}
	if c.count() != 0 {
		t.Fatal("tool ran on an unknown decision")
	}
}

func TestAskNeedsAnApprover(t *testing.T) {
	ask := func(string, map[string]any) (harness.Decision, string) { return harness.Ask, "check" }
	for _, tc := range []struct {
		name string
		ap   harness.Approver
		want int
	}{{"no approver", nil, 0}, {"approver says no", answer(false), 0}, {"approver says yes", answer(true), 1}} {
		t.Run(tc.name, func(t *testing.T) {
			c := &counter{name: "a"}
			p := &scripted{calls: []harness.ToolUse{call("a")}}
			a := newAgent(t, harness.Options{Provider: p, Tools: []harness.Tool{c}, Gate: ask, Approver: tc.ap})
			if _, err := a.Handle(context.Background(), "s", "hi"); err != nil {
				t.Fatal(err)
			}
			if c.count() != tc.want {
				t.Fatalf("ran %d times, want %d", c.count(), tc.want)
			}
		})
	}
}

// A ".." path is clamped inside the workspace, and a planted symlink that
// points outside it is refused.
func TestWorkspaceToolsStayInTheJail(t *testing.T) {
	base := t.TempDir()
	ws := filepath.Join(base, "ws")
	outside := filepath.Join(base, "outside")
	for _, d := range []string{ws, outside} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(ws, "link")); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	p := &scripted{calls: []harness.ToolUse{
		{ID: "1", Name: "write_file", Input: map[string]any{"path": "notes.txt", "content": "hello"}},
		{ID: "2", Name: "read_file", Input: map[string]any{"path": "notes.txt"}},
		{ID: "3", Name: "write_file", Input: map[string]any{"path": "../escape.txt", "content": "x"}},
		{ID: "4", Name: "write_file", Input: map[string]any{"path": "link/escape.txt", "content": "x"}},
	}}
	a := newAgent(t, harness.Options{Provider: p, Tools: harness.WorkspaceTools(ws)})
	if _, err := a.Handle(context.Background(), "s", "hi"); err != nil {
		t.Fatal(err)
	}
	out := p.outcomes()
	if len(out) != 4 {
		t.Fatalf("got %d outcomes", len(out))
	}
	if out[0].IsError || out[1].IsError || !strings.Contains(out[1].Content, "hello") {
		t.Fatalf("workspace write/read failed: %+v", out[:2])
	}
	if _, err := os.Stat(filepath.Join(base, "escape.txt")); err == nil {
		t.Fatal("a .. path wrote outside the workspace")
	}
	if !out[3].IsError {
		t.Fatal("write through a symlink out of the workspace was allowed")
	}
	if _, err := os.Stat(filepath.Join(outside, "escape.txt")); err == nil {
		t.Fatal("file was written through the symlink")
	}
}

func TestRememberUsesTheAgentsMemory(t *testing.T) {
	p := &scripted{calls: []harness.ToolUse{
		{ID: "1", Name: "remember", Input: map[string]any{"note": "likes owls"}},
	}}
	dir := t.TempDir()
	a := newAgent(t, harness.Options{DataDir: dir, Provider: p, Tools: []harness.Tool{harness.RememberTool()}})
	if _, err := a.Handle(context.Background(), "s", "hi"); err != nil {
		t.Fatal(err)
	}
	if out := p.outcomes(); len(out) != 1 || out[0].IsError {
		t.Fatalf("remember failed: %+v", out)
	}
	// The next turn's system prompt carries the note.
	p2 := &scripted{}
	a2 := newAgent(t, harness.Options{DataDir: dir, Provider: p2})
	if _, err := a2.Handle(context.Background(), "s", "again"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(p2.sys, "likes owls") {
		t.Fatalf("remembered note missing from the next prompt: %q", p2.sys)
	}
	if r := harness.RememberTool().Run(context.Background(), map[string]any{"note": "x"}, nil); !r.IsError {
		t.Fatal("unbound remember wrote outside an Agent")
	}
}

func TestEventLogChainVerifies(t *testing.T) {
	dir := t.TempDir()
	p := &scripted{calls: []harness.ToolUse{call("a")}}
	a := newAgent(t, harness.Options{DataDir: dir, Provider: p, Tools: []harness.Tool{&counter{name: "a"}}})
	if _, err := a.Handle(context.Background(), "s", "hi"); err != nil {
		t.Fatal(err)
	}
	st, err := harness.Verify(dir, "s")
	if err != nil {
		t.Fatal(err)
	}
	if !st.Intact() || st.Records == 0 {
		t.Fatalf("chain not intact: %+v", st)
	}
}

func TestSpendCapHalts(t *testing.T) {
	p := &scripted{}
	a := newAgent(t, harness.Options{Provider: p, Limits: harness.Limits{DailyTokens: 1}})
	reply, err := a.Handle(context.Background(), "s", "hi")
	if err != nil {
		t.Fatal(err)
	}
	if len(p.seen) != 0 {
		t.Fatalf("provider was called %d times past the cap; reply %q", len(p.seen), reply)
	}
}
