// Package eventlog implements gcrab's replayable, append-only event log.
//
// Every state transition in a session — user message, context assembly,
// provider request/response, tool call, tool result, policy decision, error —
// is one JSON line. The log is the source of truth: session history is
// *derived* from it, never stored separately, so it cannot drift or be
// silently "compacted" behind the operator's back. `gcrab replay <session>`
// prints the linear history.
//
// Durability and integrity properties:
//
//   - One writer per session, shared process-wide (Open refcounts). Two
//     concurrent handlers appending through independent file handles could
//     interleave a >PIPE_BUF write and tear a JSON line; a shared mutex makes
//     that impossible.
//   - Every event carries a monotonic sequence number, so a gap caused by a
//     crash or a failed write is DETECTABLE at replay rather than invisible.
//   - Reads tolerate a torn final line (crash mid-write) but report corruption
//     anywhere earlier, and a single oversized line can no longer render an
//     entire session permanently unreadable.
package eventlog

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	ApprovalRequest  Kind = "approval_request"
	ApprovalOutcome  Kind = "approval_outcome"
	ContextTrim      Kind = "context_trim"
	Compaction       Kind = "compaction"
	Error            Kind = "error"
)

// maxLineBytes bounds a single log line on read. Lines longer than this are
// reported as corrupt and skipped rather than aborting the whole session.
const maxLineBytes = 8 << 20

// Event is one immutable log entry.
type Event struct {
	Time    time.Time `json:"t"`
	Seq     uint64    `json:"seq"`
	Session string    `json:"session"`
	Kind    Kind      `json:"kind"`
	// Text carries the human-readable payload (message text, tool output...).
	Text string `json:"text,omitempty"`
	// Meta carries structured details (token counts, tool name, exit code...).
	Meta map[string]any `json:"meta,omitempty"`
	// Prev is the SHA-256 (hex) of the PREVIOUS record's exact bytes, forming a
	// hash chain. Sequence numbers detect crashes and gaps; they do not detect
	// EDITS, because anyone who rewrites history can renumber freely. With the
	// chain, altering or removing any record breaks every hash after it, so the
	// log becomes tamper-EVIDENT rather than merely append-only.
	//
	// Empty on the first record of a session (genesis) and on logs written
	// before chaining existed; `gcrab verify` distinguishes those from a break.
	Prev string `json:"prev,omitempty"`
}

// Log is an append-only writer for one session. Instances are shared: use Open
// to acquire and Close to release.
type Log struct {
	mu   sync.Mutex
	f    *os.File
	path string
	sess string
	seq  uint64
	refs int
	sync bool
	// lastHash is the hash of the last record written, i.e. the value the NEXT
	// record carries in Prev.
	lastHash string
}

var (
	openMu   sync.Mutex
	openLogs = map[string]*Log{}
)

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
	if b.Len() == 0 {
		return "session"
	}
	return b.String()
}

// Open returns the shared append-only log for a session, creating it if needed.
// Callers must Close exactly once; the underlying file is closed when the last
// reference is released.
func Open(dataDir, session string) (*Log, error) {
	session = sanitizeSession(session)
	dir := filepath.Join(dataDir, "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, session+".jsonl")

	openMu.Lock()
	defer openMu.Unlock()
	if l, ok := openLogs[path]; ok {
		l.mu.Lock()
		l.refs++
		l.mu.Unlock()
		return l, nil
	}

	// Heal a torn tail: if a previous run crashed mid-write, the file ends with
	// a partial line (no newline). Appending onto it would concatenate the next
	// event with the fragment, corrupting BOTH — and because that corruption is
	// then mid-file, Read would reject the whole session on every later turn.
	// Drop the incomplete trailing line (it was never durably an event).
	if err := healTornTail(path); err != nil {
		return nil, err
	}

	// #nosec G304 -- session id passed through sanitizeSession (allowlist of
	// [A-Za-z0-9:_-]), so the path cannot leave dataDir/sessions.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	// Resume the sequence from whatever is already on disk so numbering stays
	// monotonic across restarts and gaps remain meaningful.
	seq, lastHash := lastState(path)
	l := &Log{f: f, path: path, sess: session, seq: seq, refs: 1, lastHash: lastHash}
	openLogs[path] = l
	return l, nil
}

// healTornTail truncates a trailing partial line (a crash mid-write leaves one
// with no newline) so the next append lands cleanly on its own line.
func healTornTail(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0o600) // #nosec G304 -- sanitized; see Open.
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.Size() == 0 {
		return err
	}
	var last [1]byte
	if _, err := f.ReadAt(last[:], fi.Size()-1); err != nil {
		return err
	}
	if last[0] == '\n' {
		return nil // clean tail
	}
	// Find the last newline and truncate just after it (drops the partial line).
	const win = 8 << 20
	start := fi.Size() - win
	if start < 0 {
		start = 0
	}
	buf := make([]byte, fi.Size()-start)
	if _, err := f.ReadAt(buf, start); err != nil && err != io.EOF {
		return err
	}
	if nl := lastIndexByte(buf, '\n'); nl >= 0 {
		return f.Truncate(start + int64(nl) + 1)
	}
	if start == 0 {
		return f.Truncate(0) // the entire file is one torn line
	}
	return nil // torn line longer than the window; leave it (best effort)
}

