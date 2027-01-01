// Package harness is gcrab's public embedding API (v0, experimental).
//
// It lets another Go program run gcrab's agent loop with its own tools,
// approval channel and model, while keeping gcrab's guarantees: every step is
// written to the hash-chained event log, the context budget is enforced on
// every provider call, and the daily and per-session spend caps halt the loop.
//
// The tool set is an allowlist. The agent can call exactly the tools passed in
// Options.Tools and nothing else; an empty list means the model gets no tools
// at all. The built-in exec tool is deliberately not exported here: an embedder
// that wants a shell has to write and own that tool itself. The builtins also
// run under an exec_mode of deny as a second lock, and a host built with
// -tags=noexec leaves exec out of the binary altogether, so no change to this
// package can reintroduce it.
//
// Before any tool runs, the optional Gate decides Allow, Deny or Ask. Ask goes
// to the Approver, and with no Approver every Ask is refused. Both decisions
// are recorded in the event log, so `gcrab replay` shows why a call ran or
// didn't.
//
// The API is v0: names may still change before v1.
package harness

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/gcrab/gcrab/internal/budget"
	"github.com/gcrab/gcrab/internal/config"
	"github.com/gcrab/gcrab/internal/eventlog"
	"github.com/gcrab/gcrab/internal/kernel"
	"github.com/gcrab/gcrab/internal/memory"
	"github.com/gcrab/gcrab/internal/policy"
	"github.com/gcrab/gcrab/internal/provider"
	"github.com/gcrab/gcrab/internal/tools"
)

// Types shared with the model provider contract.
type (
	// Provider is the LLM contract: one Chat call returns one response.
	Provider = provider.Provider
	// Message is one conversational turn sent to the Provider.
	Message = provider.Message
	// ToolDef describes a tool to the model (name, description, JSON Schema).
	ToolDef = provider.ToolDef
	// ToolUse is a tool call the model asked for.
	ToolUse = provider.ToolUse
	// ToolOutcome is a tool result fed back to the model.
	ToolOutcome = provider.ToolOutcome
	// Response is one provider reply.
	Response = provider.Response
	// Approver asks a person, out of band, whether an action may go ahead.
	// It must return true only on an explicit yes; model output can never
	// satisfy it.
	Approver = policy.Approver
	// Limits are the spend caps. Any field of 0 means no cap on that axis.
	Limits = budget.Limits
)

// Result is what a tool returns.
type Result struct {
	Content string
	IsError bool
	// Meta is written to the event log next to the result.
	Meta map[string]any
}

// Tool is one capability the agent may use.
type Tool interface {
	Def() ToolDef
	// Run executes one call. ap is the approver for this turn, which may be
	// nil; a tool that needs a person's yes must refuse when it is.
	Run(ctx context.Context, input map[string]any, ap Approver) Result
}

// Decision is a Gate's verdict on one tool call.
type Decision string

const (
	Allow Decision = "allow"
	Deny  Decision = "deny"
	Ask   Decision = "ask" // run only if the Approver says yes
)

// Gate is consulted before every tool call. reason is logged with the
// decision. An unknown Decision is treated as Deny.
type Gate func(tool string, input map[string]any) (d Decision, reason string)

// Options configure an Agent. DataDir and Provider are required; every other
// field has gcrab's default.
type Options struct {
	// DataDir holds the event logs, memory and the spend ledger.
	DataDir  string
	Provider Provider
	// Model names the model for pricing the spend caps. Unknown models are
	// capped by tokens only unless Limits carries prices.
	Model string

	// Tools is the complete allowlist. Nothing outside it exists for the model.
	Tools []Tool
	// Gate is checked before every tool call. nil allows every listed tool.
	Gate Gate
	// Approver answers Ask decisions for Handle. nil refuses every Ask.
	Approver Approver

	SystemPrompt        string
	ContextBudgetTokens int
	MaxOutputTokens     int
	MaxToolTurns        int
	MemoryMaxBytes      int
	// MemoryNamespace shares one memory across sessions. Empty gives each
	// session its own.
	MemoryNamespace string
	// MemoryMode governs RememberTool: "allow" (the default, also used for
	// ""), "ask" or "deny". A note is re-injected into the system prompt of
	// every later turn, so an embedder that wants a person to see each one
	// sets "ask": the turn's Approver is shown the note itself, and a note
	// too long to show in full is refused. This is independent of Gate, which
	// still runs first.
	MemoryMode string

	// Limits are the spend caps. The zero value uses gcrab's default brake
	// ($5 a day); set NoLimits to run with no caps.
	Limits   Limits
	NoLimits bool

	// Routes name model settings a caller picks per turn with
	// TurnOptions.Route (for example "easy", "hard"). Optional.
	Routes map[string]Route
	// ValueRouting picks a model per turn from TurnOptions.Difficulty.
	// Optional.
	ValueRouting *ValueRouting
}

