package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/gcrab/gcrab/internal/config"
)

// Anthropic implements Provider against the Anthropic Messages API
// (POST {base}/v1/messages, x-api-key + anthropic-version headers).
//
// Per-call options (CallOptions on the context) add prompt caching (on by
// default), streaming, pictures, effort, JSON output, a per-call model and
// fallback models. Without options a request is what 0.2 sent plus cache
// breakpoints.
type Anthropic struct {
	cfg    config.AnthropicConfig
	client *http.Client
	// stream has no whole-request timeout: a long generation is bounded by
	// the caller's context instead, which a streaming read needs.
	stream *http.Client
}

func NewAnthropic(cfg config.AnthropicConfig) *Anthropic {
	if cfg.BaseURL == "" {
		cfg.BaseURL = "https://api.anthropic.com"
	}
	return &Anthropic{
		cfg:    cfg,
		client: &http.Client{Timeout: 180 * time.Second},
		stream: &http.Client{},
	}
}

func (a *Anthropic) Name() string { return "anthropic/" + a.cfg.Model }

// --- wire types (subset of the Messages API we use) ---

type cacheControl struct {
	Type string `json:"type"`
}

var ephemeral = &cacheControl{Type: "ephemeral"}

type anthSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
}

type anthContent struct {
	Type string `json:"type"`
	// text
	Text string `json:"text,omitempty"`
	// image
	Source *anthSource `json:"source,omitempty"`
	// tool_use — Input is RawMessage so an empty argument object serializes as
	// `{}` (present) rather than being dropped; a plain `map` with omitempty
	// omits even an empty map, which the API rejects on a tool_use block.
	ID    string          `json:"id,omitempty"`
	Name  string          `json:"name,omitempty"`
	Input json.RawMessage `json:"input,omitempty"`
	// tool_result
	ToolUseID string `json:"tool_use_id,omitempty"`
	Content   string `json:"content,omitempty"`
	IsError   bool   `json:"is_error,omitempty"`

	CacheControl *cacheControl `json:"cache_control,omitempty"`
}

type anthMessage struct {
	Role string `json:"role"`
	// Content is a JSON array: built from anthContent, or an assistant
	// turn's raw content sent back verbatim.
	Content json.RawMessage `json:"content"`
}

type anthTool struct {
	Name         string         `json:"name"`
	Description  string         `json:"description"`
	InputSchema  map[string]any `json:"input_schema"`
	CacheControl *cacheControl  `json:"cache_control,omitempty"`
}

type anthFormat struct {
	Type   string         `json:"type"`
	Schema map[string]any `json:"schema"`
}

type anthOutputConfig struct {
	Effort string      `json:"effort,omitempty"`
	Format *anthFormat `json:"format,omitempty"`
}

type anthThinking struct {
	Type string `json:"type"`
}

type anthRequest struct {
	Model        string            `json:"model"`
	MaxTokens    int               `json:"max_tokens"`
	System       []anthContent     `json:"system,omitempty"`
	Messages     []anthMessage     `json:"messages"`
	Tools        []anthTool        `json:"tools,omitempty"`
	OutputConfig *anthOutputConfig `json:"output_config,omitempty"`
	Thinking     *anthThinking     `json:"thinking,omitempty"`
	Stream       bool              `json:"stream,omitempty"`
}

type anthUsage struct {
	InputTokens      int `json:"input_tokens"`
	OutputTokens     int `json:"output_tokens"`
	CacheReadTokens  int `json:"cache_read_input_tokens"`
	CacheWriteTokens int `json:"cache_creation_input_tokens"`
}

type anthError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

type anthResponse struct {
	Model      string            `json:"model"`
	Content    []json.RawMessage `json:"content"`
	StopReason string            `json:"stop_reason"`
	Usage      anthUsage         `json:"usage"`
	Error      *anthError        `json:"error"`
}

// maxImageBytes bounds one picture (the API's own limit is about 5 MB).
const maxImageBytes = 5 << 20

var allowedImageTypes = map[string]bool{
	"image/png": true, "image/jpeg": true, "image/gif": true, "image/webp": true,
}