func lastIndexByte(b []byte, c byte) int {
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] == c {
			return i
		}
	}
	return -1
}

// lastState returns the highest sequence number already recorded and the hash
// of that last record (the value the next record must carry in Prev), or 0/"".
//
// Sequence numbers are assigned monotonically and appended in order, so the max
// is on the last complete line. This reads only the file's tail rather than the
// whole log — O(1) instead of O(filesize) — which matters because Open holds a
// process-global lock and the kernel opens the log once per turn.
func lastState(path string) (uint64, string) {
	f, err := os.Open(path) // #nosec G304 -- path built from sanitizeSession; see Open.
	if err != nil {
		return 0, ""
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.Size() == 0 {
		return 0, ""
	}
	const tail = 64 * 1024
	start := fi.Size() - tail
	if start < 0 {
		start = 0
	}
	buf := make([]byte, fi.Size()-start)
	if _, err := f.ReadAt(buf, start); err != nil && err != io.EOF {
		return 0, ""
	}
	// Scan complete lines within the tail from the end; take the first that
	// parses (the last complete event). A torn final line is skipped.
	lines := strings.Split(strings.TrimRight(string(buf), "\n"), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		var ev Event
		if json.Unmarshal([]byte(lines[i]), &ev) == nil {
			sum := sha256.Sum256([]byte(lines[i]))
			return ev.Seq, hex.EncodeToString(sum[:])
		}
	}
	return 0, ""
}

// Append writes one event. Errors are returned, never swallowed: a log that
// stops recording while the agent keeps executing tools is worse than a crash.
func (l *Log) Append(kind Kind, text string, meta map[string]any) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seq++
	ev := Event{Time: time.Now().UTC(), Seq: l.seq, Session: l.sess, Kind: kind, Text: text, Meta: meta, Prev: l.lastHash}
	b, err := json.Marshal(ev)
	if err != nil {
		l.seq--
		return err
	}
	b = append(b, '\n')
	// One write call under one mutex: with O_APPEND this is atomic against
	// other processes for reasonable sizes, and the mutex covers this one.
	if _, err := l.f.Write(b); err != nil {
		return fmt.Errorf("event log write failed (%s): %w", l.path, err)
	}
	// The record is now on disk: it becomes the link the next record commits to.
	// b excludes the trailing newline, so verification re-hashes the same bytes.
	sum := sha256.Sum256(b[:len(b)-1])
	l.lastHash = hex.EncodeToString(sum[:])
	if l.sync {
		return l.f.Sync()
	}
	return nil
}

// SetSync enables fsync-per-event. Off by default (VPS disk longevity); on for
// operators who need the audit trail to survive power loss.
func (l *Log) SetSync(on bool) {
	l.mu.Lock()
	l.sync = on
	l.mu.Unlock()
}

// Sync flushes buffered writes to stable storage.
func (l *Log) Sync() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.f.Sync()
}

// Close releases one reference, closing the file when the last one goes.
func (l *Log) Close() error {
	openMu.Lock()
	defer openMu.Unlock()
	l.mu.Lock()
	l.refs--
	last := l.refs <= 0
	l.mu.Unlock()
	if !last {
		return nil
	}
	delete(openLogs, l.path)
	return l.f.Close()
}

// Path returns the on-disk path (for doctor/replay output).
func (l *Log) Path() string { return l.path }

// Corruption describes an unreadable region of a log.
type Corruption struct {
	Line     int
	Reason   string
	Trailing bool // true if this was the final line (tolerable: crash mid-write)
}

// Read returns all events for a session, plus any corruption detected.
// A torn final line is tolerated; anything else is reported so the operator
// knows the audit trail has a hole.
func Read(dataDir, session string) ([]Event, error) {
	path := filepath.Join(dataDir, "sessions", sanitizeSession(session)+".jsonl")
	evs, corrupt, err := read(path)
	if err != nil {
		return nil, err
	}
	for _, c := range corrupt {
		if !c.Trailing {
			return evs, fmt.Errorf("event log %s is corrupt at line %d (%s); history may be incomplete", path, c.Line, c.Reason)
		}
	}
	return evs, nil
}

