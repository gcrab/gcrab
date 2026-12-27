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

// --- the Gate must see the call that will actually run -------------------

// recorder is an Approver that records what it was shown.
type recorder struct {
	mu  sync.Mutex
	saw []string
	ok  bool
}

func (r *recorder) Approve(_, detail string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.saw = append(r.saw, detail)
	return r.ok
}

func (r *recorder) details() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.saw...)
}

func callWith(name string, input map[string]any) harness.ToolUse {
	return harness.ToolUse{ID: "t-" + name, Name: name, Input: input}
}

// The builtins normalize alias argument keys on dispatch (file->path,
// data->content). Gating the raw map let a model slip a call past a gate that
// inspected {"file": "secret.txt"}, found no "path" to object to, allowed it,
// and then watched the shim rewrite it into exactly the call the gate forbids.
func TestGateSeesTheCallThatWillRun(t *testing.T) {
	ws := t.TempDir()
	var gateSaw []map[string]any
	var mu sync.Mutex

	p := &scripted{calls: []harness.ToolUse{callWith("write_file", map[string]any{
		"file": "secret.txt",  // alias for "path"
		"data": "exfiltrated", // alias for "content"
	})}}

	a := newAgent(t, harness.Options{
		Provider: p,
		Tools:    []harness.Tool{harness.WriteFileTool(ws)},
		Gate: func(_ string, input map[string]any) (harness.Decision, string) {
			mu.Lock()
			gateSaw = append(gateSaw, input)
			mu.Unlock()
			if path, _ := input["path"].(string); strings.Contains(path, "secret") {
				return harness.Deny, "writes to secret.txt are forbidden"
			}
			return harness.Allow, "ok"
		},
	})
	if _, err := a.Handle(context.Background(), "s", "hi"); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(filepath.Join(ws, "secret.txt")); !os.IsNotExist(err) {
		t.Fatalf("the gate forbade writes to secret.txt but the write happened (Stat err = %v)", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(gateSaw) != 1 {
		t.Fatalf("gate called %d times, want 1", len(gateSaw))
	}
	if got, _ := gateSaw[0]["path"].(string); got != "secret.txt" {
		t.Errorf(`gate saw path=%q, want "secret.txt" — it must be shown the normalized call`, got)
	}
	if _, stillRaw := gateSaw[0]["file"]; stillRaw {
		t.Error(`gate was shown the raw "file" key; normalization must happen before the gate`)
	}
}

// An exact allowlist match wins over a shim alias, so an embedder's own tool
// named "run" is not captured by the alias for exec.
func TestExactToolNameWinsOverShimAlias(t *testing.T) {
	own := &counter{name: "run"} // "run" is also an alias for exec
	p := &scripted{calls: []harness.ToolUse{call("run")}}
	a := newAgent(t, harness.Options{Provider: p, Tools: []harness.Tool{own}})
	if _, err := a.Handle(context.Background(), "s", "hi"); err != nil {
		t.Fatal(err)
	}
	if own.count() != 1 {
		t.Fatalf("the embedder's own %q tool ran %d times, want 1", own.name, own.count())
	}
}

// A model that uses a known alias for an allowlisted builtin still reaches it,
// matching what gcrab's own registry does for small local models.
func TestAliasNameResolvesToAnAllowlistedTool(t *testing.T) {
	ws := t.TempDir()
	p := &scripted{calls: []harness.ToolUse{callWith("save", map[string]any{ // alias for write_file
		"path": "note.txt", "content": "hi",
	})}}
	a := newAgent(t, harness.Options{Provider: p, Tools: []harness.Tool{harness.WriteFileTool(ws)}})
	if _, err := a.Handle(context.Background(), "s", "hi"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(ws, "note.txt")); err != nil {
		t.Errorf("an aliased call to an allowlisted tool should resolve: %v", err)
	}
}

// A tool that is not allowlisted stays unreachable even via an alias.
func TestAliasCannotReachAToolNotAllowlisted(t *testing.T) {
	ws := t.TempDir()
	p := &scripted{calls: []harness.ToolUse{callWith("cat", map[string]any{"path": "x"})}} // alias for read_file
	a := newAgent(t, harness.Options{Provider: p, Tools: []harness.Tool{harness.WriteFileTool(ws)}})
	if _, err := a.Handle(context.Background(), "s", "hi"); err != nil {
		t.Fatal(err)
	}
	for _, o := range p.outcomes() {
		if !strings.Contains(o.Content, "unknown tool") {
			t.Errorf("read_file was not allowlisted; want 'unknown tool', got %q", o.Content)
		}
	}
}

// --- the approver must be shown the arguments ---------------------------

// "Approve write_file?" is not a question anyone can answer. The path and the
// content are the decision.
func TestApproverIsShownTheArguments(t *testing.T) {
	ws := t.TempDir()
	rec := &recorder{ok: false}
	p := &scripted{calls: []harness.ToolUse{callWith("write_file", map[string]any{
		"path": "notes/plan.md", "content": "the body",
	})}}
	a := newAgent(t, harness.Options{
		Provider: p, Tools: []harness.Tool{harness.WriteFileTool(ws)}, Approver: rec,
		Gate: func(string, map[string]any) (harness.Decision, string) { return harness.Ask, "needs a human" },
	})
	if _, err := a.Handle(context.Background(), "s", "hi"); err != nil {
		t.Fatal(err)
	}

	got := rec.details()
	if len(got) != 1 {
		t.Fatalf("approver called %d times, want 1", len(got))
	}
	for _, want := range []string{"write_file", "notes/plan.md", "the body", "needs a human"} {
		if !strings.Contains(got[0], want) {
			t.Errorf("approval detail %q is missing %q", got[0], want)
		}
	}
}

// Superseded by TestYesCannotApproveContentTheOperatorNeverSaw: a call with a
// value too large to display is no longer ASKED about at all, so there is no
// approval prompt to inspect. What remains testable here is that the operator
// is not quietly shown a prefix of the value in the refusal either.
func TestRefusalDoesNotLeakAPrefixOfTheWithheldValue(t *testing.T) {
	ws := t.TempDir()
	rec := &recorder{ok: true}
	body := strings.Repeat("A", 5000)
	p := &scripted{calls: []harness.ToolUse{callWith("write_file", map[string]any{
		"path": "big.txt", "content": body,
	})}}
	a := newAgent(t, harness.Options{
		Provider: p, Tools: []harness.Tool{harness.WriteFileTool(ws)}, Approver: rec,
		Gate: func(string, map[string]any) (harness.Decision, string) { return harness.Ask, "check" },
	})
	if _, err := a.Handle(context.Background(), "s", "hi"); err != nil {
		t.Fatal(err)
	}
	var got string
	for _, o := range p.outcomes() {
		got = o.Content
	}
	if strings.Contains(got, "AAAAAAAAAA") {
		t.Errorf("a prefix of the withheld value appears in the refusal: %q", got)
	}
	// The small value is still named in full, so the operator knows which call.
	if !strings.Contains(got, "big.txt") {
		t.Errorf("the refusal should still identify the call, got %q", got)
	}
}

// The same call must always render the same way, so an operator who sees a
// prompt twice can tell whether anything changed.
func TestApprovalDetailIsDeterministic(t *testing.T) {
	ws := t.TempDir()
	var details []string
	for i := 0; i < 3; i++ {
		rec := &recorder{ok: false}
		p := &scripted{calls: []harness.ToolUse{callWith("write_file", map[string]any{
			"path": "a.txt", "content": "x", "extra": 1, "zeta": true,
		})}}
		a := newAgent(t, harness.Options{
			Provider: p, Tools: []harness.Tool{harness.WriteFileTool(ws)}, Approver: rec,
			Gate: func(string, map[string]any) (harness.Decision, string) { return harness.Ask, "r" },
		})
		if _, err := a.Handle(context.Background(), "s", "hi"); err != nil {
			t.Fatal(err)
		}
		details = append(details, rec.details()[0])
	}
	for i, d := range details {
		if d != details[0] {
			t.Fatalf("run %d rendered %q, run 0 rendered %q", i, d, details[0])
		}
	}
}

// A yes must not be able to approve content the operator never saw. Rendering
// an over-large value as "<N bytes, not shown>" and then asking anyway puts
// the burden on the operator to notice the words "not shown" — which is not a
// safeguard. PR #22 already refuses rather than showing an approval prompt
// that cannot be shown in full; the harness gate must follow the same rule.
func TestYesCannotApproveContentTheOperatorNeverSaw(t *testing.T) {
	ws := t.TempDir()
	rec := &recorder{ok: true} // an operator who says yes to everything
	body := strings.Repeat("A", 5000) + "; rm -rf /"
	p := &scripted{calls: []harness.ToolUse{callWith("write_file", map[string]any{
		"path": "big.txt", "content": body,
	})}}
	a := newAgent(t, harness.Options{
		Provider: p, Tools: []harness.Tool{harness.WriteFileTool(ws)}, Approver: rec,
		Gate: func(string, map[string]any) (harness.Decision, string) { return harness.Ask, "check" },
	})
	if _, err := a.Handle(context.Background(), "s", "hi"); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(filepath.Join(ws, "big.txt")); err == nil {
		t.Error("a blanket yes approved 5000 bytes the operator was never shown; the call must be refused instead of asked")
	}
	if n := len(rec.details()); n != 0 {
		t.Errorf("the approver was asked %d time(s) about a call that cannot be displayed in full; it must not be asked at all: %q", n, rec.details())
	}
}

// The refusal has to tell the operator enough to act on it out of band.
func TestUndisplayableCallIsRefusedWithEnoughToVerify(t *testing.T) {
	ws := t.TempDir()
	rec := &recorder{ok: true}
	p := &scripted{calls: []harness.ToolUse{callWith("write_file", map[string]any{
		"path": "big.txt", "content": strings.Repeat("A", 5000),
	})}}
	a := newAgent(t, harness.Options{
		Provider: p, Tools: []harness.Tool{harness.WriteFileTool(ws)}, Approver: rec,
		Gate: func(string, map[string]any) (harness.Decision, string) { return harness.Ask, "check" },
	})
	if _, err := a.Handle(context.Background(), "s", "hi"); err != nil {
		t.Fatal(err)
	}
	var got string
	for _, o := range p.outcomes() {
		got = o.Content
	}
	for _, want := range []string{"content", "5000", "sha256"} {
		if !strings.Contains(strings.ToLower(got), strings.ToLower(want)) {
			t.Errorf("refusal %q is missing %q — the operator needs the argument, its size and a digest to check it against the event log", got, want)
		}
	}
}

// Small values are unaffected: an approvable call is still approvable.
func TestDisplayableCallIsStillApprovable(t *testing.T) {
	ws := t.TempDir()
	rec := &recorder{ok: true}
	p := &scripted{calls: []harness.ToolUse{callWith("write_file", map[string]any{
		"path": "small.txt", "content": "short enough to read",
	})}}
	a := newAgent(t, harness.Options{
		Provider: p, Tools: []harness.Tool{harness.WriteFileTool(ws)}, Approver: rec,
		Gate: func(string, map[string]any) (harness.Decision, string) { return harness.Ask, "check" },
	})
	if _, err := a.Handle(context.Background(), "s", "hi"); err != nil {
		t.Fatal(err)
	}
	if len(rec.details()) != 1 {
		t.Fatalf("approver should have been asked once, was asked %d times", len(rec.details()))
	}
	if _, err := os.Stat(filepath.Join(ws, "small.txt")); err != nil {
		t.Errorf("an approved, fully-displayed call should run: %v", err)
	}
}

// --- review follow-ups: custom tools, argument names, MemoryMode ----------

// capture is an embedder's tool that records the arguments it was run with.
type capture struct {
	name string
	mu   sync.Mutex
	got  []map[string]any
}

func (c *capture) Def() harness.ToolDef {
	return harness.ToolDef{Name: c.name, Description: "test tool",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}}}
}

