package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gcrab/gcrab/internal/config"
)

// fakeAPI records request bodies and answers with the handler's reply.
type fakeAPI struct {
	mu     sync.Mutex
	bodies []map[string]any
	reply  func(n int, body map[string]any, w http.ResponseWriter)
}

func (f *fakeAPI) start(t *testing.T) *Anthropic {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		f.mu.Lock()
		f.bodies = append(f.bodies, m)
		n := len(f.bodies)
		f.mu.Unlock()
		f.reply(n, m, w)
	}))
	t.Cleanup(srv.Close)
	return NewAnthropic(config.AnthropicConfig{APIKey: "k", Model: "claude-sonnet-5-6", BaseURL: srv.URL})
}

func okText(w http.ResponseWriter, model, text string) {
	fmt.Fprintf(w, `{"model":%q,"content":[{"type":"text","text":%q}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":3,"cache_read_input_tokens":500,"cache_creation_input_tokens":20}}`, model, text)
}

func TestAnthropicRequestShape(t *testing.T) {
	f := &fakeAPI{reply: func(_ int, _ map[string]any, w http.ResponseWriter) { okText(w, "claude-haiku-5-5", "hi") }}
	a := f.start(t)
	ctx := WithCallOptions(context.Background(), CallOptions{
		Model: "claude-haiku-5-5", Effort: "low", Thinking: "adaptive",
		JSONSchema: map[string]any{"type": "object"},
	})
	resp, err := a.Chat(ctx, "be brief", []Message{{Role: "user", Text: "look", Images: []Image{{MediaType: "image/png", Data: []byte("png")}}}},
		[]ToolDef{{Name: "t", Description: "d", InputSchema: map[string]any{"type": "object"}}}, 100)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Text != "hi" || resp.Model != "claude-haiku-5-5" || resp.CacheReadTokens != 500 || resp.CacheWriteTokens != 20 {
		t.Fatalf("response = %+v", resp)
	}
	b := f.bodies[0]
	if b["model"] != "claude-haiku-5-5" {
		t.Errorf("model = %v", b["model"])
	}
	sys := b["system"].([]any)[0].(map[string]any)
	if sys["cache_control"] == nil {
		t.Error("no cache breakpoint on the system prompt")
	}
	msg := b["messages"].([]any)[0].(map[string]any)
	content := msg["content"].([]any)
	img := content[0].(map[string]any)
	if img["type"] != "image" || img["source"].(map[string]any)["data"] != "cG5n" {
		t.Errorf("picture block = %v", img)
	}
	if content[len(content)-1].(map[string]any)["cache_control"] == nil {
		t.Error("no cache breakpoint on the last message")
	}
	oc := b["output_config"].(map[string]any)
	if oc["effort"] != "low" || oc["format"].(map[string]any)["type"] != "json_schema" {
		t.Errorf("output_config = %v", oc)
	}
	if b["thinking"].(map[string]any)["type"] != "adaptive" {
		t.Errorf("thinking = %v", b["thinking"])
	}
}

func TestAnthropicNoCache(t *testing.T) {
	f := &fakeAPI{reply: func(_ int, _ map[string]any, w http.ResponseWriter) { okText(w, "m", "hi") }}
	a := f.start(t)
	ctx := WithCallOptions(context.Background(), CallOptions{NoCache: true})
	if _, err := a.Chat(ctx, "s", []Message{{Role: "user", Text: "x"}}, nil, 10); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(f.bodies[0])
	if strings.Contains(string(raw), "cache_control") {
		t.Errorf("cache_control sent with NoCache: %s", raw)
	}
}

func TestAnthropicRejectsBadPicture(t *testing.T) {
	f := &fakeAPI{reply: func(_ int, _ map[string]any, w http.ResponseWriter) { okText(w, "m", "hi") }}
	a := f.start(t)
	_, err := a.Chat(context.Background(), "", []Message{{Role: "user", Images: []Image{{MediaType: "image/svg+xml", Data: []byte("<svg/>")}}}}, nil, 10)
	if err == nil || len(f.bodies) != 0 {
		t.Fatalf("an svg was sent (err=%v, requests=%d)", err, len(f.bodies))
	}
}