// ReadTolerant returns events and corruption without failing, for `replay`.
func ReadTolerant(dataDir, session string) ([]Event, []Corruption, error) {
	path := filepath.Join(dataDir, "sessions", sanitizeSession(session)+".jsonl")
	return read(path)
}

func read(path string) ([]Event, []Corruption, error) {
	// #nosec G304 -- path built from sanitizeSession; see Open.
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()

	// A crash mid-write leaves a partial line with NO trailing newline. That
	// is the only tolerable corruption, so detect it exactly rather than
	// inferring it from read position.
	endsWithNewline := true
	if fi, err := f.Stat(); err == nil && fi.Size() > 0 {
		var last [1]byte
		if _, err := f.ReadAt(last[:], fi.Size()-1); err == nil {
			endsWithNewline = last[0] == '\n'
		}
	}

	// bufio.Reader (not Scanner): a single oversized line must not make the
	// entire session permanently unreadable.
	br := bufio.NewReaderSize(f, 64*1024)
	var (
		out         []Event
		corrupt     []Corruption
		lineNo      int
		lastContent int
	)
	for {
		lineNo++
		line, err := readLine(br, maxLineBytes)
		atEOF := errors.Is(err, io.EOF)
		if err != nil && !atEOF {
			if errors.Is(err, errLineTooLong) {
				corrupt = append(corrupt, Corruption{Line: lineNo, Reason: "line exceeds 8MB"})
				continue
			}
			return out, corrupt, err
		}
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed != "" {
			lastContent = lineNo
			var ev Event
			if jerr := json.Unmarshal([]byte(trimmed), &ev); jerr != nil {
				corrupt = append(corrupt, Corruption{Line: lineNo, Reason: jerr.Error()})
			} else {
				out = append(out, ev)
			}
		}
		if atEOF {
			break
		}
	}

	// Only an unterminated FINAL line counts as a tolerable crash artifact.
	// Anything else is real corruption of the audit trail.
	if !endsWithNewline && len(corrupt) > 0 {
		if last := &corrupt[len(corrupt)-1]; last.Line == lastContent {
			last.Trailing = true
		}
	}
	return out, corrupt, nil
}

var errLineTooLong = errors.New("log line too long")

// readLine reads one line, returning errLineTooLong (and discarding the rest of
// that line) if it exceeds max.
func readLine(br *bufio.Reader, max int) (string, error) {
	var sb strings.Builder
	for {
		chunk, isPrefix, err := br.ReadLine()
		sb.Write(chunk)
		if err != nil {
			return sb.String(), err
		}
		if !isPrefix {
			return sb.String(), nil
		}
		if sb.Len() > max {
			// Drain the remainder of the oversized line.
			for isPrefix {
				_, isPrefix, err = br.ReadLine()
				if err != nil {
					return "", errLineTooLong
				}
			}
			return "", errLineTooLong
		}
	}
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

// FormatReplay renders events for `gcrab replay`. Sequence gaps are surfaced:
// a missing seq means an event was lost, and hiding that would defeat the point
// of an audit log.
func FormatReplay(events []Event) string {
	var b strings.Builder
	var prev uint64
	for _, ev := range events {
		if ev.Seq != 0 && prev != 0 {
			switch {
			case ev.Seq > prev+1:
				fmt.Fprintf(&b, "         !! GAP: %d event(s) missing between seq %d and %d\n", ev.Seq-prev-1, prev, ev.Seq)
			case ev.Seq <= prev:
				// Not a gap; a duplicate or regressed seq. Only two processes
				// sharing one data_dir (or a hand-edited log) produce this.
				fmt.Fprintf(&b, "         !! OUT-OF-ORDER: seq %d follows seq %d (log may have multiple writers)\n", ev.Seq, prev)
			}
		}
		if ev.Seq != 0 {
			prev = ev.Seq
		}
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
		case ApprovalRequest:
			fmt.Fprintf(&b, "[%s]   ?? approval requested (%v): %s\n", ts, ev.Meta["channel"], truncate(ev.Text, 200))
		case ApprovalOutcome:
			fmt.Fprintf(&b, "[%s]   !! approval %v (%v)\n", ts, ev.Meta["outcome"], ev.Meta["reason"])
		case PolicyDecision:
			// Print the human reason (Meta["reason"]), not the tool name, so the
			// operator sees *why* — e.g. "pipe-to-shell ... is always blocked".
			decision := replayDecision(ev.Meta["decision"])
			reason := ""
			if r, ok := ev.Meta["reason"].(string); ok {
				reason = r
			}
			if reason != "" {
				fmt.Fprintf(&b, "[%s]   !! policy: %s — %s\n", ts, decision, reason)
			} else {
				fmt.Fprintf(&b, "[%s]   !! policy: %s\n", ts, decision)
			}
		case ContextTrim:
			fmt.Fprintf(&b, "[%s]   ✂  trim: %s\n", ts, ev.Text)
		case ContextAssembled:
			fmt.Fprintf(&b, "[%s]   ctx: %v tokens (budget %v, dropped %v turns)\n", ts, ev.Meta["tokens"], ev.Meta["budget"], ev.Meta["dropped_turns"])
		case Error:
			fmt.Fprintf(&b, "[%s]   ERROR: %s\n", ts, ev.Text)
		}
	}
	return b.String()
}