// toAnthMessages builds the wire messages. cache puts a breakpoint on the last
// block of the last message, so the next call in the same loop (or the next
// turn of the same conversation) reads the whole history from the cache.
func toAnthMessages(msgs []Message, cache bool) ([]anthMessage, error) {
	out := make([]anthMessage, 0, len(msgs))
	for i, m := range msgs {
		last := i == len(msgs)-1
		if len(m.Raw) > 0 && m.Role == "assistant" {
			out = append(out, anthMessage{Role: m.Role, Content: json.RawMessage(m.Raw)})
			continue
		}
		var content []anthContent
		for _, tr := range m.ToolOutcomes {
			content = append(content, anthContent{Type: "tool_result", ToolUseID: tr.ID, Content: tr.Content, IsError: tr.IsError})
		}
		for _, img := range m.Images {
			if !allowedImageTypes[img.MediaType] {
				return nil, fmt.Errorf("anthropic: picture type %q is not supported (png, jpeg, gif or webp)", img.MediaType)
			}
			if len(img.Data) == 0 || len(img.Data) > maxImageBytes {
				return nil, fmt.Errorf("anthropic: picture is %d bytes (must be 1 to %d)", len(img.Data), maxImageBytes)
			}
			content = append(content, anthContent{Type: "image", Source: &anthSource{
				Type: "base64", MediaType: img.MediaType, Data: base64.StdEncoding.EncodeToString(img.Data),
			}})
		}
		if m.Text != "" {
			content = append(content, anthContent{Type: "text", Text: m.Text})
		}
		for _, tu := range m.ToolUses {
			raw, err := json.Marshal(tu.Input)
			if err != nil || len(raw) == 0 || string(raw) == "null" {
				raw = []byte("{}") // never omit `input`; the API requires an object
			}
			content = append(content, anthContent{Type: "tool_use", ID: tu.ID, Name: tu.Name, Input: raw})
		}
		if len(content) == 0 {
			continue
		}
		if cache && last {
			content[len(content)-1].CacheControl = ephemeral
		}
		b, err := json.Marshal(content)
		if err != nil {
			return nil, err
		}
		out = append(out, anthMessage{Role: m.Role, Content: b})
	}
	return out, nil
}

func (a *Anthropic) buildRequest(model, system string, msgs []Message, tools []ToolDef, maxOut int, o CallOptions) (anthRequest, error) {
	cache := !o.NoCache
	wire, err := toAnthMessages(msgs, cache)
	if err != nil {
		return anthRequest{}, err
	}
	req := anthRequest{Model: model, MaxTokens: maxOut, Messages: wire, Stream: o.OnText != nil}
	if system != "" {
		block := anthContent{Type: "text", Text: system}
		if cache {
			// Tools render before system, so this one breakpoint caches both.
			block.CacheControl = ephemeral
		}
		req.System = []anthContent{block}
	}
	for _, t := range tools {
		req.Tools = append(req.Tools, anthTool{Name: t.Name, Description: t.Description, InputSchema: t.InputSchema})
	}
	if cache && system == "" && len(req.Tools) > 0 {
		req.Tools[len(req.Tools)-1].CacheControl = ephemeral
	}
	if o.Effort != "" || o.JSONSchema != nil {
		oc := &anthOutputConfig{Effort: o.Effort}
		if o.JSONSchema != nil {
			oc.Format = &anthFormat{Type: "json_schema", Schema: o.JSONSchema}
		}
		req.OutputConfig = oc
	}
	if o.Thinking != "" {
		req.Thinking = &anthThinking{Type: o.Thinking}
	}
	return req, nil
}

// apiError is a failed call: the HTTP status (0 for a network failure, -1
// for a failure inside a stream) and the API's message.
type apiError struct {
	status int
	msg    string
}

func (e *apiError) Error() string {
	if e.status <= 0 {
		return "anthropic: " + e.msg
	}
	return fmt.Sprintf("anthropic: HTTP %d: %s", e.status, e.msg)
}

// transient reports whether another model might succeed where this one did not.
func (e *apiError) transient() bool { return e.status == 0 || transientStatus(e.status) }

