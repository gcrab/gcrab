package service

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/gcrab/gcrab/harness"
	"github.com/gcrab/gcrab/internal/config"
	"github.com/gcrab/gcrab/internal/provider"
)

// fake asks for one "build" call on its first call of each turn, then answers.
type fake struct {
	mu    sync.Mutex
	n     int
	tools bool
	last  []harness.Message
	opts  provider.CallOptions
}

func (f *fake) Name() string { return "fake" }

func (f *fake) Chat(ctx context.Context, _ string, msgs []harness.Message, defs []harness.ToolDef, _ int) (*harness.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	f.last, f.opts = msgs, provider.CallOptionsFrom(ctx)
	if on := f.opts.OnText; on != nil {
		on("hel")
		on("lo")
	}
	if f.tools && len(defs) > 0 && len(msgs[len(msgs)-1].ToolOutcomes) == 0 {
		return &harness.Response{StopReason: "tool_use", InputTokens: 10, OutputTokens: 2,
			ToolUses: []harness.ToolUse{{ID: "t1", Name: "build", Input: map[string]any{"what": "robot"}}}}, nil
	}
	return &harness.Response{Text: "hello", StopReason: "end_turn", InputTokens: 10, OutputTokens: 2, Model: "claude-haiku-5-5"}, nil
}

func newServer(t *testing.T, f *fake, sc config.ServiceConfig) (*Server, *harness.Agent) {
	t.Helper()
	if sc.Routes == nil {
		sc.Routes = map[string]config.RouteConfig{"easy": {Model: "claude-haiku-5-5", Effort: "low"}}
	}
	a, err := harness.New(harness.Options{DataDir: t.TempDir(), Provider: f, Model: "claude-sonnet-5-6",
		MemoryMode: "deny", NoLimits: true, Routes: Routes(sc)})
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(a, sc, "claude-sonnet-5-6", "test")
	if err != nil {
		t.Fatal(err)
	}
	return s, a
}

func post(t *testing.T, h http.Handler, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
	return w
}

// toolSocket serves tool callbacks on a Unix socket and records what came.
func toolSocket(t *testing.T, reply string) (string, *[]map[string]any) {
	t.Helper()
	dir, err := os.MkdirTemp("", "gct")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "t.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var got []map[string]any
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		mu.Lock()
		got = append(got, m)
		mu.Unlock()
		io.WriteString(w, reply)
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return "unix:" + path, &got
}

func TestCompleteRoute(t *testing.T) {
	f := &fake{}
	s, _ := newServer(t, f, config.ServiceConfig{})
	w := post(t, s.Handler(), "/v1/complete", `{"session":"user-1:story","route":"easy","messages":[{"role":"user","text":"a story"}]}`)
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	var out replyOut
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	if out.Text != "hello" || out.Usage.Calls != 1 || f.opts.Model != "claude-haiku-5-5" || f.opts.Effort != "low" {
		t.Fatalf("out=%+v opts=%+v", out, f.opts)
	}
}

func TestModelAllowlist(t *testing.T) {
	s, _ := newServer(t, &fake{}, config.ServiceConfig{})
	w := post(t, s.Handler(), "/v1/complete", `{"session":"s","model":"claude-fable-5-2","messages":[{"role":"user","text":"x"}]}`)
	if w.Code != 400 {
		t.Fatalf("a model outside the allowlist got %d", w.Code)
	}
	w = post(t, s.Handler(), "/v1/complete", `{"session":"s","model":"claude-haiku-5-5","messages":[{"role":"user","text":"x"}]}`)
	if w.Code != 200 {
		t.Fatalf("a route's model got %d %s", w.Code, w.Body)
	}
}

func TestUnknownFieldRejected(t *testing.T) {
	s, _ := newServer(t, &fake{}, config.ServiceConfig{})
	if w := post(t, s.Handler(), "/v1/complete", `{"session":"s","mdoel":"x","messages":[{"role":"user","text":"x"}]}`); w.Code != 400 {
		t.Fatalf("a misspelt field got %d", w.Code)
	}
}

func TestTurnWithCallbackTool(t *testing.T) {
	cb, got := toolSocket(t, `{"content":"built it","meta":{"decision":"allow"}}`)
	f := &fake{tools: true}
	s, a := newServer(t, f, config.ServiceConfig{ToolCallbacks: []string{cb}})
	body := `{"session":"user-1:builder","text":"make a robot","tool_callback":"` + cb + `",
	  "tools":[{"name":"build","description":"builds","input_schema":{"type":"object"}}]}`
	w := post(t, s.Handler(), "/v1/turn", body)
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if len(*got) != 1 || (*got)[0]["tool"] != "build" || (*got)[0]["session"] != "user-1:builder" {
		t.Fatalf("callback got %v", *got)
	}
	if o := f.last[len(f.last)-1].ToolOutcomes; len(o) != 1 || o[0].Content != "built it" {
		t.Fatalf("tool result = %+v", o)
	}
	// The callback's "decision" stays nested: it cannot forge a policy record.
	log, _ := harness.Replay(a.DataDir(), "user-1:builder")
	if strings.Contains(log, "policy_decision") || strings.Contains(log, "decision=allow") {
		t.Fatalf("callback metadata reached the policy record:\n%s", log)
	}
}

