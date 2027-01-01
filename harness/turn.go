package harness

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gcrab/gcrab/internal/budget"
	"github.com/gcrab/gcrab/internal/ctxbudget"
	"github.com/gcrab/gcrab/internal/eventlog"
	"github.com/gcrab/gcrab/internal/kernel"
	"github.com/gcrab/gcrab/internal/provider"
)

type (
	// Image is a picture sent with a user message (PNG, JPEG, GIF or WebP).
	Image = provider.Image
	// Usage is what one turn or call used and how it ended.
	Usage = kernel.TurnReport
)

// Route is a named set of model settings. A caller picks one per turn, so the
// choice of model lives in one place and every caller gets the same mapping.
type Route struct {
	Model           string   `json:"model"`
	Effort          string   `json:"effort,omitempty"`   // low, medium, high, xhigh, max
	Thinking        string   `json:"thinking,omitempty"` // "" or "adaptive"
	MaxOutputTokens int      `json:"max_output_tokens,omitempty"`
	Fallbacks       []string `json:"fallbacks,omitempty"` // tried in order on an upstream failure
}

var validEffort = map[string]bool{"": true, "low": true, "medium": true, "high": true, "xhigh": true, "max": true}

func (r Route) validate() error {
	if strings.TrimSpace(r.Model) == "" {
		return errors.New("model is required")
	}
	if !validEffort[r.Effort] {
		return fmt.Errorf("effort %q is not low, medium, high, xhigh or max", r.Effort)
	}
	if r.Thinking != "" && r.Thinking != "adaptive" {
		return fmt.Errorf("thinking %q is not adaptive", r.Thinking)
	}
	if r.MaxOutputTokens < 0 {
		return errors.New("max_output_tokens is negative")
	}
	return nil
}

// TurnOptions adjust one turn or call. Every field is optional.
type TurnOptions struct {
	// Route picks a named Route. Difficulty instead has ValueRouting pick
	// the model (one or the other, not both). Model, Effort and Thinking,
	// when set, override what either picked.
	Route      string
	Difficulty string
	Model      string
	Effort     string
	Thinking   string
	// JSONSchema constrains the reply to JSON matching the schema.
	JSONSchema map[string]any
	// Images go with the user's message. They reach the provider only; the
	// event log records their count, types and SHA-256 digests.
	Images []Image
	// OnText streams the reply: it is called with each piece of text.
	OnText func(delta string)
	// NoCache turns prompt caching off.
	NoCache bool
	// System, when set, replaces the agent's system prompt for this turn.
	System string
	// Tools, when non-nil, is the complete allowlist for this turn in place
	// of Options.Tools. The agent's Gate still runs before every call.
	// Complete ignores it (a single call has no tools).
	Tools []Tool

	// MaxOutputTokens overrides the agent's setting. MaxToolTurns can only
	// lower it.
	MaxOutputTokens int
	MaxToolTurns    int
	// MaxUSD and MaxTokens cap this one turn, on top of the agent's daily
	// and session caps. 0 means no per-turn cap.
	MaxUSD    float64
	MaxTokens int
}

// ErrBadOptions wraps every error about a turn's options (an unknown route
// or difficulty, a bad effort, a negative limit), so a caller can tell its
// own mistake from an upstream failure.
var ErrBadOptions = errors.New("harness: bad turn options")

// Reply is a turn's answer and what it used.
type Reply struct {
	Text  string
	Usage Usage
}

// resolve turns TurnOptions into the kernel's per-turn options.
func (a *Agent) resolve(o TurnOptions) (kernel.TurnOptions, error) {
	kt, err := a.resolveOpts(o)
	if err != nil {
		return kt, fmt.Errorf("%w: %w", ErrBadOptions, err)
	}
	return kt, nil
}