// Agent runs gcrab's loop for an embedding program. Safe for concurrent use;
// turns in the same session run one at a time.
type Agent struct {
	k        *kernel.Kernel
	approver Approver
	dataDir  string

	prov      Provider
	ledger    *budget.Ledger
	mem       *memory.Store
	memNS     string
	routes    map[string]Route
	system    string
	ctxBudget int
	maxOut    int
	gate      Gate
	memMax    int
	memMode   string
	value     *ValueRouting
}

// New builds an Agent. It fails on a missing DataDir or Provider, and on a
// tool with no name or a name used twice.
func New(opts Options) (*Agent, error) {
	if strings.TrimSpace(opts.DataDir) == "" {
		return nil, errors.New("harness: DataDir is required")
	}
	if opts.Provider == nil {
		return nil, errors.New("harness: Provider is required")
	}
	def := config.Default()
	agentCfg := def.Agent
	agentCfg.MemoryNamespace = opts.MemoryNamespace
	if opts.SystemPrompt != "" {
		agentCfg.SystemPrompt = opts.SystemPrompt
	}
	if opts.ContextBudgetTokens > 0 {
		agentCfg.ContextBudgetTokens = opts.ContextBudgetTokens
	}
	if opts.MaxOutputTokens > 0 {
		agentCfg.MaxOutputTokens = opts.MaxOutputTokens
	}
	if opts.MaxToolTurns > 0 {
		agentCfg.MaxToolTurns = opts.MaxToolTurns
	}
	if opts.MemoryMaxBytes > 0 {
		agentCfg.MemoryMaxBytes = opts.MemoryMaxBytes
	}
	cfg := config.Config{DataDir: opts.DataDir, Agent: agentCfg}

	memMode := strings.ToLower(strings.TrimSpace(opts.MemoryMode))
	switch memMode {
	case "":
		memMode = "allow"
	case "allow", "ask", "deny":
	default:
		return nil, fmt.Errorf("harness: MemoryMode must be allow, ask or deny, got %q", opts.MemoryMode)
	}

	mem := memory.New(opts.DataDir, agentCfg.MemoryMaxBytes)
	set, err := newToolSet(opts.Tools, opts.Gate, mem, agentCfg.MemoryMaxBytes, memMode)
	if err != nil {
		return nil, err
	}

	lim := opts.Limits
	if lim == (Limits{}) && !opts.NoLimits {
		lim = Limits{DailyUSD: def.Limits.DailyUSD}
	}
	if opts.NoLimits {
		lim = Limits{}
	}
	ledger := budget.New(opts.DataDir, opts.Model, lim)

	for name, r := range opts.Routes {
		if strings.TrimSpace(name) == "" {
			return nil, errors.New("harness: a route has no name")
		}
		if err := r.validate(); err != nil {
			return nil, fmt.Errorf("harness: route %q: %w", name, err)
		}
	}
	if opts.ValueRouting != nil {
		if err := opts.ValueRouting.validate(); err != nil {
			return nil, fmt.Errorf("harness: %w", err)
		}
	}
	return &Agent{
		value:     opts.ValueRouting,
		k:         kernel.New(cfg, opts.Provider, set, mem, ledger),
		approver:  opts.Approver,
		dataDir:   opts.DataDir,
		prov:      opts.Provider,
		ledger:    ledger,
		mem:       mem,
		memNS:     opts.MemoryNamespace,
		routes:    opts.Routes,
		system:    agentCfg.SystemPrompt,
		ctxBudget: agentCfg.ContextBudgetTokens,
		maxOut:    agentCfg.MaxOutputTokens,
		gate:      opts.Gate,
		memMax:    agentCfg.MemoryMaxBytes,
		memMode:   memMode,
	}, nil
}