func TestTurnCallbackNotListed(t *testing.T) {
	s, _ := newServer(t, &fake{tools: true}, config.ServiceConfig{ToolCallbacks: []string{"unix:/run/a.sock"}})
	body := `{"session":"s","text":"x","tool_callback":"http://127.0.0.1:9/x","tools":[{"name":"build"}]}`
	if w := post(t, s.Handler(), "/v1/turn", body); w.Code != 400 {
		t.Fatalf("an unlisted callback got %d", w.Code)
	}
}

func TestCallbackConfigChecked(t *testing.T) {
	for _, cb := range []string{"http://10.0.0.5/x", "https://127.0.0.1/x", "unix:relative.sock", "http://user:pw@127.0.0.1/x", "http://localhost/x"} {
		if err := checkCallback(cb); err == nil {
			t.Errorf("callback %q accepted", cb)
		}
	}
	for _, cb := range []string{"http://127.0.0.1:8790/tool", "http://[::1]:8790/tool", "unix:/run/inventling/tools.sock"} {
		if err := checkCallback(cb); err != nil {
			t.Errorf("callback %q refused: %v", cb, err)
		}
	}
}

func TestStreamNDJSON(t *testing.T) {
	s, _ := newServer(t, &fake{}, config.ServiceConfig{})
	w := post(t, s.Handler(), "/v1/turn", `{"session":"s","text":"hi","stream":true}`)
	sc := bufio.NewScanner(w.Body)
	var types []string
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("bad line %q", sc.Text())
		}
		types = append(types, m["type"].(string))
	}
	if strings.Join(types, ",") != "text,text,done" {
		t.Fatalf("stream = %v", types)
	}
}

func TestDeleteAndPrune(t *testing.T) {
	s, a := newServer(t, &fake{}, config.ServiceConfig{})
	h := s.Handler()
	if w := post(t, h, "/v1/turn", `{"session":"user-9:builder","text":"hi"}`); w.Code != 200 {
		t.Fatal(w.Body)
	}
	r := httptest.NewRequest(http.MethodDelete, "/v1/sessions/user-9:builder", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if _, err := os.Stat(filepath.Join(a.DataDir(), "sessions", "user-9:builder.jsonl")); !os.IsNotExist(err) {
		t.Fatal("log survived delete")
	}
	if w := post(t, h, "/v1/prune", `{"older_than_hours":0}`); w.Code != 400 {
		t.Fatalf("prune with no age got %d", w.Code)
	}
	if w := post(t, h, "/v1/prune", `{"older_than_hours":24}`); w.Code != 200 {
		t.Fatalf("prune got %d", w.Code)
	}
}

func TestTokenAuth(t *testing.T) {
	tok := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tok, []byte("0123456789abcdef0123\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, _ := newServer(t, &fake{}, config.ServiceConfig{TokenFile: tok})
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/health", nil))
	if w.Code != 401 {
		t.Fatalf("no token got %d", w.Code)
	}
	r := httptest.NewRequest(http.MethodGet, "/v1/health", nil)
	r.Header.Set("Authorization", "Bearer 0123456789abcdef0123")
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("right token got %d", w.Code)
	}
}

func TestListenRules(t *testing.T) {
	s, _ := newServer(t, &fake{}, config.ServiceConfig{Listen: "0.0.0.0:0"})
	if _, err := s.Listen(); err == nil {
		t.Error("a non-loopback address was accepted")
	}
	s, _ = newServer(t, &fake{}, config.ServiceConfig{Listen: "127.0.0.1:0"})
	if _, err := s.Listen(); err == nil {
		t.Error("TCP without a token was accepted")
	}
	dir, _ := os.MkdirTemp("", "gcs")
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "g.sock")
	s, _ = newServer(t, &fake{}, config.ServiceConfig{Listen: "unix:" + sock})
	ln, err := s.Listen()
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	fi, _ := os.Stat(sock)
	if fi.Mode().Perm() != 0o660 {
		t.Errorf("socket mode = %v", fi.Mode().Perm())
	}
	// A regular file in the socket's place is left alone.
	file := filepath.Join(dir, "not-a-socket")
	_ = os.WriteFile(file, []byte("x"), 0o600)
	s, _ = newServer(t, &fake{}, config.ServiceConfig{Listen: "unix:" + file})
	if _, err := s.Listen(); err == nil {
		t.Error("a regular file was replaced by the socket")
	}
}

func TestDifficultyRequest(t *testing.T) {
	f := &fake{}
	sc := config.ServiceConfig{ValueRouting: &config.ValueRoutingConfig{Models: []config.ValueModelConfig{
		{Model: "claude-haiku-5-5", Score: 60}, {Model: "claude-sonnet-5-6", Score: 100},
	}}}
	a, err := harness.New(harness.Options{DataDir: t.TempDir(), Provider: f, MemoryMode: "deny", NoLimits: true, ValueRouting: Value(sc)})
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(a, sc, "claude-sonnet-5-6", "test")
	if err != nil {
		t.Fatal(err)
	}
	w := post(t, s.Handler(), "/v1/turn", `{"session":"s","text":"hi","difficulty":"easy"}`)
	if w.Code != 200 || f.opts.Model != "claude-haiku-5-5" || !f.opts.StepUp || f.opts.Fallbacks[0] != "claude-sonnet-5-6" {
		t.Fatalf("%d %s opts=%+v", w.Code, w.Body, f.opts)
	}
	if w := post(t, s.Handler(), "/v1/turn", `{"session":"s","text":"hi","difficulty":"brutal"}`); w.Code != 400 {
		t.Fatalf("unknown difficulty got %d", w.Code)
	}
}
