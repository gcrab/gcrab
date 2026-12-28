// Package mcp is a small Model Context Protocol client: the stdio transport
// and the tools half of the protocol, which is all gcrab uses.
//
// MCP is how gcrab grows tools without growing its binary. A browser, a
// database client or an issue tracker is somebody else's program that speaks
// newline-delimited JSON-RPC on its stdin and stdout; gcrab starts it, asks
// what tools it has, and calls the ones the operator listed.
//
// Trust runs one way. The server is a program the operator chose to install
// and run, with gcrab's own OS privileges, so it is trusted the way gcrab's
// config is. What it SAYS is not: tool descriptions, schemas, results and
// error messages are text a third party can shape (a web page the browser
// rendered, an issue someone else filed). So this package:
//
//   - bounds everything it reads (one message, one tool list, one result);
//   - never forwards free text from the server to the caller as an error
//     string the model would see: failures carry a Kind, and the detail is
//     kept apart for the operator's log;
//   - ignores what gcrab does not use: server "instructions", prompts,
//     resources, sampling, elicitation. A server request for any of them is
//     answered "method not found".
//
// The protocol core in this file has no os/exec in it and runs over any Conn,
// which is how the tests drive it and how a -tags=noexec build still links.
package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
)

// ProtocolVersion is the revision gcrab asks for. A server may answer with an
// older one; supportedVersions lists the ones whose tools calls are the same
// shape as the ones made here.
const ProtocolVersion = "2025-11-25"

var supportedVersions = map[string]bool{
	"2025-11-25": true, "2025-06-18": true, "2025-03-26": true, "2024-11-05": true,
}

const (
	// maxMessageBytes bounds one JSON-RPC message (one line). A server that
	// sends a longer one is disconnected: there is no partial parse of an
	// unbounded line.
	maxMessageBytes = 4 << 20
	// maxJunkLines is how many unparseable stdout lines in a row are
	// tolerated before the connection is dropped. The spec forbids
	// non-protocol output on stdout, but a banner line or two is common in
	// practice. A valid message resets the count.
	maxJunkLines = 64
	// maxServerRequestID bounds the id of a request the server makes of the
	// client, which the reply has to echo. Longer ones are not answered.
	maxServerRequestID = 256
	// maxPendingReplies bounds replies to server requests that are waiting
	// to be written. A server that asks faster than it reads is disconnected.
	maxPendingReplies = 8
	// MaxResultBytes bounds the text kept from one tool result.
	MaxResultBytes = 256 << 10
	// maxListPages and maxListedTools bound tools/list.
	maxListPages   = 20
	maxListedTools = 512
)

// Conn is a connection to one server: its stdout to read, its stdin to write.
// Close ends the server (for a subprocess: closes stdin, then kills it).
type Conn interface {
	io.Reader
	io.Writer
	Close() error
}

// RPCError is a JSON-RPC error object returned by the server. Message is
// server-chosen text: log it, never show it to a model.
type RPCError struct {
	Code    int
	Message string
}

func (e *RPCError) Error() string { return fmt.Sprintf("server error %d: %s", e.Code, e.Message) }

// ErrClosed is returned by calls made on, or interrupted by, a dead connection.
var ErrClosed = errors.New("mcp: connection closed")

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

type rpcReply struct {
	result json.RawMessage
	err    error
}

// Client speaks MCP over one Conn. It is safe for concurrent use, though
// gcrab makes one call at a time per server.
type Client struct {
	conn Conn

	wmu sync.Mutex // serialises writes: one message, one line

	mu      sync.Mutex
	nextID  int64
	pending map[int64]chan rpcReply
	closed  bool
	cause   error

	// replySlots bounds replies to server-made requests in flight.
	replySlots chan struct{}

	done chan struct{}
}

// NewClient starts reading from conn. Call Initialize before anything else.
func NewClient(conn Conn) *Client {
	c := &Client{conn: conn, pending: map[int64]chan rpcReply{}, done: make(chan struct{}),
		replySlots: make(chan struct{}, maxPendingReplies)}
	go c.readLoop()
	return c
}

// Close ends the connection and fails every call still waiting.
func (c *Client) Close() error {
	c.fail(ErrClosed)
	return nil
}

