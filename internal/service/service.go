// Package service is `gcrab serve`: gcrab's loop behind a small JSON API on a
// Unix socket or a loopback port, for programs that are not written in Go.
//
// The caller owns its tools. A request lists the tools the model may use for
// that turn and names a callback address; when the model calls a tool, gcrab
// POSTs the call there and returns the caller's answer to the model. gcrab
// keeps what it always keeps: the hash-chained event log, the context budget,
// the daily and per-turn spend caps, prompt caching and model routing.
//
// Endpoints (all JSON; a request with "stream": true gets NDJSON back):
//
//	GET    /v1/health
//	GET    /v1/spend
//	POST   /v1/complete          one call, the caller sends the conversation
//	POST   /v1/turn              one turn of a stored session, with tools
//	DELETE /v1/sessions/{id}     erase a session's log and memory
//	POST   /v1/prune             erase sessions older than a given age
package service

import (
	"bufio"
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/gcrab/gcrab/harness"
	"github.com/gcrab/gcrab/internal/config"
)

// Server is one running service.
type Server struct {
	agent   *harness.Agent
	cfg     config.ServiceConfig
	model   string // the configured default model
	token   []byte
	allowed map[string]bool // models a request may name
	sem     chan struct{}
	version string
	// tool callbacks: the exact addresses a request may name
	callbacks map[string]bool
	client    func(target string) (*http.Client, string, error)
}

// New builds a Server around an agent. model is the configured default
// model; version is reported by /v1/health.
func New(agent *harness.Agent, cfg config.ServiceConfig, model, version string) (*Server, error) {
	if cfg.MaxConcurrent <= 0 {
		cfg.MaxConcurrent = 2
	}
	if cfg.MaxRequestBytes <= 0 {
		cfg.MaxRequestBytes = 32 << 20
	}
	if cfg.ToolTimeoutSeconds <= 0 {
		cfg.ToolTimeoutSeconds = 60
	}
	s := &Server{
		agent: agent, cfg: cfg, model: model, version: version,
		allowed:   map[string]bool{},
		sem:       make(chan struct{}, cfg.MaxConcurrent),
		callbacks: map[string]bool{},
	}
	if model != "" {
		s.allowed[model] = true
	}
	for _, m := range cfg.AllowModels {
		s.allowed[m] = true
	}
	for _, r := range cfg.Routes {
		s.allowed[r.Model] = true
		for _, f := range r.Fallbacks {
			s.allowed[f] = true
		}
	}
	if cfg.ValueRouting != nil {
		for _, m := range cfg.ValueRouting.Models {
			s.allowed[m.Model] = true
		}
	}
	if cfg.DefaultRoute != "" {
		if _, ok := cfg.Routes[cfg.DefaultRoute]; !ok {
			return nil, fmt.Errorf("service: default_route %q is not a route", cfg.DefaultRoute)
		}
	}
	for _, cb := range cfg.ToolCallbacks {
		if err := checkCallback(cb); err != nil {
			return nil, err
		}
		s.callbacks[cb] = true
	}
	if cfg.TokenFile != "" {
		b, err := os.ReadFile(cfg.TokenFile)
		if err != nil {
			return nil, fmt.Errorf("service: token_file: %w", err)
		}
		tok := bytes.TrimSpace(b)
		if len(tok) < 16 {
			return nil, errors.New("service: token_file holds fewer than 16 characters")
		}
		s.token = tok
	}
	s.client = callbackClient
	return s, nil
}

// Value converts the config's value routing for harness.Options (nil when
// not configured).
func Value(cfg config.ServiceConfig) *harness.ValueRouting {
	vc := cfg.ValueRouting
	if vc == nil {
		return nil
	}
	v := &harness.ValueRouting{Thresholds: vc.Thresholds, ScoresFile: vc.ScoresFile, MaxStepUps: vc.MaxStepUps}
	for _, m := range vc.Models {
		v.Models = append(v.Models, harness.ValueModel{Model: m.Model, Score: m.Score, Effort: m.Effort,
			InputUSDPerMTok: m.InputUSDPerMTok, OutputUSDPerMTok: m.OutputUSDPerMTok})
	}
	return v
}