// replayDecision maps the stored decision code to a short human label.
func replayDecision(v any) string {
	s, _ := v.(string)
	switch s {
	case "approved_by_operator":
		return "APPROVED"
	case "denied_by_operator":
		return "DENIED (operator)"
	case "denied_no_approver":
		return "DENIED (no approver)"
	case "rejected_bad_arguments":
		return "REJECTED (bad arguments)"
	case "deny":
		return "DENIED"
	case "allow":
		return "allow"
	case "ask":
		return "ask"
	case "":
		return "decision"
	default:
		return s
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// ChainStatus is the result of verifying a session log's hash chain.
type ChainStatus struct {
	Records  int    // total parseable records
	Chained  int    // records carrying a prev-hash link
	BrokenAt uint64 // sequence number of the first broken link; 0 = intact
	Detail   string // human-readable explanation of a break
}

// Intact reports whether the chain is unbroken.
func (c ChainStatus) Intact() bool { return c.BrokenAt == 0 }

// VerifyChain re-hashes a session log and checks every record's prev-hash
// against the actual bytes of the record before it. Editing, reordering, or
// deleting any record breaks the chain from that point on.
//
// Logs written before chaining existed carry no prev-hash at all; those are
// reported as unchained (Chained == 0) rather than broken, so upgrading does
// not raise a false tamper alarm. Once ANY record is chained, a missing or
// mismatched link IS reported as a break.
func VerifyChain(dataDir, session string) (ChainStatus, error) {
	var st ChainStatus
	path := filepath.Join(dataDir, "sessions", sanitizeSession(session)+".jsonl")
	f, err := os.Open(path) // #nosec G304 -- sanitized session id under dataDir/sessions
	if err != nil {
		return st, err
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), maxLineBytes)
	prevHash := ""
	sawChain := false
	for sc.Scan() {
		line := sc.Bytes()
		if len(strings.TrimSpace(string(line))) == 0 {
			continue
		}
		raw := make([]byte, len(line))
		copy(raw, line)
		var ev Event
		if err := json.Unmarshal(raw, &ev); err != nil {
			continue // tolerate a corrupt line the same way Read does
		}
		st.Records++
		if ev.Prev != "" {
			sawChain = true
			st.Chained++
		}
		if sawChain && st.BrokenAt == 0 && ev.Prev != prevHash {
			st.BrokenAt = ev.Seq
			st.Detail = fmt.Sprintf("record seq=%d expected prev=%s but carries prev=%s — the log was edited, reordered, or truncated at or before this point",
				ev.Seq, short(prevHash), short(ev.Prev))
		}
		sum := sha256.Sum256(raw)
		prevHash = hex.EncodeToString(sum[:])
	}
	if err := sc.Err(); err != nil {
		return st, err
	}
	return st, nil
}

func short(h string) string {
	if h == "" {
		return "(none)"
	}
	if len(h) > 12 {
		return h[:12] + "…"
	}
	return h
}

// ErrInUse is returned by Remove while the session's log is open.
var ErrInUse = errors.New("eventlog: session log is in use")

// Remove deletes one session's log from disk. It refuses while the log is
// open (a turn is running), so a delete cannot race a write into a file that
// would then be recreated. A missing log is not an error.
//
// Deleting a log is the one exception to append-only: it exists so a person's
// words can be erased when they ask, or when an operator's retention period
// ends. The chain of what remains is unaffected, because each session has
// its own chain.
func Remove(dataDir, session string) error {
	path := filepath.Join(dataDir, "sessions", sanitizeSession(session)+".jsonl")
	openMu.Lock()
	defer openMu.Unlock()
	if _, ok := openLogs[path]; ok {
		return ErrInUse
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// LastWrite returns when a session's log was last written (zero if absent).
func LastWrite(dataDir, session string) time.Time {
	fi, err := os.Stat(filepath.Join(dataDir, "sessions", sanitizeSession(session)+".jsonl"))
	if err != nil {
		return time.Time{}
	}
	return fi.ModTime()
}