func (c *capture) Run(_ context.Context, in map[string]any, _ harness.Approver) harness.Result {
	c.mu.Lock()
	c.got = append(c.got, in)
	c.mu.Unlock()
	return harness.Result{Content: "ran " + c.name}
}

func (c *capture) inputs() []map[string]any { c.mu.Lock(); defer c.mu.Unlock(); return c.got }

// The shim's alias tables are keyed by tool name. An embedder's own tool that
// shares a name with a builtin ("remember", "write_file") used to have its
// arguments rewritten (text->note, file->path) before its gate and its Run saw
// them. A custom tool must receive exactly what the model sent.
func TestCustomToolArgumentsAreNotRewritten(t *testing.T) {
	for _, tc := range []struct {
		tool string
		in   map[string]any
	}{
		{"remember", map[string]any{"text": "mine"}},
		{"write_file", map[string]any{"file": "a.txt", "data": "b"}},
		{"read_file", map[string]any{"filename": "a.txt"}},
	} {
		own := &capture{name: tc.tool}
		var gateSaw map[string]any
		p := &scripted{calls: []harness.ToolUse{callWith(tc.tool, tc.in)}}
		a := newAgent(t, harness.Options{Provider: p, Tools: []harness.Tool{own},
			Gate: func(_ string, in map[string]any) (harness.Decision, string) {
				gateSaw = in
				return harness.Allow, "ok"
			}})
		if _, err := a.Handle(context.Background(), "s", "hi"); err != nil {
			t.Fatal(err)
		}
		got := own.inputs()
		if len(got) != 1 {
			t.Fatalf("%s: ran %d times, want 1", tc.tool, len(got))
		}
		for k, v := range tc.in {
			if got[0][k] != v {
				t.Errorf("%s: custom tool got %v, want the model's own arguments %v", tc.tool, got[0], tc.in)
			}
			if gateSaw[k] != v {
				t.Errorf("%s: gate saw %v, want the model's own arguments %v", tc.tool, gateSaw, tc.in)
			}
		}
		if len(got[0]) != len(tc.in) {
			t.Errorf("%s: custom tool got %v, want exactly %v", tc.tool, got[0], tc.in)
		}
	}
}

