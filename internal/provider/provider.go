// Package provider abstracts LLM backends behind one small interface.
package provider

import (
	"context"
	"io"
	"math/rand"
	"net/http"
	"strconv"
	"time"
)

// transientStatus reports whether an HTTP status is worth retrying.
func transientStatus(code int) bool {
	switch code {
	case http.StatusTooManyRequests, // 429
		http.StatusInternalServerError, // 500
		http.StatusBadGateway,          // 502
		http.StatusServiceUnavailable,  // 503
		http.StatusGatewayTimeout,      // 504
		529:                            // overloaded (Anthropic)
		return true
	}
	return false
}

// doWithRetry sends the request with bounded exponential backoff on transient
// upstream errors, honoring Retry-After. newReq must return a fresh *http.Request
// each call (a request body cannot be reused). It returns the final response and
// its already-read, size-limited body.
func doWithRetry(ctx context.Context, client *http.Client, newReq func() (*http.Request, error), maxLimit int64) (int, []byte, error) {
	attempts := 4
	if n := CallOptionsFrom(ctx).Retries; n > 0 {
		attempts = n
	}
	backoff := 500 * time.Millisecond
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		req, err := newReq()
		if err != nil {
			return 0, nil, err
		}
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err // network error: retry
		} else {
			body, rerr := io.ReadAll(io.LimitReader(resp.Body, maxLimit))
			_ = resp.Body.Close()
			if rerr != nil {
				lastErr = rerr
			} else if transientStatus(resp.StatusCode) && attempt < attempts-1 {
				lastErr = nil
				wait := retryAfter(resp.Header.Get("Retry-After"), backoff)
				if !sleepCtx(ctx, wait) {
					return 0, nil, ctx.Err()
				}
				backoff *= 2
				continue
			} else {
				return resp.StatusCode, body, nil
			}
		}
		if attempt < attempts-1 {
			if !sleepCtx(ctx, backoff) {
				return 0, nil, ctx.Err()
			}
			backoff *= 2
		}
	}
	return 0, nil, lastErr
}

func retryAfter(h string, fallback time.Duration) time.Duration {
	if h != "" {
		if secs, err := strconv.Atoi(h); err == nil && secs >= 0 {
			d := time.Duration(secs) * time.Second
			if d > 60*time.Second {
				d = 60 * time.Second // cap
			}
			return d
		}
	}
	// jitter the fallback so retries don't synchronize. math/rand is correct
	// here: this is backoff timing, not a security decision.
	// #nosec G404
	return fallback + time.Duration(rand.Int63n(int64(fallback/2+1)))
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// ToolDef describes a tool exposed to the model.
type ToolDef struct {
	Name        string
	Description string
	// InputSchema is a JSON Schema object (as a generic map).
	InputSchema map[string]any
}

// ToolUse is a model-requested tool invocation.
type ToolUse struct {
	ID    string
	Name  string
	Input map[string]any
}

// ToolOutcome is the result fed back to the model.
type ToolOutcome struct {
	ID      string
	Content string
	IsError bool
}

// Message is one conversational turn. Exactly one of Text / ToolUses /
// ToolOutcomes is meaningful depending on Role and position.
type Message struct {
	Role         string // "user" | "assistant"
	Text         string
	ToolUses     []ToolUse     // assistant turns may carry tool calls
	ToolOutcomes []ToolOutcome // user turns may carry tool results
	// Images ride on a user turn, after its text. They are sent to the
	// provider only; the event log records their count and digests.
	Images []Image
	// Raw is the provider's own content for an assistant turn produced in
	// the current tool loop (Response.Raw). When set, a provider that
	// understands it sends it back verbatim instead of rebuilding the turn,
	// so reasoning blocks the API requires in a tool loop are preserved.
	Raw opaque
}

// Response is a provider reply.
type Response struct {
	Text         string
	ToolUses     []ToolUse
	StopReason   string // "end_turn" | "tool_use" | "max_tokens" | ...
	InputTokens  int
	OutputTokens int
	// Prompt-cache usage (Anthropic). InputTokens excludes both.
	CacheReadTokens  int
	CacheWriteTokens int
	// Model is the model that answered (a fallback may differ from the
	// one asked for).
	Model string
	// Raw is the provider's own content for this reply; see Message.Raw.
	Raw opaque
	// Earlier lists what earlier attempts of this call used when it stepped
	// up to another model after a refusal (CallOptions.StepUp). They were
	// billed, so they must be recorded too.
	Earlier []CallUsage
}

// Provider is the minimal LLM contract gcrab needs.
type Provider interface {
	Name() string
	// Chat sends system + messages (+ tools) and returns one response.
	Chat(ctx context.Context, system string, msgs []Message, tools []ToolDef, maxOutputTokens int) (*Response, error)
}