// thinkingBinding reports a 400 about a replayed reasoning block, which the
// API answers when a tool loop's history was trimmed around it.
func (e *apiError) thinkingBinding() bool {
	return e.status == http.StatusBadRequest && strings.Contains(e.msg, "thinking") &&
		(strings.Contains(e.msg, "signature") || strings.Contains(e.msg, "block"))
}

func (a *Anthropic) Chat(ctx context.Context, system string, msgs []Message, tools []ToolDef, maxOutputTokens int) (*Response, error) {
	o := CallOptionsFrom(ctx)
	model := a.cfg.Model
	if o.Model != "" {
		model = o.Model
	}
	models := append([]string{model}, o.Fallbacks...)
	var lastErr error
	var earlier []CallUsage
	for i, m := range models {
		resp, err := a.chatModel(ctx, m, system, msgs, tools, maxOutputTokens, o)
		if err == nil {
			stepUp := o.StepUp && i < len(models)-1 &&
				(resp.StopReason == "refusal" || resp.StopReason == "schema_enforcement_failed")
			if !stepUp {
				resp.Earlier = earlier
				return resp, nil
			}
			earlier = append(earlier, CallUsage{Model: resp.Model, Input: resp.InputTokens, Output: resp.OutputTokens,
				CacheRead: resp.CacheReadTokens, CacheWrite: resp.CacheWriteTokens})
			continue
		}
		lastErr = err
		var ae *apiError
		if !errors.As(err, &ae) || !ae.transient() || ctx.Err() != nil || i == len(models)-1 {
			break
		}
	}
	if len(earlier) > 0 {
		return nil, &EarlierError{Err: lastErr, Earlier: earlier}
	}
	return nil, lastErr
}

// chatModel makes one call on one model. A 400 about a replayed reasoning
// block is answered once by sending the same history without reasoning
// blocks: the model answers without them rather than the turn failing.
func (a *Anthropic) chatModel(ctx context.Context, model, system string, msgs []Message, tools []ToolDef, maxOut int, o CallOptions) (*Response, error) {
	resp, err := a.send(ctx, model, system, msgs, tools, maxOut, o)
	var ae *apiError
	if err != nil && errors.As(err, &ae) && ae.thinkingBinding() {
		if stripped, changed := stripThinking(msgs); changed {
			return a.send(ctx, model, system, stripped, tools, maxOut, o)
		}
	}
	return resp, err
}

func (a *Anthropic) send(ctx context.Context, model, system string, msgs []Message, tools []ToolDef, maxOut int, o CallOptions) (*Response, error) {
	req, err := a.buildRequest(model, system, msgs, tools, maxOut, o)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	newReq := func() (*http.Request, error) {
		hr, e := http.NewRequestWithContext(ctx, http.MethodPost, a.cfg.BaseURL+"/v1/messages", bytes.NewReader(body))
		if e != nil {
			return nil, e
		}
		hr.Header.Set("content-type", "application/json")
		hr.Header.Set("x-api-key", a.cfg.APIKey)
		hr.Header.Set("anthropic-version", "2023-06-01")
		return hr, nil
	}
	if req.Stream {
		return a.sendStream(ctx, model, newReq, o.OnText)
	}

	status, respBody, err := doWithRetry(ctx, a.client, newReq, 8<<20)
	if err != nil {
		return nil, &apiError{msg: err.Error()}
	}
	var ar anthResponse
	if err := json.Unmarshal(respBody, &ar); err != nil {
		return nil, &apiError{status: status, msg: fmt.Sprintf("bad response: %.200s", respBody)}
	}
	if status != http.StatusOK {
		msg := "unknown error"
		if ar.Error != nil {
			msg = ar.Error.Type + ": " + ar.Error.Message
		}
		return nil, &apiError{status: status, msg: msg}
	}
	if ar.Model == "" {
		ar.Model = model
	}
	return fromContent(ar.Model, ar.Content, ar.StopReason, ar.Usage)
}