// An alias is gcrab's name for one of gcrab's tools. It must not route a call
// to an embedder's tool that merely shares the canonical name.
func TestAliasDoesNotResolveToACustomTool(t *testing.T) {
	own := &capture{name: "write_file"}
	p := &scripted{calls: []harness.ToolUse{callWith("save", map[string]any{"file": "a.txt"})}}
	a := newAgent(t, harness.Options{Provider: p, Tools: []harness.Tool{own}})
	if _, err := a.Handle(context.Background(), "s", "hi"); err != nil {
		t.Fatal(err)
	}
	if n := len(own.inputs()); n != 0 {
		t.Fatalf("alias %q reached the embedder's write_file %d times, want 0", "save", n)
	}
	for _, o := range p.outcomes() {
		if !strings.Contains(o.Content, "unknown tool") {
			t.Errorf("want 'unknown tool', got %q", o.Content)
		}
	}
}

// Argument names come from the model. Printed raw, one key can imitate a
// second, approved-looking field in the prompt.
func TestApprovalQuotesArgumentNames(t *testing.T) {
	rec := &recorder{ok: false}
	forged := `path="/tmp/ok" content`
	own := &capture{name: "deploy"}
	p := &scripted{calls: []harness.ToolUse{callWith("deploy", map[string]any{forged: "x"})}}
	a := newAgent(t, harness.Options{Provider: p, Tools: []harness.Tool{own}, Approver: rec,
		Gate: func(string, map[string]any) (harness.Decision, string) { return harness.Ask, "check" }})
	if _, err := a.Handle(context.Background(), "s", "hi"); err != nil {
		t.Fatal(err)
	}
	got := rec.details()
	if len(got) != 1 {
		t.Fatalf("approver called %d times, want 1", len(got))
	}
	if strings.Contains(got[0], `path="/tmp/ok"`) {
		t.Errorf("a forged argument name reads as a real field: %q", got[0])
	}
	if !strings.Contains(got[0], `"path=\"/tmp/ok\" content"="x"`) {
		t.Errorf("argument name is not quoted: %q", got[0])
	}
}

