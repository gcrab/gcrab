package provider

import (
	"context"
	"encoding/json"
)

// Image is a picture sent with a user turn. Data is the raw bytes; the
// provider encodes them for the wire. MediaType is one of image/png,
// image/jpeg, image/gif or image/webp.
type Image struct {
	MediaType string
	Data      []byte
}

// CallOptions adjust one provider call. They travel on the context so the
// Provider interface stays the same for backends that ignore them; a backend
// that does not understand an option leaves it out of the request.
type CallOptions struct {
	// Model overrides the configured model for this call.
	Model string
	// Fallbacks are tried in order, once each, when the call fails with a
	// transient upstream error after its own retries (overloaded, 5xx, 429).
	Fallbacks []string
	// Effort is "low", "medium", "high", "xhigh" or "max". Empty sends none.
	Effort string
	// Thinking is "" (send nothing: the model's default) or "adaptive".
	Thinking string
	// JSONSchema, when set, constrains the reply to JSON matching the schema.
	JSONSchema map[string]any
	// NoCache turns prompt caching off for this call. Caching is on by
	// default: it is the single largest saving for a loop that resends the
	// same system prompt and tools.
	NoCache bool
	// OnText, when set, streams the reply: it is called with each text delta
	// as it arrives. The full Response is still returned at the end.
	OnText func(delta string)
	// Retries overrides the number of attempts for transient errors
	// (default 4). 1 means no retry.
	Retries int
	// StepUp also moves to the next of Fallbacks when a reply is refused
	// (stop reason "refusal") or fails its JSON schema
	// ("schema_enforcement_failed"), not only on an upstream failure.
	StepUp bool
}

// CallUsage is what one attempt used, for an attempt whose reply was not
// the one returned (a refusal the call stepped up from).
type CallUsage struct {
	Model      string
	Input      int
	Output     int
	CacheRead  int
	CacheWrite int
}

type callOptsKey struct{}

// WithCallOptions returns a context carrying opts for the next provider call.
func WithCallOptions(ctx context.Context, opts CallOptions) context.Context {
	return context.WithValue(ctx, callOptsKey{}, opts)
}

// CallOptionsFrom returns the options on ctx (the zero value when none).
func CallOptionsFrom(ctx context.Context) CallOptions {
	o, _ := ctx.Value(callOptsKey{}).(CallOptions)
	return o
}

// opaque is provider-specific assistant content (for Anthropic: the exact
// content array, thinking blocks included) that must be sent back unchanged
// in the same tool loop. It is never logged or shown.
type opaque = json.RawMessage

// EarlierError is a failed call that had stepped up from earlier attempts.
// Their usage was billed, so it travels with the error.
type EarlierError struct {
	Err     error
	Earlier []CallUsage
}

func (e *EarlierError) Error() string { return e.Err.Error() }
func (e *EarlierError) Unwrap() error { return e.Err }
