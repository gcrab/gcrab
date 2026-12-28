package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gcrab/gcrab/internal/web"
)

// This file is the part of MCP that decides what a server is allowed to put
// in front of the model, and keeps it from changing afterwards.
//
// A server's tool list is the one piece of its output that is NOT read as a
// tool result. Names, descriptions and schemas go into the tool definitions
// the provider sends with every request, next to gcrab's own tools, with no
// frame around them. That makes a tool description the best place a hostile
// or compromised server has to leave instructions, and a tool list that
// changes after the operator looked at it the way to do it quietly. So:
//
//   - Nothing is offered unless the operator listed the tool by name
//     (mcp.servers.<name>.tools). A server's other tools do not exist as far
//     as the model is concerned, and cannot be called by guessing a name.
//   - What is offered is cleaned (invisible characters removed) and bounded
//     (description and schema size), and a tool that does not fit is left out
//     rather than cut down.
//   - The offered definitions are fingerprinted. An operator can pin the
//     fingerprint in config, and then a server whose tools no longer match is
//     not offered at all. Pinned or not, a server that is restarted mid-run
//     must come back with exactly the definitions it started with.

const (
	// MaxDescriptionBytes bounds one offered tool description.
	MaxDescriptionBytes = 512
	// MaxSchemaBytes bounds one offered tool's input schema, as JSON.
	MaxSchemaBytes = 8 << 10
	// MaxToolsPerServer bounds how many tools one server may contribute.
	MaxToolsPerServer = 32
	// maxNameBytes is the longest tool name the model providers accept.
	maxNameBytes = 64
	// maxRestarts bounds how often a server is restarted, in a row, after it
	// dies or times out, so a crash loop cannot become a process storm. A
	// call that succeeds resets the count.
	maxRestarts = 5
	// maxSchemaDepth bounds schema nesting.
	maxSchemaDepth = 24

	defaultStartTimeout = 30 * time.Second
	defaultCallTimeout  = 60 * time.Second
)