func TestAnthropicRawTurnSentVerbatim(t *testing.T) {
	f := &fakeAPI{reply: func(_ int, _ map[string]any, w http.ResponseWriter) { okText(w, "m", "ok") }}
	a := f.start(t)
	raw := json.RawMessage(`[{"type":"thinking","thinking":"","signature":"sig"},{"type":"tool_use","id":"t1","name":"x","input":{}}]`)
	msgs := []Message{
		{Role: "user", Text: "go"},
		{Role: "assistant", ToolUses: []ToolUse{{ID: "t1", Name: "x"}}, Raw: raw},
		{Role: "user", ToolOutcomes: []ToolOutcome{{ID: "t1", Content: "done"}}},
	}
	if _, err := a.Chat(context.Background(), "", msgs, nil, 10); err != nil {
		t.Fatal(err)
	}
	got := f.bodies[0]["messages"].([]any)[1].(map[string]any)["content"].([]any)
	if got[0].(map[string]any)["signature"] != "sig" {
		t.Errorf("reasoning block not sent back: %v", got)
	}
}

func TestAnthropicStripsThinkingOnBinding400(t *testing.T) {
	f := &fakeAPI{reply: func(n int, _ map[string]any, w http.ResponseWriter) {
		if n == 1 {
			w.WriteHeader(400)
			fmt.Fprint(w, `{"error":{"type":"invalid_request_error","message":"messages.1.content.0: Invalid `+"`signature`"+` in `+"`thinking`"+` block. The block is bound to a different conversation."}}`)
			return
		}
		okText(w, "m", "ok")
	}}
	a := f.start(t)
	raw := json.RawMessage(`[{"type":"thinking","thinking":"","signature":"sig"},{"type":"tool_use","id":"t1","name":"x","input":{}}]`)
	msgs := []Message{{Role: "user", Text: "go"}, {Role: "assistant", Raw: raw}, {Role: "user", ToolOutcomes: []ToolOutcome{{ID: "t1", Content: "r"}}}}
	resp, err := a.Chat(context.Background(), "", msgs, nil, 10)
	if err != nil || resp.Text != "ok" || len(f.bodies) != 2 {
		t.Fatalf("resp=%v err=%v requests=%d", resp, err, len(f.bodies))
	}
	b, _ := json.Marshal(f.bodies[1])
	if strings.Contains(string(b), `"thinking"`) || !strings.Contains(string(b), `"tool_use"`) {
		t.Errorf("retry body = %s", b)
	}
}

func TestAnthropicFallsBackOnOverload(t *testing.T) {
	f := &fakeAPI{reply: func(_ int, body map[string]any, w http.ResponseWriter) {
		if body["model"] == "first" {
			w.WriteHeader(529)
			fmt.Fprint(w, `{"error":{"type":"overloaded_error","message":"busy"}}`)
			return
		}
		okText(w, body["model"].(string), "from fallback")
	}}
	a := f.start(t)
	ctx := WithCallOptions(context.Background(), CallOptions{Model: "first", Fallbacks: []string{"second"}, Retries: 1})
	resp, err := a.Chat(ctx, "", []Message{{Role: "user", Text: "x"}}, nil, 10)
	if err != nil || resp.Model != "second" {
		t.Fatalf("resp=%+v err=%v", resp, err)
	}
}

func TestAnthropicNoFallbackOnBadRequest(t *testing.T) {
	f := &fakeAPI{reply: func(_ int, _ map[string]any, w http.ResponseWriter) {
		w.WriteHeader(400)
		fmt.Fprint(w, `{"error":{"type":"invalid_request_error","message":"bad"}}`)
	}}
	a := f.start(t)
	ctx := WithCallOptions(context.Background(), CallOptions{Model: "first", Fallbacks: []string{"second"}})
	if _, err := a.Chat(ctx, "", []Message{{Role: "user", Text: "x"}}, nil, 10); err == nil || len(f.bodies) != 1 {
		t.Fatalf("err=%v requests=%d", err, len(f.bodies))
	}
}

const sse = `event: message_start
data: {"type":"message_start","message":{"model":"claude-sonnet-5-6","usage":{"input_tokens":12,"cache_read_input_tokens":900,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"abc"}}

event: content_block_start
data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Hel"}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"lo"}}

event: content_block_start
data: {"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"tu1","name":"build","input":{}}}

event: content_block_delta
data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"what\":"}}

event: content_block_delta
data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"\"a robot\"}"}}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":40}}

event: message_stop
data: {"type":"message_stop"}

`

