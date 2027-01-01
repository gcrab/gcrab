package harness_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gcrab/gcrab/harness"
	"github.com/gcrab/gcrab/internal/provider"
)

func candidates() []harness.ValueModel {
	return []harness.ValueModel{
		{Model: "claude-haiku-5-5", Score: 60, Effort: "low"},
		{Model: "claude-sonnet-5-6", Score: 80},
		{Model: "claude-opus-5-6", Score: 90},
		{Model: "claude-fable-5-2", Score: 100},
	}
}

func TestValuePick(t *testing.T) {
	v := &harness.ValueRouting{Models: candidates()}
	a := newAgent(t, harness.Options{Provider: &optsSeen{}, ValueRouting: v})
	_ = a
	cases := map[string]string{
		"easy":   "claude-haiku-5-5 low [claude-sonnet-5-6 claude-opus-5-6]",
		"medium": "claude-sonnet-5-6  [claude-opus-5-6 claude-fable-5-2]",
		"hard":   "claude-opus-5-6  [claude-fable-5-2]",
	}
	for label, want := range cases {
		r, err := v.Pick(label)
		if err != nil {
			t.Fatal(err)
		}
		got := r.Model + " " + r.Effort + " [" + strings.Join(r.Fallbacks, " ") + "]"
		if got != want {
			t.Errorf("%s: got %q, want %q", label, got, want)
		}
	}
	if _, err := v.Pick("impossible"); err == nil {
		t.Error("an unknown label was accepted")
	}
}

func TestValuePriceOverrideChangesPick(t *testing.T) {
	ms := candidates()
	ms[2].InputUSDPerMTok, ms[2].OutputUSDPerMTok = 0.5, 1 // a cheap deal on opus
	v := &harness.ValueRouting{Models: ms}
	newAgent(t, harness.Options{Provider: &optsSeen{}, ValueRouting: v})
	r, _ := v.Pick("medium")
	if r.Model != "claude-opus-5-6" {
		t.Fatalf("medium picked %s", r.Model)
	}
}

func TestValueRoutingValidated(t *testing.T) {
	bad := []*harness.ValueRouting{
		{},
		{Models: []harness.ValueModel{{Model: "m", Score: 0}}},
		{Models: []harness.ValueModel{{Model: "m", Score: 1}, {Model: "m", Score: 2}}},
		{Models: candidates(), Thresholds: map[string]float64{"easy": 1.5}},
	}
	for i, v := range bad {
		if _, err := harness.New(harness.Options{DataDir: t.TempDir(), Provider: &optsSeen{}, ValueRouting: v}); err == nil {
			t.Errorf("case %d accepted", i)
		}
	}
}

func TestValueScoresFileReload(t *testing.T) {
	f := filepath.Join(t.TempDir(), "scores.json")
	write := func(s string, at time.Time) {
		if err := os.WriteFile(f, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(f, at, at)
	}
	now := time.Now()
	write(`{"models":[{"model":"claude-haiku-5-5","score":50},{"model":"claude-sonnet-5-6","score":100}]}`, now.Add(-time.Hour))
	v := &harness.ValueRouting{ScoresFile: f}
	newAgent(t, harness.Options{Provider: &optsSeen{}, ValueRouting: v})
	if r, _ := v.Pick("easy"); r.Model != "claude-sonnet-5-6" {
		t.Fatalf("easy picked %s with haiku at 50%%", r.Model)
	}
	write(`{"models":[{"model":"claude-haiku-5-5","score":70},{"model":"claude-sonnet-5-6","score":100}]}`, now)
	if r, _ := v.Pick("easy"); r.Model != "claude-haiku-5-5" {
		t.Fatalf("new scores not read: %s", r.Model)
	}
	write(`not json`, now.Add(time.Hour))
	if r, err := v.Pick("easy"); err != nil || r.Model != "claude-haiku-5-5" {
		t.Fatalf("a broken file dropped the last good scores: %v %v", r, err)
	}
}

func TestDifficultyTurnStepsUp(t *testing.T) {
	p := &optsSeen{reply: func(int) *harness.Response {
		return &harness.Response{Text: "ok", StopReason: "end_turn", InputTokens: 10, OutputTokens: 2, Model: "claude-sonnet-5-6",
			Earlier: []provider.CallUsage{{Model: "claude-haiku-5-5", Input: 1000, Output: 10}}}
	}}
	a := newAgent(t, harness.Options{Provider: p, ValueRouting: &harness.ValueRouting{Models: candidates()}})
	rep, err := a.Turn(context.Background(), "s", "hi", harness.TurnOptions{Difficulty: "easy"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	o := p.opts[0]
	if o.Model != "claude-haiku-5-5" || !o.StepUp || len(o.Fallbacks) != 2 {
		t.Fatalf("call options = %+v", o)
	}
	// The refused haiku attempt was billed and is counted.
	if rep.Usage.Calls != 2 || rep.Usage.Input != 1010 || strings.Join(rep.Usage.Models, ",") != "claude-haiku-5-5,claude-sonnet-5-6" {
		t.Fatalf("usage = %+v", rep.Usage)
	}
	if _, err := a.Turn(context.Background(), "s", "hi", harness.TurnOptions{Difficulty: "easy", Route: "x"}, nil); err == nil {
		t.Error("a route and a difficulty together were accepted")
	}
}