// Done is closed when the connection has ended, for any reason.
func (c *Client) Done() <-chan struct{} { return c.done }

// Err reports why the connection ended, once Done is closed.
func (c *Client) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cause
}

func (c *Client) fail(cause error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	c.cause = cause
	pending := c.pending
	c.pending = map[int64]chan rpcReply{}
	c.mu.Unlock()

	_ = c.conn.Close()
	for _, ch := range pending {
		ch <- rpcReply{err: cause}
	}
	close(c.done)
}

// readLine reads one newline-terminated line of at most max bytes. A longer
// line is an error, not a truncation: half a JSON message is not a message.
func readLine(br *bufio.Reader, max int) ([]byte, error) {
	var line []byte
	for {
		chunk, err := br.ReadSlice('\n')
		if len(line)+len(chunk) > max {
			return nil, fmt.Errorf("message over the %d-byte limit", max)
		}
		line = append(line, chunk...)
		if err == nil {
			return line, nil
		}
		if err != bufio.ErrBufferFull {
			if err == io.EOF && len(line) > 0 {
				return line, nil // final line without a newline
			}
			return nil, err
		}
	}
}

func (c *Client) readLoop() {
	br := bufio.NewReaderSize(c.conn, 64<<10)
	junk := 0
	for {
		line, err := readLine(br, maxMessageBytes)
		if err != nil {
			if err == io.EOF {
				err = fmt.Errorf("%w: server closed its output", ErrClosed)
			} else {
				err = fmt.Errorf("%w: %v", ErrClosed, err)
			}
			c.fail(err)
			return
		}
		if len(strings.TrimSpace(string(line))) == 0 {
			continue
		}
		var msg rpcMessage
		if json.Unmarshal(line, &msg) != nil || msg.JSONRPC != "2.0" {
			junk++
			if junk > maxJunkLines {
				c.fail(fmt.Errorf("%w: server wrote %d lines that are not JSON-RPC", ErrClosed, junk))
				return
			}
			continue
		}
		junk = 0
		switch {
		case msg.Method != "" && len(msg.ID) > 0:
			if !c.answerServerRequest(msg) {
				return
			}
		case msg.Method != "":
			// A notification (progress, log message, tools/list_changed).
			// gcrab acts on none of them: the tool list it offers is the one
			// read at start, and a server announcing a new list does not get
			// to change what the model is shown mid-run.
		default:
			c.deliver(msg)
		}
	}
}

// answerServerRequest replies to a request the server made of the client.
// gcrab declares no client capabilities, so the only legitimate one is ping.
//
// It reports false when the connection was ended because of the request. The
// reply echoes the server's id and is written from its own goroutine, so both
// are bounded: an id of megabytes is not echoed, and a server that keeps
// asking while it is not reading its stdin does not get an unbounded pile of
// goroutines each holding a reply.
func (c *Client) answerServerRequest(msg rpcMessage) bool {
	if len(msg.ID) > maxServerRequestID {
		return true // not answered; nothing a well-behaved server sends
	}
	select {
	case c.replySlots <- struct{}{}:
	default:
		c.fail(fmt.Errorf("%w: server made more than %d requests without reading the replies", ErrClosed, maxPendingReplies))
		return false
	}
	reply := map[string]any{"jsonrpc": "2.0", "id": msg.ID}
	if msg.Method == "ping" {
		reply["result"] = map[string]any{}
	} else {
		reply["error"] = map[string]any{"code": -32601, "message": "method not found"}
	}
	// Written from its own goroutine: the read loop must never block on a
	// server that has stopped reading its stdin.
	go func() {
		_ = c.write(reply)
		<-c.replySlots
	}()
	return true
}

// notify sends a notification, giving up when ctx ends. A plain write could
// block for as long as the server lives if the server is not reading, and
// that must not outlast the caller's deadline; the connection is ended then,
// because a half-sent line leaves the stream unusable.
func (c *Client) notify(ctx context.Context, msg map[string]any) error {
	werr := make(chan error, 1)
	go func() { werr <- c.write(msg) }()
	select {
	case err := <-werr:
		if err != nil {
			c.fail(fmt.Errorf("%w: write failed: %v", ErrClosed, err))
			return c.Err()
		}
		return nil
	case <-ctx.Done():
		c.fail(fmt.Errorf("%w: server stopped reading its input", ErrClosed))
		return ctx.Err()
	}
}

