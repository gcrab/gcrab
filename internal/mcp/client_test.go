package mcp

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gcrab/gcrab/internal/mcp/mcptest"
)

func ctxT(t *testing.T, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

func connect(t *testing.T, s *mcptest.Server) *Client {
	t.Helper()
	c := NewClient(s.Start())
	t.Cleanup(func() { _ = c.Close() })
	if _, err := c.Initialize(ctxT(t, 5*time.Second), "test"); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	return c
}

func TestHandshakeListAndCall(t *testing.T) {
	s := &mcptest.Server{
		PageSize: 2,
		Tools: []mcptest.Tool{
			{Name: "a", Description: "first", Schema: mcptest.DefaultSchema()},
			{Name: "b", Description: "second", Schema: mcptest.DefaultSchema()},
			{Name: "c", Description: "third", Schema: mcptest.DefaultSchema()},
		},
		// A banner on stdout is against the spec and common in practice.
		Junk: []string{"Server starting...", "{not json", ""},
	}
	c := connect(t, s)
	ctx := ctxT(t, 5*time.Second)

	tools, err := c.ListTools(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(tools) != 3 || tools[2].Name != "c" || tools[0].Description != "first" {
		t.Fatalf("paginated list came back wrong: %+v", tools)
	}

	res, err := c.CallTool(ctx, "a", map[string]any{"text": "hi\nthere"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != `echo {"text":"hi\nthere"}` || res.IsError {
		t.Fatalf("call result = %+v", res)
	}
	if got := s.Recorded(); len(got) != 1 || got[0] != `a {"text":"hi\nthere"}` {
		t.Fatalf("server recorded %q", got)
	}
}

func TestInitializeRefusesUnknownProtocolVersion(t *testing.T) {
	s := &mcptest.Server{ProtocolVersion: "1999-01-01"}
	conn := s.Start()
	c := NewClient(conn)
	defer c.Close()
	_, err := c.Initialize(ctxT(t, 5*time.Second), "test")
	if err == nil || !strings.Contains(err.Error(), "does not support") {
		t.Fatalf("an unsupported protocol version must fail the handshake, got %v", err)
	}
	if !conn.Closed() {
		t.Error("the connection must be closed after a failed version negotiation")
	}
}

// gcrab declares no client capabilities. A server that asks it to sample a
// model, or anything else, is told no; ping is answered; a tools/list_changed
// notification changes nothing.
func TestServerRequestsAreRefusedExceptPing(t *testing.T) {
	s := &mcptest.Server{AskClient: true, Tools: []mcptest.Tool{{Name: "a"}}}
	c := connect(t, s)
	res, err := c.CallTool(ctxT(t, 5*time.Second), "a", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Text, "ping={}") || !strings.Contains(res.Text, "sampling_error=true") {
		t.Fatalf("server saw the wrong answers to its own requests: %q", res.Text)
	}
}

func TestCallResultShapes(t *testing.T) {
	s := &mcptest.Server{}
	c := connect(t, s)
	ctx := ctxT(t, 5*time.Second)

	res, err := c.CallTool(ctx, "fail", map[string]any{"x": 1.0})
	if err != nil || !res.IsError || !strings.Contains(res.Text, "it broke") {
		t.Fatalf("isError result: %+v, %v", res, err)
	}

	res, err = c.CallTool(ctx, "image", nil)
	if err != nil || res.Text != "a caption" || res.Omitted["image"] != 1 {
		t.Fatalf("image content must be counted, not passed on: %+v, %v", res, err)
	}

	res, err = c.CallTool(ctx, "nested", nil)
	if err != nil || res.Text != `{"answer":42}` {
		t.Fatalf("structured-only result: %+v, %v", res, err)
	}

	_, err = c.CallTool(ctx, "rpcerr", nil)
	var rpcErr *RPCError
	if !errors.As(err, &rpcErr) || rpcErr.Code != -32602 {
		t.Fatalf("a JSON-RPC error must come back as *RPCError, got %v", err)
	}
	// The connection survives a server-side error.
	if _, err := c.CallTool(ctx, "ok", nil); err != nil {
		t.Fatalf("call after an RPC error: %v", err)
	}
}

func TestCallTimesOutAndLateReplyIsDropped(t *testing.T) {
	s := &mcptest.Server{}
	c := connect(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := c.CallTool(ctx, "hang", nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want deadline exceeded, got %v", err)
	}
	// The client itself is still usable; killing the server is Host's call.
	if _, err := c.CallTool(ctxT(t, 5*time.Second), "ok", nil); err != nil {
		t.Fatalf("call after a timeout: %v", err)
	}
}

func TestServerDeathFailsPendingAndLaterCalls(t *testing.T) {
	s := &mcptest.Server{}
	c := connect(t, s)
	_, err := c.CallTool(ctxT(t, 5*time.Second), "die", nil)
	if !errors.Is(err, ErrClosed) {
		t.Fatalf("a call in flight when the server exits must fail with ErrClosed, got %v", err)
	}
	select {
	case <-c.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("Done was not closed after the server exited")
	}
	if _, err := c.CallTool(ctxT(t, time.Second), "ok", nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("a call on a dead connection must fail with ErrClosed, got %v", err)
	}
}

// scriptConn is a Conn whose "server" is a function, for malformed output.
type scriptConn struct {
	r    *io.PipeReader
	w    *io.PipeWriter
	once sync.Once
}

func newScriptConn(serve func(w io.Writer)) *scriptConn {
	r, w := io.Pipe()
	go func() { serve(w); _ = w.Close() }()
	return &scriptConn{r: r, w: w}
}
func (c *scriptConn) Read(p []byte) (int, error)  { return c.r.Read(p) }
func (c *scriptConn) Write(p []byte) (int, error) { return len(p), nil }
func (c *scriptConn) Close() error {
	c.once.Do(func() { _ = c.r.Close(); _ = c.w.Close() })
	return nil
}

// One message is one line and a line has a size limit. A server that sends
// more is disconnected; nothing is parsed out of the part that fit.
func TestOversizedMessageDisconnects(t *testing.T) {
	conn := newScriptConn(func(w io.Writer) {
		chunk := []byte(strings.Repeat("x", 64<<10))
		for i := 0; i < (maxMessageBytes/len(chunk))+2; i++ {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	})
	c := NewClient(conn)
	defer c.Close()
	select {
	case <-c.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("an over-long line did not end the connection")
	}
	if err := c.Err(); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("want a size-limit error, got %v", err)
	}
}

func TestJunkFloodDisconnects(t *testing.T) {
	conn := newScriptConn(func(w io.Writer) {
		for i := 0; i < maxJunkLines+10; i++ {
			if _, err := w.Write([]byte("log line, not protocol\n")); err != nil {
				return
			}
		}
		time.Sleep(5 * time.Second)
	})
	c := NewClient(conn)
	defer c.Close()
	select {
	case <-c.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("a flood of non-protocol lines did not end the connection")
	}
}

// A server that stops reading its stdin must not hold a caller past its
// deadline: the write happens beside the wait, not before it.
func TestBlockedWriteDoesNotOutliveDeadline(t *testing.T) {
	r, w := io.Pipe() // never read from: every Write blocks
	defer r.Close()
	outR, outW := io.Pipe()
	defer outW.Close()
	conn := &blockedConn{w: w, r: outR}
	c := NewClient(conn)
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := c.CallTool(ctx, "x", nil)
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 2*time.Second {
		t.Fatalf("want a prompt deadline error, got %v after %s", err, time.Since(start))
	}
}

type blockedConn struct {
	w *io.PipeWriter
	r *io.PipeReader
}

func (c *blockedConn) Read(p []byte) (int, error)  { return c.r.Read(p) }
func (c *blockedConn) Write(p []byte) (int, error) { return c.w.Write(p) }
func (c *blockedConn) Close() error                { _ = c.w.Close(); return c.r.Close() }

func TestResultTextIsBounded(t *testing.T) {
	c := connect(t, &mcptest.Server{})
	res, err := c.CallTool(ctxT(t, 10*time.Second), "big", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Text) != 100_000 || res.Truncated {
		t.Fatalf("a 100 KB result is under the bound and must arrive whole: %d bytes, truncated=%v", len(res.Text), res.Truncated)
	}
	res, err = c.CallTool(ctxT(t, 10*time.Second), "huge", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Text) > MaxResultBytes || !res.Truncated || !utf8.ValidString(res.Text) {
		t.Fatalf("a 400 KB result must be cut to the bound on a rune boundary: %d bytes, truncated=%v, valid=%v",
			len(res.Text), res.Truncated, utf8.ValidString(res.Text))
	}
}
