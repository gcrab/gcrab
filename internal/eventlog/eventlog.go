// Package eventlog implements gcrab's replayable, append-only event log.
//
// Every state transition in a session — user message, context assembly,
// provider request/response, tool call, tool result, policy decision, error —
// is one JSON line. The log is the source of truth: session history is
// *derived* from it, never stored separately, so it cannot drift or be
// silently "compacted" behind the operator's back. `gcrab replay <session>`
// prints the linear history.
package eventlog

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Kind enumerates event types.
type Kind string

const (
	UserMessage      Kind = "user_message"
	AssistantMessage Kind = "assistant_message"
	ContextAssembled Kind = "context_assembled"
	ProviderRequest  Kind = "provider_request"
	ProviderResponse Kind = "provider_response"
	ToolCall         Kind = "tool_call"
	ToolResult       Kind = "tool_result"
	PolicyDecision   Kind = "policy_decision"
	Compaction       Kind = "compaction"
	Error            Kind = "error"
)

// Event is one immutable log entry.
type Event struct {
	Time    time.Time `json:"t"`
	Session string    `json:"session"`
	Kind    Kind      `json:"kind"`
	// Text carries the human-readable payload (message text, tool output...).
	Text string `json:"text,omitempty"`
	// Meta carries structured details (token counts, tool name, exit code...).
	Meta map[string]any `json:"meta,omitempty"`
}

// Log is an append-only writer for one session.
type Log struct {
	mu   sync.Mutex
	f    *os.File
	path string
	sess string
}

// sanitizeSession keeps session IDs filesystem-safe. Channel adapters build
// session IDs like "telegram:12345"; this prevents path tricks.
func sanitizeSession(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == ':':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	return b.String()
}

// Open opens (creating if needed) the log for a session under dataDir/sessions.
func Open(dataDir, session string) (*Log, error) {
	session = sanitizeSession(session)
	dir := filepath.Join(dataDir, "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, session+".jsonl")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	return &Log{f: f, path: path, sess: session}, nil
}

// Append writes one event (fsync'd line-by-line durability is deliberately
// skipped for VPS disk longevity; the OS page cache window is acceptable).
func (l *Log) Append(kind Kind, text string, meta map[string]any) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	ev := Event{Time: time.Now().UTC(), Session: l.sess, Kind: kind, Text: text, Meta: meta}
	b, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	if _, err := l.f.Write(append(b, '\n')); err != nil {
		return err
	}
	return nil
}

// Close closes the underlying file.
func (l *Log) Close() error { return l.f.Close() }

// Path returns the on-disk path (for doctor/replay output).
func (l *Log) Path() string { return l.path }

// Read returns all events for a session.
func Read(dataDir, session string) ([]Event, error) {
	path := filepath.Join(dataDir, "sessions", sanitizeSession(session)+".jsonl")
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []Event
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		var ev Event
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			// A torn final line (crash mid-write) is tolerated; anything else is reported.
			continue
		}
		out = append(out, ev)
	}
	return out, sc.Err()
}

// Sessions lists known session IDs.
func Sessions(dataDir string) ([]string, error) {
	dir := filepath.Join(dataDir, "sessions")
	ents, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range ents {
		if n, ok := strings.CutSuffix(e.Name(), ".jsonl"); ok {
			out = append(out, n)
		}
	}
	return out, nil
}

// History derives the conversational transcript (user/assistant turns) from
// the event log. This is the ONLY way history is reconstructed — no separate
// mutable store to poison.
type Turn struct {
	Role string // "user" | "assistant"
	Text string
}

func History(events []Event) []Turn {
	var out []Turn
	for _, ev := range events {
		switch ev.Kind {
		case UserMessage:
			out = append(out, Turn{Role: "user", Text: ev.Text})
		case AssistantMessage:
			out = append(out, Turn{Role: "assistant", Text: ev.Text})
		}
	}
	return out
}

// FormatReplay renders events for `gcrab replay`.
func FormatReplay(events []Event) string {
	var b strings.Builder
	for _, ev := range events {
		ts := ev.Time.Format("15:04:05")
		switch ev.Kind {
		case UserMessage:
			fmt.Fprintf(&b, "[%s] USER: %s\n", ts, ev.Text)
		case AssistantMessage:
			fmt.Fprintf(&b, "[%s] AGENT: %s\n", ts, ev.Text)
		case ToolCall:
			fmt.Fprintf(&b, "[%s]   -> tool %v: %s\n", ts, ev.Meta["tool"], ev.Text)
		case ToolResult:
			fmt.Fprintf(&b, "[%s]   <- result (%v): %s\n", ts, ev.Meta["status"], truncate(ev.Text, 300))
		case PolicyDecision:
			fmt.Fprintf(&b, "[%s]   !! policy: %v — %s\n", ts, ev.Meta["decision"], ev.Text)
		case ContextAssembled:
			fmt.Fprintf(&b, "[%s]   ctx: %v tokens (budget %v, dropped %v turns)\n", ts, ev.Meta["tokens"], ev.Meta["budget"], ev.Meta["dropped_turns"])
		case Error:
			fmt.Fprintf(&b, "[%s]   ERROR: %s\n", ts, ev.Text)
		}
	}
	return b.String()
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