// Handle runs one user message through the loop and returns the reply.
func (a *Agent) Handle(ctx context.Context, session, userText string) (string, error) {
	return a.HandleWithApprover(ctx, session, userText, a.approver)
}

// HandleWithApprover is Handle with an approver bound to this one turn, so a
// program serving several people can route each approval to the right one.
// A nil ap refuses every Ask.
func (a *Agent) HandleWithApprover(ctx context.Context, session, userText string, ap Approver) (string, error) {
	if ap == nil {
		ap = refuseAll{}
	}
	return a.k.HandleWithApprover(ctx, session, userText, ap)
}

// DataDir returns the directory the agent writes to.
func (a *Agent) DataDir() string { return a.dataDir }

// ChainStatus reports whether a session's event log is intact.
type ChainStatus struct {
	Records int // parseable records in the log
	Chained int // records carrying a link to the one before
	// BrokenAt is the sequence number of the first broken link; 0 means the
	// chain is intact.
	BrokenAt uint64
	Detail   string // why the chain broke, when it did
}

// Intact reports whether the hash chain verified end to end.
func (c ChainStatus) Intact() bool { return c.BrokenAt == 0 }

// Verify checks the hash chain of one session's event log.
func Verify(dataDir, session string) (ChainStatus, error) {
	st, err := eventlog.VerifyChain(dataDir, session)
	if err != nil {
		return ChainStatus{}, err
	}
	return ChainStatus{Records: st.Records, Chained: st.Chained, BrokenAt: st.BrokenAt, Detail: st.Detail}, nil
}

// Replay renders one session's event log as readable text.
func Replay(dataDir, session string) (string, error) {
	evs, err := eventlog.Read(dataDir, session)
	if err != nil {
		return "", err
	}
	return eventlog.FormatReplay(evs), nil
}

// refuseAll is the approver used when none is given: every Ask is a no.
type refuseAll struct{}

func (refuseAll) Approve(string, string) bool { return false }

// toolSet adapts the allowlist to the kernel's ToolRunner.
type toolSet struct {
	order []string
	tools map[string]Tool
	gate  Gate
}

func newToolSet(list []Tool, gate Gate, mem *memory.Store, memMax int, memMode string) (*toolSet, error) {
	s := &toolSet{tools: map[string]Tool{}, gate: gate}
	for i, t := range list {
		if t == nil {
			return nil, fmt.Errorf("harness: tool %d is nil", i)
		}
		name := t.Def().Name
		if strings.TrimSpace(name) == "" {
			return nil, fmt.Errorf("harness: tool %d has no name", i)
		}
		if _, dup := s.tools[name]; dup {
			return nil, fmt.Errorf("harness: tool %q is listed twice", name)
		}
		if b, ok := asBuiltin(t); ok {
			b.bind(mem, memMax, memMode)
		}
		s.order = append(s.order, name)
		s.tools[name] = t
	}
	return s, nil
}

func (s *toolSet) Defs() []provider.ToolDef {
	defs := make([]provider.ToolDef, 0, len(s.order))
	for _, n := range s.order {
		defs = append(defs, s.tools[n].Def())
	}
	return defs
}