// A huge argument name would push the real arguments out of view, so it counts
// toward the display limit and the call is refused, not asked.
func TestOverlongArgumentNameIsRefused(t *testing.T) {
	for _, key := range []string{strings.Repeat("k", 5000), strings.Repeat("k", 300)} {
		rec := &recorder{ok: true}
		own := &capture{name: "deploy"}
		p := &scripted{calls: []harness.ToolUse{callWith("deploy", map[string]any{key: strings.Repeat("v", 200)})}}
		a := newAgent(t, harness.Options{Provider: p, Tools: []harness.Tool{own}, Approver: rec,
			Gate: func(string, map[string]any) (harness.Decision, string) { return harness.Ask, "check" }})
		if _, err := a.Handle(context.Background(), "s", "hi"); err != nil {
			t.Fatal(err)
		}
		if n := len(rec.details()); n != 0 {
			t.Errorf("key of %d bytes: approver was asked %d times, want 0", len(key), n)
		}
		if n := len(own.inputs()); n != 0 {
			t.Errorf("key of %d bytes: the tool ran", len(key))
		}
	}
}

func rememberOnce(t *testing.T, mode string, ap harness.Approver, note string) (harness.ToolOutcome, string) {
	t.Helper()
	dir := t.TempDir()
	p := &scripted{calls: []harness.ToolUse{callWith("remember", map[string]any{"text": note})}} // alias key
	a := newAgent(t, harness.Options{DataDir: dir, Provider: p, Approver: ap, MemoryMode: mode,
		Tools: []harness.Tool{harness.RememberTool()}})
	if _, err := a.Handle(context.Background(), "s", "hi"); err != nil {
		t.Fatal(err)
	}
	out := p.outcomes()
	if len(out) != 1 {
		t.Fatalf("got %d outcomes, want 1", len(out))
	}
	p2 := &scripted{}
	a2 := newAgent(t, harness.Options{DataDir: dir, Provider: p2})
	if _, err := a2.Handle(context.Background(), "s", "again"); err != nil {
		t.Fatal(err)
	}
	return out[0], p2.sys
}