func TestAnthropicStreaming(t *testing.T) {
	f := &fakeAPI{reply: func(_ int, body map[string]any, w http.ResponseWriter) {
		if body["stream"] != true {
			t.Error("stream not requested")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, sse)
	}}
	a := f.start(t)
	var got strings.Builder
	ctx := WithCallOptions(context.Background(), CallOptions{OnText: func(d string) { got.WriteString(d) }})
	resp, err := a.Chat(ctx, "", []Message{{Role: "user", Text: "x"}}, nil, 10)
	if err != nil {
		t.Fatal(err)
	}
	if got.String() != "Hello" || resp.Text != "Hello" || resp.StopReason != "tool_use" {
		t.Fatalf("streamed=%q resp=%+v", got.String(), resp)
	}
	if resp.InputTokens != 12 || resp.OutputTokens != 40 || resp.CacheReadTokens != 900 {
		t.Errorf("usage = %+v", resp)
	}
	if len(resp.ToolUses) != 1 || resp.ToolUses[0].Input["what"] != "a robot" {
		t.Errorf("tool uses = %+v", resp.ToolUses)
	}
	if !strings.Contains(string(resp.Raw), `"signature":"abc"`) {
		t.Errorf("raw lost the reasoning block: %s", resp.Raw)
	}
}

func TestAnthropicStreamCutOff(t *testing.T) {
	f := &fakeAPI{reply: func(_ int, _ map[string]any, w http.ResponseWriter) {
		fmt.Fprint(w, strings.Split(sse, "event: message_delta")[0])
	}}
	a := f.start(t)
	ctx := WithCallOptions(context.Background(), CallOptions{OnText: func(string) {}})
	if _, err := a.Chat(ctx, "", []Message{{Role: "user", Text: "x"}}, nil, 10); err == nil {
		t.Fatal("a stream with no message_stop was accepted")
	}
}

func TestAnthropicStepUpOnRefusal(t *testing.T) {
	f := &fakeAPI{reply: func(_ int, body map[string]any, w http.ResponseWriter) {
		if body["model"] == "cheap" {
			fmt.Fprint(w, `{"model":"cheap","content":[],"stop_reason":"refusal","usage":{"input_tokens":100,"output_tokens":1}}`)
			return
		}
		okText(w, body["model"].(string), "ok")
	}}
	a := f.start(t)
	ctx := WithCallOptions(context.Background(), CallOptions{Model: "cheap", Fallbacks: []string{"better"}, StepUp: true})
	resp, err := a.Chat(ctx, "", []Message{{Role: "user", Text: "x"}}, nil, 10)
	if err != nil || resp.Model != "better" || len(resp.Earlier) != 1 || resp.Earlier[0].Input != 100 {
		t.Fatalf("resp=%+v err=%v", resp, err)
	}
	// Without StepUp a refusal is the answer.
	ctx = WithCallOptions(context.Background(), CallOptions{Model: "cheap", Fallbacks: []string{"better"}})
	resp, err = a.Chat(ctx, "", []Message{{Role: "user", Text: "x"}}, nil, 10)
	if err != nil || resp.StopReason != "refusal" {
		t.Fatalf("resp=%+v err=%v", resp, err)
	}
}

func TestAnthropicEarlierUsageKeptOnFailure(t *testing.T) {
	f := &fakeAPI{reply: func(_ int, body map[string]any, w http.ResponseWriter) {
		if body["model"] == "cheap" {
			fmt.Fprint(w, `{"model":"cheap","content":[],"stop_reason":"refusal","usage":{"input_tokens":100,"output_tokens":1}}`)
			return
		}
		w.WriteHeader(529)
		fmt.Fprint(w, `{"error":{"type":"overloaded_error","message":"busy"}}`)
	}}
	a := f.start(t)
	ctx := WithCallOptions(context.Background(), CallOptions{Model: "cheap", Fallbacks: []string{"better"}, StepUp: true, Retries: 1})
	_, err := a.Chat(ctx, "", []Message{{Role: "user", Text: "x"}}, nil, 10)
	var ee *EarlierError
	if !errors.As(err, &ee) || len(ee.Earlier) != 1 {
		t.Fatalf("err = %v", err)
	}
}