func (s *toolSet) RunWith(ctx context.Context, name string, input map[string]any, ap policy.Approver, memNS string) tools.Result {
	// Resolve the name before anything else. An EXACT allowlist match always
	// wins, so an embedder's own tool called "run" or "note" is never captured
	// by the shim's alias for exec or remember.
	//
	// An alias only ever resolves to one of gcrab's own builtins. The alias
	// table describes gcrab's tools; an embedder's tool that happens to share
	// a canonical name ("write_file") did not ask for "save" to reach it.
	resolved := name
	if _, ok := s.tools[resolved]; !ok {
		if canon, _, _ := tools.NormalizeCall(name, input); canon != name {
			if _, ok := asBuiltin(s.tools[canon]); ok {
				resolved = canon
			}
		}
	}
	t, ok := s.tools[resolved]
	if !ok {
		return tools.Result{Content: "unknown tool: " + name, IsError: true,
			Meta: map[string]any{"decision": string(Deny), "reason": "not in the allowlist"}}
	}

	// Normalize the arguments BEFORE gating. The builtins normalize alias
	// argument keys on dispatch (file->path, data->content, cmd->command), so
	// gating the raw map let a model slip a call past a gate that inspected
	// {"file": "secret.txt"}, found no "path" to object to, allowed it, and
	// then watched the shim rewrite it into exactly the call the gate forbids.
	// The gate and the approver must see what will RUN. NormalizeCall is
	// idempotent, so the registry normalizing again on dispatch is a no-op.
	//
	// Only gcrab's own builtins are normalized. The alias tables are keyed by
	// tool NAME, so an embedder's tool called "remember" or "write_file" (or
	// reached as "note"/"write") would otherwise have its arguments rewritten
	// — text->note, file->path — into keys its author never defined. A custom
	// tool receives exactly what the model sent, and so do its gate and
	// approver.
	shimmed := resolved != name
	if _, ok := asBuiltin(t); ok {
		var rewrote bool
		_, input, rewrote = tools.NormalizeCall(resolved, input)
		shimmed = shimmed || rewrote
	}

	var gateMeta map[string]any
	if s.gate != nil {
		d, reason := s.gate(resolved, input)
		switch d {
		case Allow:
			gateMeta = map[string]any{"decision": string(Allow), "reason": reason}
		case Ask:
			// The approver is given the arguments, not just the tool name and
			// the gate's own reason. "Approve write_file?" is not a question
			// anyone can answer: the path and the content are the decision.
			//
			// If any argument is too large to show in full, the call is
			// REFUSED rather than asked. Rendering it as "<N bytes, not
			// shown>" and asking anyway makes a yes approve content the
			// operator never saw, and puts the burden on them to notice three
			// words in a prompt they are clicking through. gcrab does not ask
			// a question it cannot show the basis for.
			detail, complete := describeCall(resolved, input, reason)
			if !complete {
				return tools.Result{Content: resolved + ": refused — " + detail, IsError: true,
					Meta: map[string]any{"decision": "ask_refused_undisplayable", "reason": reason}}
			}
			if ap == nil || !ap.Approve(resolved, detail) {
				return tools.Result{Content: resolved + ": not approved", IsError: true,
					Meta: map[string]any{"decision": "ask_refused", "reason": reason}}
			}
			gateMeta = map[string]any{"decision": "ask_approved", "reason": reason}
		default: // Deny, or anything unrecognised: fail closed
			return tools.Result{Content: resolved + ": denied by policy", IsError: true,
				Meta: map[string]any{"decision": string(Deny), "reason": reason}}
		}
	}
	if shimmed {
		if gateMeta == nil {
			gateMeta = map[string]any{}
		}
		gateMeta["shim"] = "normalized"
		gateMeta["shim_from"] = name
	}
	res := t.Run(withMemNS(ctx, memNS), input, ap)
	out := tools.Result{Content: res.Content, IsError: res.IsError, Meta: res.Meta}
	if gateMeta != nil {
		if out.Meta == nil {
			out.Meta = map[string]any{}
		}
		for k, v := range gateMeta {
			out.Meta[k] = v
		}
	}
	return out
}

type memNSKey struct{}

func withMemNS(ctx context.Context, ns string) context.Context {
	return context.WithValue(ctx, memNSKey{}, ns)
}

func memNSFrom(ctx context.Context) string {
	ns, _ := ctx.Value(memNSKey{}).(string)
	return ns
}

// maxApprovalValue bounds one rendered argument value in an approval prompt.
const maxApprovalValue = 400

// maxApprovalDetail bounds the whole rendered prompt, matching the 1,500 bytes
// the CLI and Telegram approvers accept.
const maxApprovalDetail = 1500