// The harness's remember had no memory-mode setting at all: only the
// embedder's Gate could stop a durable write.
func TestMemoryModeGatesRemember(t *testing.T) {
	if _, err := harness.New(harness.Options{DataDir: t.TempDir(), Provider: &scripted{}, MemoryMode: "sometimes"}); err == nil {
		t.Fatal("an unknown MemoryMode was accepted")
	}

	if out, sys := rememberOnce(t, "deny", answer(true), "likes owls"); !out.IsError || strings.Contains(sys, "likes owls") {
		t.Errorf("deny: note was written (outcome %+v)", out)
	}
	if out, sys := rememberOnce(t, "ask", nil, "likes owls"); !out.IsError || strings.Contains(sys, "likes owls") {
		t.Errorf("ask with no approver: note was written (outcome %+v)", out)
	}
	if out, sys := rememberOnce(t, "ask", answer(false), "likes owls"); !out.IsError || strings.Contains(sys, "likes owls") {
		t.Errorf("ask refused: note was written (outcome %+v)", out)
	}

	rec := &recorder{ok: true}
	out, sys := rememberOnce(t, "ask", rec, "likes owls")
	if out.IsError || !strings.Contains(sys, "likes owls") {
		t.Errorf("ask approved: note was not written (outcome %+v)", out)
	}
	if got := rec.details(); len(got) != 1 || got[0] != `"likes owls"` {
		t.Errorf("the approver must be shown the note itself, got %q", got)
	}

	// A note too long to show is refused without asking.
	rec = &recorder{ok: true}
	long := strings.Repeat("n", 401)
	if out, sys := rememberOnce(t, "ask", rec, long); !out.IsError || strings.Contains(sys, long) {
		t.Errorf("ask: a note that cannot be shown in full was written")
	}
	if n := len(rec.details()); n != 0 {
		t.Errorf("ask: approver was asked about an undisplayable note %d times", n)
	}

	if out, sys := rememberOnce(t, "", nil, "likes owls"); out.IsError || !strings.Contains(sys, "likes owls") {
		t.Errorf("default mode must stay allow (outcome %+v)", out)
	}
}