// Routes converts the config's routes for harness.Options.
func Routes(cfg config.ServiceConfig) map[string]harness.Route {
	out := map[string]harness.Route{}
	for n, r := range cfg.Routes {
		out[n] = harness.Route{Model: r.Model, Effort: r.Effort, Thinking: r.Thinking,
			MaxOutputTokens: r.MaxOutputTokens, Fallbacks: r.Fallbacks}
	}
	return out
}

// Listen opens the configured address. A TCP address must be loopback and
// needs a token; a Unix socket replaces a stale socket file and gets
// SocketMode.
func (s *Server) Listen() (net.Listener, error) {
	addr := s.cfg.Listen
	if addr == "" {
		return nil, errors.New("service: listen is empty (use unix:/path.sock or 127.0.0.1:port)")
	}
	if path, ok := strings.CutPrefix(addr, "unix:"); ok {
		if fi, err := os.Lstat(path); err == nil {
			if fi.Mode()&os.ModeSocket == 0 {
				return nil, fmt.Errorf("service: %s exists and is not a socket", path)
			}
			_ = os.Remove(path)
		}
		ln, err := net.Listen("unix", path)
		if err != nil {
			return nil, err
		}
		mode := os.FileMode(0o660)
		if s.cfg.SocketMode != 0 {
			mode = os.FileMode(s.cfg.SocketMode) & 0o777
		}
		if err := os.Chmod(path, mode); err != nil {
			_ = ln.Close()
			return nil, err
		}
		return ln, nil
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("service: listen %q: %w", addr, err)
	}
	if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return nil, fmt.Errorf("service: listen %q is not a loopback address", addr)
	}
	if s.token == nil {
		return nil, errors.New("service: a TCP listen address needs token_file (any local process can reach a loopback port)")
	}
	return net.Listen("tcp", addr)
}

// Handler is the HTTP API.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/health", s.health)
	mux.HandleFunc("/v1/spend", s.spend)
	mux.HandleFunc("/v1/complete", s.complete)
	mux.HandleFunc("/v1/turn", s.turn)
	mux.HandleFunc("/v1/prune", s.prune)
	mux.HandleFunc("/v1/sessions/", s.deleteSession)
	return s.auth(mux)
}

// Serve runs until ctx ends, pruning old sessions if retain_hours is set.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	srv := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second}
	if s.cfg.RetainHours > 0 {
		go s.retain(ctx)
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	select {
	case <-ctx.Done():
		sctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
		return nil
	case err := <-errc:
		return err
	}
}