// incompleteNotice is appended when any part of a call could not be rendered
// in full. It counts toward maxApprovalDetail like everything else in the
// prompt.
const incompleteNotice = " — cannot be shown in full, so it cannot be approved; check it with `gcrab replay` and run it deliberately if you mean to"

// describeCall renders a tool call for a human deciding whether to allow it,
// and reports whether every argument could be shown in full.
//
// complete is false when any argument (its name plus its value) exceeds
// maxApprovalValue. The caller must
// then REFUSE rather than ask: a value the operator cannot see is not a value
// they can consent to, and abbreviating it to a prefix would be worse still —
// a harmless-looking opening is not consent to the rest, and the tail is where
// anything worth hiding would go.
//
// When a value is withheld, its size and a SHA-256 prefix are given instead.
// That is what makes the refusal actionable rather than merely obstructive:
// the full arguments are already in the event log (the tool_call record is
// written before the policy decision), so an operator can find the call with
// `gcrab replay`, confirm the digest matches what they are looking at, and
// decide deliberately — outside a prompt they are clicking through.
//
// Argument names come from the model just as values do, so they are quoted
// and bounded the same way. Printed raw, a key such as
// `path="/tmp/ok" content` would read as two approved-looking fields in the
// prompt; quoted, it reads as the one odd key it is. A name's length counts
// toward the limit, so a huge key cannot push the real arguments out of view.
//
// Keys are sorted so the same call always reads the same way.
func describeCall(name string, input map[string]any, reason string) (string, bool) {
	keys := make([]string, 0, len(input))
	for k := range input {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	complete := true
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		v, ok := input[k].(string)
		if !ok {
			// JSON, not %v: a nested newline must not reach the prompt raw.
			// SetEscapeHTML(false) because the %q below is what escapes
			// control and bidi characters; leaving json's HTML escaping on
			// too turns a nested `a && b > c` into `a \\u0026\\u0026 b
			// \\u003e c` in the prompt, which an approver has to decode by
			// hand to see what they are approving.
			var buf bytes.Buffer
			enc := json.NewEncoder(&buf)
			enc.SetEscapeHTML(false)
			if err := enc.Encode(input[k]); err != nil {
				complete = false
				v = "<unrenderable>"
			} else {
				v = strings.TrimSuffix(buf.String(), "\n")
			}
		}
		if len(k) > maxApprovalValue {
			complete = false
			sum := sha256.Sum256([]byte(k))
			parts = append(parts, fmt.Sprintf("<argument name of %d bytes, too large to display; sha256:%x>",
				len(k), sum[:8]))
			continue
		}
		if len(k)+len(v) > maxApprovalValue {
			complete = false
			sum := sha256.Sum256([]byte(v))
			parts = append(parts, fmt.Sprintf("%q=<%d bytes, too large to display; sha256:%x>",
				k, len(v), sum[:8]))
			continue
		}
		// %q also escapes bidi and zero-width characters, which JSON leaves as is.
		parts = append(parts, fmt.Sprintf("%q=%q", k, v))
	}

	call := name
	if len(parts) > 0 {
		call += " " + strings.Join(parts, " ")
	}
	quoted := ""
	if reason != "" {
		quoted = " — " + strconv.Quote(reason)
	}

	// Bound the whole rendered prompt, the incomplete notice included. The
	// notice is part of what an approver would have to read, so a prompt that
	// only fits without it does not fit.
	notice := ""
	if !complete {
		notice = incompleteNotice
	}
	if size := len(call) + len(notice) + len(quoted); size > maxApprovalDetail {
		complete = false
		notice = incompleteNotice
		sum := sha256.Sum256([]byte(call + quoted))
		// The tool name is the embedder's, not the model's, but bound it here
		// too so the summary itself cannot breach the limit it exists to keep.
		shownName := name
		if len(shownName) > maxApprovalValue {
			nsum := sha256.Sum256([]byte(name))
			shownName = fmt.Sprintf("<tool name of %d bytes; sha256:%x>", len(name), nsum[:8])
		}
		call = fmt.Sprintf("%s <%d arguments, %d bytes rendered, too large to display; sha256:%x>",
			shownName, len(keys), size, sum[:8])
		quoted = ""
	}
	return call + notice + quoted, complete
}