// fromContent turns the reply's content blocks into a Response, keeping the
// blocks themselves as Raw for the next call in the loop.
func fromContent(model string, blocks []json.RawMessage, stop string, u anthUsage) (*Response, error) {
	if blocks == nil {
		blocks = []json.RawMessage{}
	}
	raw, err := json.Marshal(blocks)
	if err != nil {
		return nil, err
	}
	out := &Response{
		StopReason: stop, Model: model, Raw: raw,
		InputTokens: u.InputTokens, OutputTokens: u.OutputTokens,
		CacheReadTokens: u.CacheReadTokens, CacheWriteTokens: u.CacheWriteTokens,
	}
	for _, b := range blocks {
		var c struct {
			Type  string          `json:"type"`
			Text  string          `json:"text"`
			ID    string          `json:"id"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		}
		if json.Unmarshal(b, &c) != nil {
			continue
		}
		switch c.Type {
		case "text":
			out.Text += c.Text
		case "tool_use":
			var input map[string]any
			if len(c.Input) > 0 {
				_ = json.Unmarshal(c.Input, &input)
			}
			out.ToolUses = append(out.ToolUses, ToolUse{ID: c.ID, Name: c.Name, Input: input})
		}
	}
	return out, nil
}

// stripThinking returns msgs with every reasoning block removed from raw
// assistant turns. changed is false when there was none to remove.
func stripThinking(msgs []Message) ([]Message, bool) {
	out := make([]Message, len(msgs))
	changed := false
	for i, m := range msgs {
		out[i] = m
		if len(m.Raw) == 0 {
			continue
		}
		var blocks []json.RawMessage
		if json.Unmarshal(m.Raw, &blocks) != nil {
			continue
		}
		kept := make([]json.RawMessage, 0, len(blocks))
		for _, b := range blocks {
			var t struct {
				Type string `json:"type"`
			}
			_ = json.Unmarshal(b, &t)
			if t.Type == "thinking" || t.Type == "redacted_thinking" {
				changed = true
				continue
			}
			kept = append(kept, b)
		}
		if raw, err := json.Marshal(kept); err == nil {
			out[i].Raw = raw
		}
	}
	return out, changed
}

// --- streaming ---

// sendStream opens a streaming request (retrying transient failures before
// any byte of the reply has arrived) and reads it to the end.
func (a *Anthropic) sendStream(ctx context.Context, model string, newReq func() (*http.Request, error), onText func(string)) (*Response, error) {
	attempts := 4
	if n := CallOptionsFrom(ctx).Retries; n > 0 {
		attempts = n
	}
	backoff := 500 * time.Millisecond
	var last error
	for attempt := 0; attempt < attempts; attempt++ {
		req, err := newReq()
		if err != nil {
			return nil, err
		}
		resp, err := a.stream.Do(req)
		switch {
		case err != nil:
			last = &apiError{msg: err.Error()}
		case resp.StatusCode != http.StatusOK:
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			_ = resp.Body.Close()
			var ar anthResponse
			msg := fmt.Sprintf("%.200s", body)
			if json.Unmarshal(body, &ar) == nil && ar.Error != nil {
				msg = ar.Error.Type + ": " + ar.Error.Message
			}
			last = &apiError{status: resp.StatusCode, msg: msg}
			if !transientStatus(resp.StatusCode) {
				return nil, last
			}
			if attempt < attempts-1 {
				if !sleepCtx(ctx, retryAfter(resp.Header.Get("Retry-After"), backoff)) {
					return nil, ctx.Err()
				}
				backoff *= 2
			}
			continue
		default:
			out, err := readStream(resp.Body, onText)
			_ = resp.Body.Close()
			if err == nil && out.Model == "" {
				out.Model = model
			}
			return out, err
		}
		if attempt < attempts-1 {
			if !sleepCtx(ctx, backoff) {
				return nil, ctx.Err()
			}
			backoff *= 2
		}
	}
	return nil, last
}

type streamBlock struct {
	fields    map[string]any
	partial   strings.Builder // tool_use input JSON as it arrives
	isToolUse bool
}

// readStream parses the Messages API's server-sent events into a Response,
// calling onText for every text delta.
func readStream(r io.Reader, onText func(string)) (*Response, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 8<<20)
	var (
		blocks []*streamBlock
		usage  anthUsage
		model  string
		stop   string
		done   bool
	)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		var ev struct {
			Type         string          `json:"type"`
			Index        int             `json:"index"`
			Message      json.RawMessage `json:"message"`
			ContentBlock map[string]any  `json:"content_block"`
			Delta        json.RawMessage `json:"delta"`
			Usage        *anthUsage      `json:"usage"`
			Error        *anthError      `json:"error"`
		}
		if json.Unmarshal([]byte(data), &ev) != nil {
			continue
		}
		switch ev.Type {
		case "message_start":
			var m struct {
				Model string    `json:"model"`
				Usage anthUsage `json:"usage"`
			}
			_ = json.Unmarshal(ev.Message, &m)
			model, usage = m.Model, m.Usage
		case "content_block_start":
			if ev.Index < 0 || ev.Index > 1024 || ev.ContentBlock == nil {
				continue
			}
			for len(blocks) <= ev.Index {
				blocks = append(blocks, nil)
			}
			b := &streamBlock{fields: ev.ContentBlock}
			if t, _ := ev.ContentBlock["type"].(string); t == "tool_use" {
				b.isToolUse = true
			}
			blocks[ev.Index] = b
		case "content_block_delta":
			if ev.Index < 0 || ev.Index >= len(blocks) || blocks[ev.Index] == nil {
				continue
			}
			b := blocks[ev.Index]
			var d struct {
				Type        string `json:"type"`
				Text        string `json:"text"`
				Thinking    string `json:"thinking"`
				Signature   string `json:"signature"`
				PartialJSON string `json:"partial_json"`
			}
			_ = json.Unmarshal(ev.Delta, &d)
			switch d.Type {
			case "text_delta":
				s, _ := b.fields["text"].(string)
				b.fields["text"] = s + d.Text
				if onText != nil && d.Text != "" {
					onText(d.Text)
				}
			case "thinking_delta":
				s, _ := b.fields["thinking"].(string)
				b.fields["thinking"] = s + d.Thinking
			case "signature_delta":
				s, _ := b.fields["signature"].(string)
				b.fields["signature"] = s + d.Signature
			case "input_json_delta":
				b.partial.WriteString(d.PartialJSON)
			}
		case "message_delta":
			var d struct {
				StopReason string `json:"stop_reason"`
			}
			_ = json.Unmarshal(ev.Delta, &d)
			if d.StopReason != "" {
				stop = d.StopReason
			}
			if ev.Usage != nil {
				// Cumulative counts; later events win.
				usage.OutputTokens = ev.Usage.OutputTokens
				if ev.Usage.InputTokens > 0 {
					usage.InputTokens = ev.Usage.InputTokens
				}
				if ev.Usage.CacheReadTokens > 0 {
					usage.CacheReadTokens = ev.Usage.CacheReadTokens
				}
				if ev.Usage.CacheWriteTokens > 0 {
					usage.CacheWriteTokens = ev.Usage.CacheWriteTokens
				}
			}
		case "message_stop":
			done = true
		case "error":
			msg := "stream error"
			if ev.Error != nil {
				msg = ev.Error.Type + ": " + ev.Error.Message
			}
			return nil, &apiError{status: -1, msg: msg}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, &apiError{status: -1, msg: "stream read: " + err.Error()}
	}
	if !done {
		return nil, &apiError{status: -1, msg: "stream ended before the reply was complete"}
	}
	raws := make([]json.RawMessage, 0, len(blocks))
	for _, b := range blocks {
		if b == nil {
			continue
		}
		if b.isToolUse {
			in := json.RawMessage("{}")
			if p := strings.TrimSpace(b.partial.String()); p != "" && json.Valid([]byte(p)) {
				in = json.RawMessage(p)
			}
			b.fields["input"] = in
		}
		raw, err := json.Marshal(b.fields)
		if err != nil {
			return nil, err
		}
		raws = append(raws, raw)
	}
	return fromContent(model, raws, stop, usage)
}