func (s *Server) retain(ctx context.Context) {
	age := time.Duration(s.cfg.RetainHours) * time.Hour
	t := time.NewTicker(10 * time.Minute)
	defer t.Stop()
	for {
		if gone, err := s.agent.Prune(age); err != nil {
			log.Printf("gcrab serve: retention: %v", err)
		} else if len(gone) > 0 {
			log.Printf("gcrab serve: retention deleted %d session(s)", len(gone))
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (s *Server) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.token != nil {
			got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if subtle.ConstantTimeCompare([]byte(got), s.token) != 1 {
				writeErr(w, http.StatusUnauthorized, "missing or wrong bearer token")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// --- request shapes ---

type imageIn struct {
	MediaType string `json:"media_type"`
	Data      string `json:"data"` // base64
}

type messageIn struct {
	Role   string    `json:"role"`
	Text   string    `json:"text"`
	Images []imageIn `json:"images,omitempty"`
}

type toolIn struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"input_schema"`
}

type common struct {
	Session    string         `json:"session"`
	System     string         `json:"system"`
	Route      string         `json:"route"`
	Difficulty string         `json:"difficulty"`
	Model      string         `json:"model"`
	Effort     string         `json:"effort"`
	Thinking   string         `json:"thinking"`
	JSONSchema map[string]any `json:"json_schema"`
	NoCache    bool           `json:"no_cache"`
	Stream     bool           `json:"stream"`

	MaxOutputTokens int     `json:"max_output_tokens"`
	MaxToolTurns    int     `json:"max_tool_turns"`
	MaxUSD          float64 `json:"max_usd"`
	MaxTokens       int     `json:"max_tokens"`
}

type completeReq struct {
	common
	Messages []messageIn `json:"messages"`
}

type turnReq struct {
	common
	Text         string    `json:"text"`
	Images       []imageIn `json:"images,omitempty"`
	Tools        []toolIn  `json:"tools"`
	ToolCallback string    `json:"tool_callback"`
}

type usageOut struct {
	Calls      int      `json:"calls"`
	Input      int      `json:"input_tokens"`
	Output     int      `json:"output_tokens"`
	CacheRead  int      `json:"cache_read_tokens"`
	CacheWrite int      `json:"cache_write_tokens"`
	USD        float64  `json:"usd"`
	Models     []string `json:"models"`
	StopReason string   `json:"stop_reason"`
	Stopped    string   `json:"stopped,omitempty"`
}

type replyOut struct {
	Type  string   `json:"type,omitempty"` // "done" in a stream
	Text  string   `json:"text"`
	Usage usageOut `json:"usage"`
}

func toUsage(u harness.Usage) usageOut {
	models := u.Models
	if models == nil {
		models = []string{}
	}
	return usageOut{Calls: u.Calls, Input: u.Input, Output: u.Output, CacheRead: u.CacheRead,
		CacheWrite: u.CacheWrite, USD: u.USD, Models: models, StopReason: u.StopReason, Stopped: u.Stopped}
}

// --- handlers ---

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "version": s.version})
}

func (s *Server) spend(w http.ResponseWriter, r *http.Request) {
	tok, usd, priced, lim := s.agent.Spend()
	writeJSON(w, http.StatusOK, map[string]any{
		"day": time.Now().UTC().Format("2006-01-02"), "tokens": tok, "usd": usd, "priced": priced,
		"daily_usd_cap": lim.DailyUSD, "daily_token_cap": lim.DailyTokens,
	})
}

func (s *Server) decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "use POST")
		return false
	}
	body := http.MaxBytesReader(w, r.Body, s.cfg.MaxRequestBytes)
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, "bad request body: "+err.Error())
		return false
	}
	return true
}

// options checks a request's common fields and turns them into TurnOptions.
func (s *Server) options(c common) (harness.TurnOptions, error) {
	if strings.TrimSpace(c.Session) == "" {
		return harness.TurnOptions{}, errors.New("session is required")
	}
	if len(c.Session) > 128 {
		return harness.TurnOptions{}, errors.New("session is longer than 128 characters")
	}
	if c.Model != "" && !s.allowed[c.Model] {
		return harness.TurnOptions{}, fmt.Errorf("model %q is not in allow_models or any route", c.Model)
	}
	route := c.Route
	if route == "" && c.Model == "" && c.Difficulty == "" {
		route = s.cfg.DefaultRoute
	}
	return harness.TurnOptions{
		Route: route, Difficulty: c.Difficulty, Model: c.Model, Effort: c.Effort, Thinking: c.Thinking,
		JSONSchema: c.JSONSchema, NoCache: c.NoCache, System: c.System,
		MaxOutputTokens: c.MaxOutputTokens, MaxToolTurns: c.MaxToolTurns,
		MaxUSD: c.MaxUSD, MaxTokens: c.MaxTokens,
	}, nil
}

func decodeImages(in []imageIn) ([]harness.Image, error) {
	out := make([]harness.Image, 0, len(in))
	for i, im := range in {
		b, err := base64.StdEncoding.DecodeString(im.Data)
		if err != nil {
			return nil, fmt.Errorf("image %d: data is not base64", i)
		}
		out = append(out, harness.Image{MediaType: im.MediaType, Data: b})
	}
	return out, nil
}

// acquire takes a slot, or answers 503 when the request's context ends first.
func (s *Server) acquire(w http.ResponseWriter, r *http.Request) bool {
	select {
	case s.sem <- struct{}{}:
		return true
	case <-r.Context().Done():
		writeErr(w, http.StatusServiceUnavailable, "busy")
		return false
	}
}

func (s *Server) release() { <-s.sem }

func (s *Server) complete(w http.ResponseWriter, r *http.Request) {
	var req completeReq
	if !s.decode(w, r, &req) {
		return
	}
	o, err := s.options(req.common)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	msgs := make([]harness.Message, 0, len(req.Messages))
	for i, m := range req.Messages {
		imgs, err := decodeImages(m.Images)
		if err != nil {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("message %d: %v", i, err))
			return
		}
		msgs = append(msgs, harness.Message{Role: m.Role, Text: m.Text, Images: imgs})
	}
	if !s.acquire(w, r) {
		return
	}
	defer s.release()
	s.run(w, r, req.Stream, &o, func(ctx context.Context) (harness.Reply, error) {
		return s.agent.Complete(ctx, req.Session, req.System, msgs, o)
	})
}

func (s *Server) turn(w http.ResponseWriter, r *http.Request) {
	var req turnReq
	if !s.decode(w, r, &req) {
		return
	}
	o, err := s.options(req.common)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(req.Text) == "" && len(req.Images) == 0 {
		writeErr(w, http.StatusBadRequest, "text or images is required")
		return
	}
	if o.Images, err = decodeImages(req.Images); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	tools := []harness.Tool{}
	if len(req.Tools) > 0 {
		if !s.callbacks[req.ToolCallback] {
			writeErr(w, http.StatusBadRequest, "tool_callback must be one of the service's tool_callbacks")
			return
		}
		seen := map[string]bool{}
		for _, t := range req.Tools {
			if strings.TrimSpace(t.Name) == "" || seen[t.Name] {
				writeErr(w, http.StatusBadRequest, fmt.Sprintf("tool name %q is empty or repeated", t.Name))
				return
			}
			seen[t.Name] = true
			schema := t.InputSchema
			if schema == nil {
				schema = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			tools = append(tools, &callbackTool{
				srv: s, target: req.ToolCallback, session: req.Session,
				def: harness.ToolDef{Name: t.Name, Description: t.Description, InputSchema: schema},
			})
		}
	}
	o.Tools = tools
	if !s.acquire(w, r) {
		return
	}
	defer s.release()
	s.run(w, r, req.Stream, &o, func(ctx context.Context) (harness.Reply, error) {
		return s.agent.Turn(ctx, req.Session, req.Text, o, nil)
	})
}

// run answers with one JSON reply, or streams NDJSON lines: {"type":"text"}
// for each piece of text, then {"type":"done"} or {"type":"error"}.
func (s *Server) run(w http.ResponseWriter, r *http.Request, stream bool, o *harness.TurnOptions, call func(context.Context) (harness.Reply, error)) {
	if !stream {
		rep, err := call(r.Context())
		if err != nil {
			code := http.StatusBadGateway
			if errors.Is(err, harness.ErrBadOptions) {
				code = http.StatusBadRequest
			}
			writeErr(w, code, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, replyOut{Text: rep.Text, Usage: toUsage(rep.Usage)})
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	var mu sync.Mutex
	enc := json.NewEncoder(w)
	emit := func(v any) {
		mu.Lock()
		defer mu.Unlock()
		_ = enc.Encode(v)
		if flusher != nil {
			flusher.Flush()
		}
	}
	o.OnText = func(d string) { emit(map[string]string{"type": "text", "text": d}) }
	rep, err := call(r.Context())
	if err != nil {
		emit(map[string]string{"type": "error", "error": err.Error()})
		return
	}
	emit(replyOut{Type: "done", Text: rep.Text, Usage: toUsage(rep.Usage)})
}

func (s *Server) deleteSession(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		writeErr(w, http.StatusMethodNotAllowed, "use DELETE")
		return
	}
	id, err := url.PathUnescape(strings.TrimPrefix(r.URL.EscapedPath(), "/v1/sessions/"))
	if err != nil || strings.TrimSpace(id) == "" || strings.Contains(id, "/") || len(id) > 128 {
		writeErr(w, http.StatusBadRequest, "bad session id")
		return
	}
	if err := s.agent.DeleteSession(id); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": id})
}

func (s *Server) prune(w http.ResponseWriter, r *http.Request) {
	var req struct {
		OlderThanHours float64 `json:"older_than_hours"`
	}
	if !s.decode(w, r, &req) {
		return
	}
	if req.OlderThanHours <= 0 {
		writeErr(w, http.StatusBadRequest, "older_than_hours must be above 0")
		return
	}
	gone, err := s.agent.Prune(time.Duration(req.OlderThanHours * float64(time.Hour)))
	if gone == nil {
		gone = []string{}
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"deleted": gone, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": gone})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

// --- tool callbacks ---

// checkCallback accepts "unix:/abs/path" or an http URL whose host is a
// loopback IP. The list is the operator's, so a request can only ever send
// tool calls to a place the operator chose.
func checkCallback(cb string) error {
	if path, ok := strings.CutPrefix(cb, "unix:"); ok {
		if !strings.HasPrefix(path, "/") {
			return fmt.Errorf("service: tool callback %q must be an absolute socket path", cb)
		}
		return nil
	}
	u, err := url.Parse(cb)
	if err != nil || u.Scheme != "http" || u.User != nil {
		return fmt.Errorf("service: tool callback %q must be unix:/path or http://127.0.0.1:port/path", cb)
	}
	ip := net.ParseIP(u.Hostname())
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("service: tool callback %q is not on a loopback IP", cb)
	}
	return nil
}

// callbackClient returns a client and URL for a callback address. A socket
// callback is reached at http://gcrab-tool/ over that socket. Redirects are
// never followed, so a callback cannot bounce a call somewhere else.
func callbackClient(target string) (*http.Client, string, error) {
	noRedirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if path, ok := strings.CutPrefix(target, "unix:"); ok {
		tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		}}
		return &http.Client{Transport: tr, CheckRedirect: noRedirect}, "http://gcrab-tool/", nil
	}
	tr := &http.Transport{Proxy: nil}
	return &http.Client{Transport: tr, CheckRedirect: noRedirect}, target, nil
}

type callbackTool struct {
	srv     *Server
	target  string
	session string
	def     harness.ToolDef
}

func (t *callbackTool) Def() harness.ToolDef { return t.def }

// maxToolResult bounds a callback's answer.
const maxToolResult = 1 << 20

func (t *callbackTool) Run(ctx context.Context, input map[string]any, _ harness.Approver) harness.Result {
	body, err := json.Marshal(map[string]any{"session": t.session, "tool": t.def.Name, "input": input})
	if err != nil {
		return harness.Result{Content: "tool input could not be encoded", IsError: true}
	}
	client, u, err := t.srv.client(t.target)
	if err != nil {
		return harness.Result{Content: "tool callback unavailable", IsError: true}
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(t.srv.cfg.ToolTimeoutSeconds)*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return harness.Result{Content: "tool callback unavailable", IsError: true}
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return harness.Result{Content: "the tool did not answer", IsError: true,
			Meta: map[string]any{"callback_error": err.Error()}}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(bufio.NewReader(resp.Body), maxToolResult+1))
	if err != nil || len(raw) > maxToolResult {
		return harness.Result{Content: "the tool's answer was too large or cut off", IsError: true}
	}
	if resp.StatusCode != http.StatusOK {
		return harness.Result{Content: fmt.Sprintf("the tool failed (HTTP %d)", resp.StatusCode), IsError: true}
	}
	var out struct {
		Content string         `json:"content"`
		IsError bool           `json:"is_error"`
		Meta    map[string]any `json:"meta"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return harness.Result{Content: "the tool's answer was not JSON", IsError: true}
	}
	// The caller's metadata is nested, never merged: keys such as
	// "decision" in the event log are gcrab's own and must not be forged.
	var meta map[string]any
	if len(out.Meta) > 0 {
		meta = map[string]any{"tool_meta": out.Meta}
	}
	return harness.Result{Content: out.Content, IsError: out.IsError, Meta: meta}
}