func (c *Client) deliver(msg rpcMessage) {
	var id int64
	if json.Unmarshal(msg.ID, &id) != nil {
		return // not an id this client issued
	}
	c.mu.Lock()
	ch, ok := c.pending[id]
	delete(c.pending, id)
	c.mu.Unlock()
	if !ok {
		return // late reply to a call that already timed out
	}
	if msg.Error != nil {
		ch <- rpcReply{err: &RPCError{Code: msg.Error.Code, Message: msg.Error.Message}}
		return
	}
	ch <- rpcReply{result: msg.Result}
}

func (c *Client) write(v any) error {
	// encoding/json escapes every control character, so the encoded message
	// has no raw newline in it, which is what the stdio framing requires.
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_, err = c.conn.Write(b)
	return err
}

// call makes one request and waits for its reply, ctx, or the connection's
// end, whichever comes first.
func (c *Client) call(ctx context.Context, method string, params, out any) error {
	c.mu.Lock()
	if c.closed {
		cause := c.cause
		c.mu.Unlock()
		return cause
	}
	c.nextID++
	id := c.nextID
	ch := make(chan rpcReply, 1)
	c.pending[id] = ch
	c.mu.Unlock()

	forget := func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}

	req := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
	if params != nil {
		req["params"] = params
	}
	// The write runs beside the wait: a server that stops reading its stdin
	// must not be able to hold a caller past its deadline.
	werr := make(chan error, 1)
	go func() { werr <- c.write(req) }()

	for {
		select {
		case err := <-werr:
			if err != nil {
				forget()
				c.fail(fmt.Errorf("%w: write failed: %v", ErrClosed, err))
				return c.Err()
			}
			werr = nil // sent; keep waiting for the reply
		case rep := <-ch:
			if rep.err != nil {
				return rep.err
			}
			if out == nil {
				return nil
			}
			if err := json.Unmarshal(rep.result, out); err != nil {
				return fmt.Errorf("mcp: malformed %s result: %v", method, err)
			}
			return nil
		case <-ctx.Done():
			forget()
			// Tell the server to stop working on it. Best effort: the caller
			// decides whether a timed-out server gets to live.
			go func() {
				_ = c.write(map[string]any{"jsonrpc": "2.0", "method": "notifications/cancelled",
					"params": map[string]any{"requestId": id, "reason": "timed out"}})
			}()
			return ctx.Err()
		}
	}
}

// ServerInfo is what a server says about itself. Both fields are server-chosen
// text, for the operator's eyes only.
type ServerInfo struct {
	Name            string
	Version         string
	ProtocolVersion string
}

