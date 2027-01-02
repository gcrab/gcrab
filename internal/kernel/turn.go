package kernel

import (
	"context"
	"crypto/sha256"
	"encoding/hex"

	"github.com/gcrab/gcrab/internal/provider"
)

// TurnOptions adjust one turn. They ride on the context so Handle's
// signature stays the same for the channels that never set them.
type TurnOptions struct {
	// Call is passed to every provider call of the turn (model, effort,
	// JSON schema, streaming, caching, fallbacks).
	Call provider.CallOptions
	// Images go with the user's message, to the provider only. The event
	// log records their count, types and SHA-256 digests, never the bytes.
	Images []provider.Image
	// MaxOutputTokens and MaxToolTurns override the agent's settings for
	// this turn when above 0. MaxToolTurns can only lower the setting.
	MaxOutputTokens int
	MaxToolTurns    int
	// MaxUSD and MaxTokens cap this one turn, on top of the daily and
	// session caps. Checked before every call, like them.
	MaxUSD    float64
	MaxTokens int
	// System, when set, replaces the agent's system prompt for this turn.
	System string
	// Tools, when set, replaces the agent's tool set for this turn.
	Tools ToolRunner
	// Report, when set, is filled in with what the turn used.
	Report *TurnReport
}

// TurnReport is what one turn used and how it ended.
type TurnReport struct {
	Calls      int
	Input      int
	Output     int
	CacheRead  int
	CacheWrite int
	USD        float64
	Models     []string // each model that answered, in order, without repeats
	StopReason string   // of the last call
	Stopped    string   // why the turn stopped early ("" when it finished)
}

type turnKey struct{}

// WithTurnOptions returns a context carrying opts for the next Handle.
func WithTurnOptions(ctx context.Context, opts TurnOptions) context.Context {
	return context.WithValue(ctx, turnKey{}, opts)
}

func turnOptionsFrom(ctx context.Context) TurnOptions {
	o, _ := ctx.Value(turnKey{}).(TurnOptions)
	return o
}

// imageMeta describes pictures for the event log without their bytes.
func imageMeta(imgs []provider.Image) map[string]any {
	if len(imgs) == 0 {
		return nil
	}
	types := make([]string, len(imgs))
	sums := make([]string, len(imgs))
	for i, im := range imgs {
		types[i] = im.MediaType
		s := sha256.Sum256(im.Data)
		sums[i] = hex.EncodeToString(s[:])
	}
	return map[string]any{"images": len(imgs), "image_types": types, "image_sha256": sums}
}

// Locked runs fn while holding the session's turn lock, so it cannot overlap
// a turn in the same session (used to delete a session safely).
func (k *Kernel) Locked(session string, fn func() error) error {
	sl := k.sessionLock(session)
	sl.Lock()
	defer sl.Unlock()
	return fn()
}