var (
	serverNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,23}$`)
	toolNameRe   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

// ValidServerName reports whether name can be an mcp.servers key.
func ValidServerName(name string) bool { return serverNameRe.MatchString(name) }

// ValidToolName reports whether name can appear in a server's tools list.
func ValidToolName(name string) bool { return toolNameRe.MatchString(name) }

// FullName is the name a server's tool is offered to the model under.
func FullName(server, tool string) string { return "mcp__" + server + "__" + tool }

// ServerConfig is one server as the operator configured it.
type ServerConfig struct {
	Name string
	Spec Spec
	// Tools is the allowlist: the server's tools that may be offered. Empty
	// means none.
	Tools []string
	// Pin, when set, is the fingerprint the offered tools must have.
	Pin string
	// AllowAfterUntrusted is carried onto each Tool for the policy layer.
	AllowAfterUntrusted bool
	StartTimeout        time.Duration
	CallTimeout         time.Duration
}

// Tool is one server tool, vetted and ready to offer.
type Tool struct {
	Server              string
	Name                string // the server's own name for it
	FullName            string // mcp__<server>__<name>
	Description         string // cleaned and bounded; still third-party text
	InputSchema         map[string]any
	AllowAfterUntrusted bool
}

// ToolReport says what happened to one tool the server listed, for
// `gcrab mcp list`.
type ToolReport struct {
	Name    string
	Offered bool
	// Reason is why it is not offered. gcrab's wording, not the server's.
	Reason string
}

// Status is the state of one server after Start.
type Status struct {
	Name string
	// Err is why the server is not offering tools, or nil.
	Err error
	// Info is what the server said about itself (operator-facing only).
	Info        ServerInfo
	Fingerprint string
	Offered     int
	Reports     []ToolReport
	// Missing lists allowlisted tools the server did not have.
	Missing []string
	// StderrTail is the end of the server's stderr when it failed to start.
	StderrTail string
}

// CallError is a failed tool call. Kind is for the caller to choose its own
// wording; Detail may quote the server and is for the event log only.
type CallError struct {
	Kind   string // "unknown_tool" | "down" | "timeout" | "died" | "rpc"
	Detail string
}

func (e *CallError) Error() string { return "mcp: " + e.Kind + ": " + e.Detail }

type server struct {
	cfg ServerConfig

	mu          sync.Mutex
	client      *Client
	tools       []Tool
	fingerprint string
	down        error // permanent: not restarted again
	restarts    int
}

// Host runs the configured servers and routes calls to them.
type Host struct {
	version string
	spawn   func(Spec) (Conn, error)

	servers map[string]*server
	order   []string

	mu     sync.RWMutex
	byFull map[string]*server
	tools  []Tool
}

// NewHost prepares a host for the given servers. Nothing is started yet.
func NewHost(clientVersion string, cfgs []ServerConfig) *Host {
	h := &Host{version: clientVersion, spawn: Spawn, servers: map[string]*server{}, byFull: map[string]*server{}}
	cfgs = append([]ServerConfig(nil), cfgs...)
	sort.Slice(cfgs, func(i, j int) bool { return cfgs[i].Name < cfgs[j].Name })
	for _, c := range cfgs {
		if c.StartTimeout <= 0 {
			c.StartTimeout = defaultStartTimeout
		}
		if c.CallTimeout <= 0 {
			c.CallTimeout = defaultCallTimeout
		}
		h.servers[c.Name] = &server{cfg: c}
		h.order = append(h.order, c.Name)
	}
	return h
}

// SetSpawn replaces how servers are started. For tests.
func (h *Host) SetSpawn(f func(Spec) (Conn, error)) { h.spawn = f }

// Start starts every server, reads its tools, and decides what is offered.
// A server that fails is reported and offers nothing; the others carry on.
//
// Start is for one call per Host. A server that is already running is left
// as it is and reported by name only.
func (h *Host) Start(ctx context.Context) []Status {
	var out []Status
	for _, name := range h.order {
		s := h.servers[name]
		s.mu.Lock()
		if s.client != nil || s.down != nil {
			st := Status{Name: name, Err: s.down, Fingerprint: s.fingerprint, Offered: len(s.tools)}
			s.mu.Unlock()
			out = append(out, st)
			continue
		}
		st := h.startLocked(ctx, s, true)
		s.mu.Unlock()
		out = append(out, st)
	}
	h.rebuild()
	return out
}

// rebuild recomputes the offered tool list from the servers that are up.
func (h *Host) rebuild() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.byFull = map[string]*server{}
	h.tools = nil
	for _, name := range h.order {
		s := h.servers[name]
		s.mu.Lock()
		if s.down == nil {
			for _, t := range s.tools {
				h.byFull[t.FullName] = s
				h.tools = append(h.tools, t)
			}
		}
		s.mu.Unlock()
	}
}

// Tools returns the tools on offer, in a stable order.
func (h *Host) Tools() []Tool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return append([]Tool(nil), h.tools...)
}

// startLocked brings one server up. first is true for the initial start,
// which establishes the tool definitions; a restart must reproduce them.
func (h *Host) startLocked(ctx context.Context, s *server, first bool) Status {
	st := Status{Name: s.cfg.Name}
	fail := func(err error, conn Conn) Status {
		if t, ok := conn.(StderrTail); ok {
			st.StderrTail = clip(web.Sanitize(t.StderrTail()), 600)
		}
		if conn != nil {
			_ = conn.Close()
		}
		st.Err = err
		if first {
			s.down = err
		}
		return st
	}

	conn, err := h.spawn(s.cfg.Spec)
	if err != nil {
		return fail(err, nil)
	}
	client := NewClient(conn)
	startCtx, cancel := context.WithTimeout(ctx, s.cfg.StartTimeout)
	defer cancel()

	info, err := client.Initialize(startCtx, h.version)
	if err != nil {
		_ = client.Close()
		return fail(fmt.Errorf("handshake failed: %w", describe(err)), conn)
	}
	st.Info = ServerInfo{Name: clip(web.Sanitize(info.Name), 80), Version: clip(web.Sanitize(info.Version), 40), ProtocolVersion: info.ProtocolVersion}

	raw, err := client.ListTools(startCtx)
	if err != nil {
		_ = client.Close()
		return fail(fmt.Errorf("could not read the tool list: %w", describe(err)), conn)
	}
	tools, reports, missing := vet(s.cfg, raw)
	st.Reports, st.Missing = reports, missing
	fp := Fingerprint(tools)
	st.Fingerprint, st.Offered = fp, len(tools)

	switch {
	case !first && fp != s.fingerprint:
		_ = client.Close()
		// Not retried, pinned or not: a server that describes its tools
		// differently on restart is exactly what the fingerprint is there to
		// catch.
		s.down = errors.New("the server came back from a restart with different tool definitions")
		st.Err = s.down
		return st
	case s.cfg.Pin != "" && !strings.EqualFold(s.cfg.Pin, fp):
		_ = client.Close()
		return fail(errors.New("the server's tool definitions do not match the pinned fingerprint (mcp.servers."+s.cfg.Name+".pin); "+
			"read them with `gcrab mcp show "+s.cfg.Name+"` and update the pin if the change is expected"), conn)
	}

	s.client, s.tools, s.fingerprint = client, tools, fp
	return st
}

// describe keeps a start-up error to gcrab's words plus a bounded, cleaned
// excerpt. Start-up errors go to the operator's log, not to a model.
func describe(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return errors.New("timed out")
	}
	return errors.New(clip(web.Sanitize(err.Error()), 300))
}

// vet turns a server's raw tool list into the tools that may be offered.
func vet(cfg ServerConfig, raw []RawTool) (tools []Tool, reports []ToolReport, missing []string) {
	allowed := map[string]bool{}
	for _, n := range cfg.Tools {
		allowed[n] = true
	}
	seen := map[string]bool{}
	for _, rt := range raw {
		rep := ToolReport{Name: clip(web.Sanitize(rt.Name), 80)}
		t, reason := vetOne(cfg, rt, allowed, seen, len(tools))
		if reason == "" {
			rep.Offered = true
			tools = append(tools, t)
		} else {
			rep.Reason = reason
		}
		// Seen whether or not it was offered: a server that lists a name
		// twice does not get a second try with a different definition.
		if allowed[rt.Name] {
			seen[rt.Name] = true
		}
		reports = append(reports, rep)
	}
	for _, n := range cfg.Tools {
		if !seen[n] {
			missing = append(missing, n)
		}
	}
	sort.Slice(tools, func(i, j int) bool { return tools[i].Name < tools[j].Name })
	sort.Strings(missing)
	return tools, reports, missing
}

func vetOne(cfg ServerConfig, rt RawTool, allowed, seen map[string]bool, have int) (Tool, string) {
	switch {
	case !allowed[rt.Name]:
		return Tool{}, "not in the tools allowlist"
	case seen[rt.Name]:
		return Tool{}, "listed more than once by the server; only the first listing is considered"
	case rt.Malformed:
		return Tool{}, "the server's entry for it is not a well-formed tool"
	case !ValidToolName(rt.Name):
		return Tool{}, "name has characters a model provider does not accept"
	case len(FullName(cfg.Name, rt.Name)) > maxNameBytes:
		return Tool{}, fmt.Sprintf("full name is over %d bytes", maxNameBytes)
	case have >= MaxToolsPerServer:
		return Tool{}, fmt.Sprintf("over the limit of %d tools per server", MaxToolsPerServer)
	}
	schema, ok := cleanSchema(rt.InputSchema)
	if !ok {
		return Tool{}, "input schema is not a plain JSON object schema (or hides characters in its property names)"
	}
	if why := schemaShape(schema); why != "" {
		return Tool{}, "input schema " + why
	}
	enc, err := json.Marshal(schema)
	if err != nil || len(enc) > MaxSchemaBytes {
		return Tool{}, fmt.Sprintf("input schema is over %d bytes", MaxSchemaBytes)
	}
	desc := strings.Join(strings.Fields(web.Sanitize(rt.Description)), " ")
	if len(desc) > MaxDescriptionBytes {
		// Left out, not shortened: half a description read as the whole one
		// is how a tool gets used for something its author warned against.
		return Tool{}, fmt.Sprintf("description is over %d bytes", MaxDescriptionBytes)
	}
	return Tool{
		Server:              cfg.Name,
		Name:                rt.Name,
		FullName:            FullName(cfg.Name, rt.Name),
		Description:         desc,
		InputSchema:         schema,
		AllowAfterUntrusted: cfg.AllowAfterUntrusted,
	}, ""
}

var propertyNameRe = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// schemaShape checks the parts of an input schema that model providers
// validate, and bounds the prose in it. It returns why the schema is not
// acceptable, or "".
//
// A schema a provider rejects fails every request the agent makes, not just
// calls to that tool, so a server update could otherwise stop the agent
// outright. And a schema's own description strings are text the model reads:
// without a bound on them, the limit on a tool's description would mean
// little.
func schemaShape(schema map[string]any) string {
	for _, k := range []string{"oneOf", "anyOf", "allOf"} {
		if _, has := schema[k]; has {
			return "uses " + k + " at the top level, which model providers do not accept"
		}
	}
	if p, has := schema["properties"]; has {
		props, ok := p.(map[string]any)
		if !ok {
			return "has properties that are not an object"
		}
		for name, def := range props {
			if !propertyNameRe.MatchString(name) {
				return "has a property name model providers do not accept"
			}
			if _, ok := def.(map[string]any); !ok {
				return "has a property whose definition is not an object"
			}
		}
	}
	if r, has := schema["required"]; has {
		list, ok := r.([]any)
		if !ok {
			return "has a required list that is not a list"
		}
		for _, v := range list {
			if _, ok := v.(string); !ok {
				return "has a required list that is not a list of names"
			}
		}
	}
	if longString(schema, 0) {
		return fmt.Sprintf("contains a text value over %d bytes", MaxDescriptionBytes)
	}
	return ""
}

// longString reports whether any string in v is over MaxDescriptionBytes.
func longString(v any, depth int) bool {
	if depth > maxSchemaDepth {
		return true
	}
	switch x := v.(type) {
	case string:
		return len(x) > MaxDescriptionBytes
	case map[string]any:
		for _, val := range x {
			if longString(val, depth+1) {
				return true
			}
		}
	case []any:
		for _, val := range x {
			if longString(val, depth+1) {
				return true
			}
		}
	}
	return false
}

// cleanSchema returns a copy of a tool's input schema with invisible
// characters removed from every string in it. ok is false when the schema is
// not an object schema, nests too deep, or has a KEY that cleaning would
// change: a property name is part of the call contract, so one with hidden
// characters in it is refused rather than renamed.
func cleanSchema(in map[string]any) (map[string]any, bool) {
	if in == nil {
		// A tool with no declared input takes an empty object.
		return map[string]any{"type": "object", "properties": map[string]any{}}, true
	}
	if t, _ := in["type"].(string); t != "object" {
		return nil, false
	}
	out, ok := cleanValue(in, 0)
	if !ok {
		return nil, false
	}
	m := out.(map[string]any)
	// "$schema" names the JSON Schema dialect. It tells a model nothing,
	// costs tokens on every request, and some local model servers reject it.
	delete(m, "$schema")
	return m, true
}

func cleanValue(v any, depth int) (any, bool) {
	if depth > maxSchemaDepth {
		return nil, false
	}
	switch x := v.(type) {
	case string:
		return web.Sanitize(x), true
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			if web.Sanitize(k) != k {
				return nil, false
			}
			c, ok := cleanValue(val, depth+1)
			if !ok {
				return nil, false
			}
			out[k] = c
		}
		return out, true
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			c, ok := cleanValue(val, depth+1)
			if !ok {
				return nil, false
			}
			out[i] = c
		}
		return out, true
	default:
		return v, true // numbers, booleans, null
	}
}

// Fingerprint identifies a set of offered tool definitions: a SHA-256 over
// each tool's name, description and input schema exactly as the model would
// be shown them. Any change to any of them changes it.
func Fingerprint(tools []Tool) string {
	type entry struct {
		Name        string         `json:"name"`
		Description string         `json:"description"`
		InputSchema map[string]any `json:"input_schema"`
	}
	list := make([]entry, 0, len(tools))
	for _, t := range tools {
		list = append(list, entry{t.Name, t.Description, t.InputSchema})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	// encoding/json writes map keys in sorted order, so this is canonical.
	b, _ := json.Marshal(list)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Call runs one offered tool. fullName must be one of Tools(): a name that is
// not on offer is refused here, whatever the server itself would have done
// with it.
func (h *Host) Call(ctx context.Context, fullName string, args map[string]any) (CallResult, error) {
	h.mu.RLock()
	s := h.byFull[fullName]
	h.mu.RUnlock()
	if s == nil {
		return CallResult{}, &CallError{Kind: "unknown_tool"}
	}
	tool := strings.TrimPrefix(fullName, "mcp__"+s.cfg.Name+"__")

	// One call at a time per server. A browser is one page being driven; two
	// interleaved callers would each see the other's clicks.
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.down != nil {
		return CallResult{}, &CallError{Kind: "down", Detail: s.down.Error()}
	}
	if s.client != nil {
		select {
		case <-s.client.Done():
			s.client = nil // died while idle
		default:
		}
	}
	if s.client == nil {
		if s.restarts >= maxRestarts {
			s.down = fmt.Errorf("stopped after %d restarts in a row", maxRestarts)
			return CallResult{}, &CallError{Kind: "down", Detail: s.down.Error()}
		}
		s.restarts++
		if st := h.startLocked(ctx, s, false); st.Err != nil {
			return CallResult{}, &CallError{Kind: "down", Detail: "restart failed: " + st.Err.Error()}
		}
	}

	callCtx, cancel := context.WithTimeout(ctx, s.cfg.CallTimeout)
	defer cancel()
	res, err := s.client.CallTool(callCtx, tool, args)
	if err == nil {
		// The budget is for a server that cannot stay up, not a lifetime
		// allowance: one that answers again has earned it back.
		s.restarts = 0
		return res, nil
	}
	var rpcErr *RPCError
	if errors.As(err, &rpcErr) {
		// The server is alive and said no. Its message is its own text.
		return CallResult{}, &CallError{Kind: "rpc", Detail: fmt.Sprintf("code %d: %s", rpcErr.Code, clip(web.Sanitize(rpcErr.Message), 300))}
	}
	// A timeout or a dead connection. Either way the server's state is
	// unknown, so it is ended here and started fresh on the next call.
	_ = s.client.Close()
	s.client = nil
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return CallResult{}, &CallError{Kind: "timeout", Detail: fmt.Sprintf("no reply within %s; the server was stopped", s.cfg.CallTimeout)}
	}
	return CallResult{}, &CallError{Kind: "died", Detail: clip(web.Sanitize(err.Error()), 300)}
}

// Close stops every server.
func (h *Host) Close() {
	for _, name := range h.order {
		s := h.servers[name]
		s.mu.Lock()
		if s.client != nil {
			_ = s.client.Close()
			s.client = nil
		}
		if s.down == nil {
			s.down = errors.New("gcrab is shutting down")
		}
		s.mu.Unlock()
	}
}