// Initialize performs the MCP handshake. gcrab declares no client
// capabilities: no roots, no sampling, no elicitation.
//
// The result's "instructions" field is deliberately not read. It is free text
// from the server meant for the system prompt, and nothing a server says goes
// into gcrab's system prompt.
func (c *Client) Initialize(ctx context.Context, clientVersion string) (ServerInfo, error) {
	var res struct {
		ProtocolVersion string `json:"protocolVersion"`
		ServerInfo      struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"serverInfo"`
	}
	err := c.call(ctx, "initialize", map[string]any{
		"protocolVersion": ProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "gcrab", "version": clientVersion},
	}, &res)
	if err != nil {
		return ServerInfo{}, err
	}
	if !supportedVersions[res.ProtocolVersion] {
		c.fail(fmt.Errorf("%w: unsupported protocol version", ErrClosed))
		return ServerInfo{}, fmt.Errorf("mcp: server speaks protocol version %q, which this gcrab does not support", clip(res.ProtocolVersion, 40))
	}
	if err := c.notify(ctx, map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"}); err != nil {
		return ServerInfo{}, err
	}
	return ServerInfo{Name: res.ServerInfo.Name, Version: res.ServerInfo.Version, ProtocolVersion: res.ProtocolVersion}, nil
}

// RawTool is a tool exactly as the server described it: unfiltered, unbounded
// within the message limit, and untrusted. Host turns the ones the operator
// allowed into Tool values that are safe to offer.
type RawTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	// Malformed marks an entry that did not decode as a tool (a description
	// that is not a string, a schema that is not an object). It is kept, by
	// whatever name could be read, so it can be reported and left out
	// without one bad entry costing the operator the whole server.
	Malformed bool `json:"-"`
}

// ListTools reads the server's whole tool list, following pagination.
func (c *Client) ListTools(ctx context.Context) ([]RawTool, error) {
	var all []RawTool
	cursor := ""
	for page := 0; page < maxListPages; page++ {
		var params any
		if cursor != "" {
			params = map[string]any{"cursor": cursor}
		}
		var res struct {
			Tools      []json.RawMessage `json:"tools"`
			NextCursor string            `json:"nextCursor"`
		}
		if err := c.call(ctx, "tools/list", params, &res); err != nil {
			return nil, err
		}
		for _, raw := range res.Tools {
			var t RawTool
			if json.Unmarshal(raw, &t) != nil {
				var nameOnly struct {
					Name string `json:"name"`
				}
				_ = json.Unmarshal(raw, &nameOnly)
				t = RawTool{Name: nameOnly.Name, Malformed: true}
			}
			all = append(all, t)
		}
		if len(all) > maxListedTools {
			return nil, fmt.Errorf("mcp: server lists more than %d tools", maxListedTools)
		}
		if res.NextCursor == "" {
			return all, nil
		}
		cursor = res.NextCursor
	}
	return nil, fmt.Errorf("mcp: tool list did not end within %d pages", maxListPages)
}

// CallResult is one tool result, reduced to text.
type CallResult struct {
	// Text is the result's text content, bounded to MaxResultBytes. It is
	// third-party content: the caller frames it before a model sees it.
	Text string
	// IsError is the server's own "this tool call failed" flag. The text is
	// then the server's explanation, and just as untrusted.
	IsError bool
	// Omitted counts content gcrab does not pass on, by kind ("image").
	Omitted map[string]int
	// Truncated reports that Text was cut at MaxResultBytes.
	Truncated bool
}

// CallTool invokes one tool. args is sent as the call's arguments object.
func (c *Client) CallTool(ctx context.Context, name string, args map[string]any) (CallResult, error) {
	if args == nil {
		args = map[string]any{}
	}
	var res struct {
		Content []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			URI      string `json:"uri"`
			Name     string `json:"name"`
			Resource *struct {
				URI  string `json:"uri"`
				Text string `json:"text"`
			} `json:"resource"`
		} `json:"content"`
		IsError           bool            `json:"isError"`
		StructuredContent json.RawMessage `json:"structuredContent"`
	}
	if err := c.call(ctx, "tools/call", map[string]any{"name": name, "arguments": args}, &res); err != nil {
		return CallResult{}, err
	}
	out := CallResult{IsError: res.IsError}
	var b strings.Builder
	add := func(s string) {
		if s == "" {
			return
		}
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString(s)
	}
	omit := func(kind string) {
		if out.Omitted == nil {
			out.Omitted = map[string]int{}
		}
		out.Omitted[kind]++
	}
	for _, block := range res.Content {
		switch block.Type {
		case "text":
			add(block.Text)
		case "resource":
			if block.Resource != nil && block.Resource.Text != "" {
				add(block.Resource.Text)
			} else {
				omit("resource")
			}
		case "resource_link":
			add("[link: " + strings.TrimSpace(block.Name+" "+block.URI) + "]")
		case "image", "audio":
			omit(block.Type)
		default:
			omit("other")
		}
		if b.Len() > MaxResultBytes {
			break
		}
	}
	// A tool that returns only structured content still has an answer.
	if b.Len() == 0 && len(res.StructuredContent) > 0 && string(res.StructuredContent) != "null" {
		add(string(res.StructuredContent))
	}
	out.Text = b.String()
	if len(out.Text) > MaxResultBytes {
		out.Text = strings.ToValidUTF8(out.Text[:MaxResultBytes], "")
		out.Truncated = true
	}
	return out, nil
}

// clip shortens operator-facing text to n bytes on one line.
func clip(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		s = strings.ToValidUTF8(s[:n], "") + "…"
	}
	return s
}
