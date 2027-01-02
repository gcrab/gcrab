package harness_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gcrab/gcrab/harness"
	"github.com/gcrab/gcrab/internal/provider"
)

// optsSeen records the per-call options and messages each call carried.
type optsSeen struct {
	mu    sync.Mutex
	opts  []provider.CallOptions
	msgs  [][]harness.Message
	sys   []string
	reply func(n int) *harness.Response
}

func (o *optsSeen) Name() string { return "opts" }

func (o *optsSeen) Chat(ctx context.Context, system string, msgs []harness.Message, _ []harness.ToolDef, _ int) (*harness.Response, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.opts = append(o.opts, provider.CallOptionsFrom(ctx))
	o.msgs = append(o.msgs, append([]harness.Message(nil), msgs...))
	o.sys = append(o.sys, system)
	if o.reply != nil {
		return o.reply(len(o.opts)), nil
	}
	return &harness.Response{Text: "ok", StopReason: "end_turn", InputTokens: 100, OutputTokens: 10, Model: "claude-haiku-5-5"}, nil
}

func TestTurnRouteAndOverrides(t *testing.T) {
	p := &optsSeen{}
	a := newAgent(t, harness.Options{Provider: p, Model: "claude-sonnet-5-6", Routes: map[string]harness.Route{
		"easy": {Model: "claude-haiku-5-5", Effort: "low", Fallbacks: []string{"claude-sonnet-5-6"}},
	}})
	rep, err := a.Turn(context.Background(), "s1", "hi", harness.TurnOptions{Route: "easy", System: "per-turn prompt"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	o := p.opts[0]
	if o.Model != "claude-haiku-5-5" || o.Effort != "low" || len(o.Fallbacks) != 1 {
		t.Errorf("call options = %+v", o)
	}
	if p.sys[0] != "per-turn prompt" {
		t.Errorf("system = %q", p.sys[0])
	}
	if rep.Usage.Calls != 1 || rep.Usage.Models[0] != "claude-haiku-5-5" || rep.Usage.USD <= 0 {
		t.Errorf("usage = %+v", rep.Usage)
	}
	if _, err := a.Turn(context.Background(), "s1", "hi", harness.TurnOptions{Route: "nope"}, nil); err == nil {
		t.Error("an unknown route was accepted")
	}
	if _, err := a.Turn(context.Background(), "s1", "hi", harness.TurnOptions{Effort: "extreme"}, nil); err == nil {
		t.Error("a bad effort was accepted")
	}
}

func TestRouteValidatedAtNew(t *testing.T) {
	_, err := harness.New(harness.Options{DataDir: t.TempDir(), Provider: &optsSeen{},
		Routes: map[string]harness.Route{"x": {Effort: "low"}}})
	if err == nil {
		t.Fatal("a route with no model was accepted")
	}
}

func TestTurnPicturesReachProviderNotLog(t *testing.T) {
	p := &optsSeen{}
	a := newAgent(t, harness.Options{Provider: p, Model: "claude-sonnet-5-6"})
	img := harness.Image{MediaType: "image/png", Data: []byte("SECRET-PIXELS")}
	if _, err := a.Turn(context.Background(), "s1", "what is this", harness.TurnOptions{Images: []harness.Image{img}}, nil); err != nil {
		t.Fatal(err)
	}
	last := p.msgs[0][len(p.msgs[0])-1]
	if len(last.Images) != 1 {
		t.Fatalf("picture not sent: %+v", last)
	}
	b, _ := os.ReadFile(filepath.Join(a.DataDir(), "sessions", "s1.jsonl"))
	if strings.Contains(string(b), "SECRET-PIXELS") || !strings.Contains(string(b), "image_sha256") {
		t.Errorf("log holds the picture or no digest: %s", b)
	}
	// The next turn does not resend it.
	if _, err := a.Turn(context.Background(), "s1", "thanks", harness.TurnOptions{}, nil); err != nil {
		t.Fatal(err)
	}
	for _, m := range p.msgs[1] {
		if len(m.Images) > 0 {
			t.Error("picture resent on a later turn")
		}
	}
}

func TestTurnSpendCapStopsBeforeCall(t *testing.T) {
	c := &counter{name: "build"}
	p := &optsSeen{reply: func(n int) *harness.Response {
		return &harness.Response{StopReason: "tool_use", InputTokens: 50000, OutputTokens: 1000,
			ToolUses: []harness.ToolUse{call("build")}}
	}}
	a := newAgent(t, harness.Options{Provider: p, Model: "claude-sonnet-5-6", Tools: []harness.Tool{c}, MaxToolTurns: 8})
	rep, err := a.Turn(context.Background(), "s1", "build it", harness.TurnOptions{MaxUSD: 0.15}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// 50k input at $2/M is about $0.11 a call. The pre-call check uses the
	// estimate, so the second call goes ahead; with $0.22 used, the third is
	// stopped before it is made.
	if len(p.opts) != 2 || rep.Usage.Stopped == "" || !strings.Contains(rep.Text, "spend cap") {
		t.Fatalf("calls=%d usage=%+v text=%q", len(p.opts), rep.Usage, rep.Text)
	}
}

func TestTurnTokenCap(t *testing.T) {
	p := &optsSeen{}
	a := newAgent(t, harness.Options{Provider: p})
	rep, err := a.Turn(context.Background(), "s1", "hi", harness.TurnOptions{MaxTokens: 5}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.opts) != 0 || rep.Usage.Stopped == "" {
		t.Fatalf("calls=%d usage=%+v", len(p.opts), rep.Usage)
	}
}

func TestRefusalDoesNotRunTools(t *testing.T) {
	c := &counter{name: "build"}
	p := &optsSeen{reply: func(int) *harness.Response {
		return &harness.Response{StopReason: "refusal", ToolUses: []harness.ToolUse{call("build")}}
	}}
	a := newAgent(t, harness.Options{Provider: p, Tools: []harness.Tool{c}})
	if _, err := a.Turn(context.Background(), "s1", "x", harness.TurnOptions{}, nil); err != nil {
		t.Fatal(err)
	}
	if c.count() != 0 {
		t.Fatal("a tool ran after a refusal")
	}
}

func TestRawTurnCarriedInLoop(t *testing.T) {
	c := &counter{name: "build"}
	p := &optsSeen{reply: func(n int) *harness.Response {
		if n == 1 {
			return &harness.Response{StopReason: "tool_use", ToolUses: []harness.ToolUse{call("build")},
				Raw: json.RawMessage(`[{"type":"thinking","signature":"s"},{"type":"tool_use","id":"t-build","name":"build","input":{}}]`)}
		}
		return &harness.Response{Text: "done", StopReason: "end_turn"}
	}}
	a := newAgent(t, harness.Options{Provider: p, Tools: []harness.Tool{c}})
	if _, err := a.Turn(context.Background(), "s1", "x", harness.TurnOptions{}, nil); err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, m := range p.msgs[1] {
		if m.Role == "assistant" && strings.Contains(string(m.Raw), `"signature":"s"`) {
			found = true
		}
	}
	if !found {
		t.Fatal("the assistant turn's raw content was not carried into the next call")
	}
}

func TestPerTurnTools(t *testing.T) {
	agentTool, turnTool := &counter{name: "agent_tool"}, &counter{name: "turn_tool"}
	p := &optsSeen{reply: func(n int) *harness.Response {
		if n == 1 {
			return &harness.Response{StopReason: "tool_use", ToolUses: []harness.ToolUse{call("agent_tool"), call("turn_tool")}}
		}
		return &harness.Response{Text: "done", StopReason: "end_turn"}
	}}
	a := newAgent(t, harness.Options{Provider: p, Tools: []harness.Tool{agentTool}})
	if _, err := a.Turn(context.Background(), "s1", "x", harness.TurnOptions{Tools: []harness.Tool{turnTool}}, nil); err != nil {
		t.Fatal(err)
	}
	if agentTool.count() != 0 || turnTool.count() != 1 {
		t.Fatalf("agent tool ran %d, turn tool ran %d", agentTool.count(), turnTool.count())
	}
}

func TestCompleteStateless(t *testing.T) {
	p := &optsSeen{}
	a := newAgent(t, harness.Options{Provider: p, Model: "claude-sonnet-5-6"})
	rep, err := a.Complete(context.Background(), "story", "tell stories", []harness.Message{
		{Role: "user", Text: "once"}, {Role: "assistant", Text: "upon"}, {Role: "user", Text: "a time"},
	}, harness.TurnOptions{JSONSchema: map[string]any{"type": "object"}})
	if err != nil || rep.Text != "ok" || rep.Usage.Calls != 1 {
		t.Fatalf("rep=%+v err=%v", rep, err)
	}
	if len(p.msgs[0]) != 3 || p.opts[0].JSONSchema == nil || p.sys[0] != "tell stories" {
		t.Fatalf("sent %+v %+v", p.msgs[0], p.opts[0])
	}
	// A complete call never becomes turn history.
	if _, err := a.Turn(context.Background(), "story", "next", harness.TurnOptions{}, nil); err != nil {
		t.Fatal(err)
	}
	if n := len(p.msgs[1]); n != 1 {
		t.Fatalf("turn after complete saw %d messages", n)
	}
	if _, err := a.Complete(context.Background(), "s", "", []harness.Message{{Role: "assistant", Text: "x"}}, harness.TurnOptions{}); err == nil {
		t.Error("messages ending with an assistant turn were accepted")
	}
}

func TestDeleteSessionAndPrune(t *testing.T) {
	p := &optsSeen{}
	a := newAgent(t, harness.Options{Provider: p})
	for _, s := range []string{"user-1", "user-2"} {
		if _, err := a.Turn(context.Background(), s, "hi", harness.TurnOptions{}, nil); err != nil {
			t.Fatal(err)
		}
	}
	notes := filepath.Join(a.DataDir(), "memory", "user-1")
	if err := os.MkdirAll(notes, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(notes, "n.md"), []byte("likes robots"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := a.DeleteSession("user-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(a.DataDir(), "sessions", "user-1.jsonl")); !os.IsNotExist(err) {
		t.Error("log still there")
	}
	if _, err := os.Stat(notes); !os.IsNotExist(err) {
		t.Error("memory still there")
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(filepath.Join(a.DataDir(), "sessions", "user-2.jsonl"), old, old); err != nil {
		t.Fatal(err)
	}
	gone, err := a.Prune(24 * time.Hour)
	if err != nil || len(gone) != 1 || gone[0] != "user-2" {
		t.Fatalf("pruned %v err %v", gone, err)
	}
}