func (a *Agent) resolveOpts(o TurnOptions) (kernel.TurnOptions, error) {
	var r Route
	stepUp := false
	switch {
	case o.Route != "" && o.Difficulty != "":
		return kernel.TurnOptions{}, errors.New("harness: give a route or a difficulty, not both")
	case o.Route != "":
		var ok bool
		if r, ok = a.routes[o.Route]; !ok {
			return kernel.TurnOptions{}, fmt.Errorf("harness: no route named %q", o.Route)
		}
	case o.Difficulty != "":
		if a.value == nil {
			return kernel.TurnOptions{}, errors.New("harness: difficulty given but no value routing is configured")
		}
		var err error
		if r, err = a.value.Pick(o.Difficulty); err != nil {
			return kernel.TurnOptions{}, fmt.Errorf("harness: %w", err)
		}
		stepUp = true
	}
	if o.Model != "" {
		r.Model = o.Model
	}
	if o.Effort != "" {
		r.Effort = o.Effort
	}
	if o.Thinking != "" {
		r.Thinking = o.Thinking
	}
	if !validEffort[r.Effort] {
		return kernel.TurnOptions{}, fmt.Errorf("harness: effort %q is not low, medium, high, xhigh or max", r.Effort)
	}
	if r.Thinking != "" && r.Thinking != "adaptive" {
		return kernel.TurnOptions{}, fmt.Errorf("harness: thinking %q is not adaptive", r.Thinking)
	}
	if o.MaxUSD < 0 || o.MaxTokens < 0 || o.MaxOutputTokens < 0 || o.MaxToolTurns < 0 {
		return kernel.TurnOptions{}, errors.New("harness: limits must not be negative")
	}
	maxOut := o.MaxOutputTokens
	if maxOut == 0 {
		maxOut = r.MaxOutputTokens
	}
	var set kernel.ToolRunner
	if o.Tools != nil {
		ts, err := newToolSet(o.Tools, a.gate, a.mem, a.memMax, a.memMode)
		if err != nil {
			return kernel.TurnOptions{}, err
		}
		set = ts
	}
	return kernel.TurnOptions{
		System: o.System,
		Tools:  set,
		Call: provider.CallOptions{
			Model: r.Model, Fallbacks: r.Fallbacks, Effort: r.Effort, Thinking: r.Thinking,
			JSONSchema: o.JSONSchema, NoCache: o.NoCache, OnText: o.OnText,
			StepUp: stepUp,
		},
		Images:          o.Images,
		MaxOutputTokens: maxOut,
		MaxToolTurns:    o.MaxToolTurns,
		MaxUSD:          o.MaxUSD,
		MaxTokens:       o.MaxTokens,
	}, nil
}

// Turn runs one user message through the loop with per-turn options and
// returns the reply with what it used. A nil ap refuses every Ask.
func (a *Agent) Turn(ctx context.Context, session, userText string, o TurnOptions, ap Approver) (Reply, error) {
	kt, err := a.resolve(o)
	if err != nil {
		return Reply{}, err
	}
	var rep kernel.TurnReport
	kt.Report = &rep
	if ap == nil {
		ap = refuseAll{}
	}
	text, err := a.k.HandleWithApprover(kernel.WithTurnOptions(ctx, kt), session, userText, ap)
	return Reply{Text: text, Usage: rep}, err
}

// Complete makes one model call with no tools and no stored history: the
// caller sends the whole conversation in msgs, which must end with a user
// turn. It goes through the same spend caps as a turn and is written to the
// session's event log (as a provider request and response, so it never
// becomes part of that session's turn history).
func (a *Agent) Complete(ctx context.Context, session, system string, msgs []Message, o TurnOptions) (Reply, error) {
	if len(msgs) == 0 || msgs[len(msgs)-1].Role != "user" {
		return Reply{}, errors.New("harness: messages must end with a user turn")
	}
	for i, m := range msgs {
		if m.Role != "user" && m.Role != "assistant" {
			return Reply{}, fmt.Errorf("harness: message %d has role %q", i, m.Role)
		}
		if len(m.ToolUses) > 0 || len(m.ToolOutcomes) > 0 || len(m.Raw) > 0 {
			return Reply{}, fmt.Errorf("harness: message %d carries tool content; use Turn for tools", i)
		}
	}
	kt, err := a.resolve(o)
	if err != nil {
		return Reply{}, err
	}
	if system == "" {
		system = kt.System
	}
	if system == "" {
		system = a.system
	}
	sent := make([]Message, len(msgs))
	copy(sent, msgs)
	if len(kt.Images) > 0 {
		sent[len(sent)-1].Images = append(append([]Image{}, sent[len(sent)-1].Images...), kt.Images...)
	}
	maxOut := a.maxOut
	if kt.MaxOutputTokens > 0 {
		maxOut = kt.MaxOutputTokens
	}

	var rep kernel.TurnReport
	err = a.k.Locked(session, func() error {
		elog, err := eventlog.Open(a.dataDir, session)
		if err != nil {
			return err
		}
		defer elog.Close()

		est := ctxbudget.EstimateTokens(system)
		images := 0
		for _, m := range sent {
			est += ctxbudget.EstimateTokens(m.Text) + 4 + 1600*len(m.Images)
			images += len(m.Images)
		}
		meta := map[string]any{"complete": true, "model": kt.Call.Model, "messages": len(sent), "tokens": est, "images": images}
		if err := elog.Append(eventlog.ProviderRequest, sent[len(sent)-1].Text, meta); err != nil {
			return err
		}
		if est > a.ctxBudget {
			rep.Stopped = fmt.Sprintf("the messages are about %d tokens, over the context budget of %d", est, a.ctxBudget)
			_ = elog.Append(eventlog.Error, rep.Stopped, nil)
			return nil
		}
		if a.ledger != nil {
			if ok, reason := a.ledger.AllowModel(session, kt.Call.Model, est, maxOut); !ok {
				rep.Stopped = reason
				_ = elog.Append(eventlog.Error, "spend cap reached: "+reason, nil)
				return nil
			}
			if kt.MaxUSD > 0 && a.ledger.PricedModel(kt.Call.Model) &&
				a.ledger.CostOf(budget.Usage{Model: kt.Call.Model, Input: est, Output: maxOut}) > kt.MaxUSD {
				rep.Stopped = fmt.Sprintf("this call's spend cap of $%.4f is below its estimate", kt.MaxUSD)
				_ = elog.Append(eventlog.Error, rep.Stopped, nil)
				return nil
			}
		}
		if kt.MaxTokens > 0 && est+maxOut > kt.MaxTokens {
			rep.Stopped = fmt.Sprintf("this call's token cap of %d is below its estimate", kt.MaxTokens)
			_ = elog.Append(eventlog.Error, rep.Stopped, nil)
			return nil
		}

		resp, err := a.prov.Chat(provider.WithCallOptions(ctx, kt.Call), system, sent, nil, maxOut)
		var ee *provider.EarlierError
		if errors.As(err, &ee) {
			a.chargeEarlier(session, ee.Earlier, &rep)
		} else if err == nil {
			a.chargeEarlier(session, resp.Earlier, &rep)
		}
		if err != nil {
			_ = elog.Append(eventlog.Error, err.Error(), nil)
			return err
		}
		model := resp.Model
		if model == "" {
			model = kt.Call.Model
		}
		u := budget.Usage{Model: model, Input: resp.InputTokens, Output: resp.OutputTokens,
			CacheRead: resp.CacheReadTokens, CacheWrite: resp.CacheWriteTokens}
		if u.Tokens() == 0 {
			u.Input, u.Output = est, ctxbudget.EstimateTokens(resp.Text)
		}
		if a.ledger != nil {
			a.ledger.RecordUsage(session, u)
			rep.USD += a.ledger.CostOf(u)
		}
		rep.Calls++
		rep.Input += u.Input
		rep.Output += u.Output
		rep.CacheRead += u.CacheRead
		rep.CacheWrite += u.CacheWrite
		rep.StopReason = resp.StopReason
		if model != "" {
			rep.Models = append(rep.Models, model)
		}
		rep.Stopped = ""
		if err := elog.Append(eventlog.ProviderResponse, resp.Text, map[string]any{
			"complete": true, "stop_reason": resp.StopReason, "model": model,
			"input_tokens": u.Input, "output_tokens": u.Output,
			"cache_read_tokens": u.CacheRead, "cache_write_tokens": u.CacheWrite,
		}); err != nil {
			return err
		}
		sent = nil
		msgs = []Message{{Role: "assistant", Text: resp.Text}}
		return nil
	})
	if err != nil {
		return Reply{Usage: rep}, err
	}
	if rep.Stopped != "" {
		return Reply{Text: "[stopped: " + rep.Stopped + "]", Usage: rep}, nil
	}
	return Reply{Text: msgs[0].Text, Usage: rep}, nil
}

// DeleteSession erases one session: its event log and, when sessions do not
// share a memory namespace, its memory. It waits for a running turn in that
// session to finish first. Today's spend stays counted in the daily total.
func (a *Agent) DeleteSession(session string) error {
	return a.k.Locked(session, func() error {
		if err := eventlog.Remove(a.dataDir, session); err != nil {
			return err
		}
		if a.memNS == "" {
			if err := a.mem.Remove(session); err != nil {
				return err
			}
		}
		if a.ledger != nil {
			a.ledger.ForgetSession(session)
		}
		return nil
	})
}

// Prune deletes every session whose log was last written longer ago than
// olderThan, and returns the sessions it deleted. Use it for a retention
// period ("keep no more than a day").
func (a *Agent) Prune(olderThan time.Duration) ([]string, error) {
	if olderThan <= 0 {
		return nil, errors.New("harness: prune needs a positive age")
	}
	names, err := eventlog.Sessions(a.dataDir)
	if err != nil {
		return nil, err
	}
	cutoff := time.Now().Add(-olderThan)
	var gone []string
	for _, n := range names {
		if t := eventlog.LastWrite(a.dataDir, n); !t.IsZero() && t.Before(cutoff) {
			if err := a.DeleteSession(n); err != nil {
				return gone, err
			}
			gone = append(gone, n)
		}
	}
	return gone, nil
}

// Spend returns today's totals across every session.
func (a *Agent) Spend() (tokens int, usd float64, priced bool, lim Limits) {
	if a.ledger == nil {
		return 0, 0, false, Limits{}
	}
	return a.ledger.Status()
}

// chargeEarlier records attempts a call stepped up from: they were billed.
func (a *Agent) chargeEarlier(session string, earlier []provider.CallUsage, rep *kernel.TurnReport) {
	for _, e := range earlier {
		u := budget.Usage{Model: e.Model, Input: e.Input, Output: e.Output, CacheRead: e.CacheRead, CacheWrite: e.CacheWrite}
		if a.ledger != nil {
			a.ledger.RecordUsage(session, u)
			rep.USD += a.ledger.CostOf(u)
		}
		rep.Calls++
		rep.Input += e.Input
		rep.Output += e.Output
		rep.CacheRead += e.CacheRead
		rep.CacheWrite += e.CacheWrite
		if e.Model != "" {
			rep.Models = append(rep.Models, e.Model)
		}
	}
}
