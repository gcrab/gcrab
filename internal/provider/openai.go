package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/gcrab/gcrab/internal/config"
)

// OpenAICompat implements Provider against any OpenAI-compatible
// /chat/completions endpoint: Ollama, llama.cpp server, vLLM, LM Studio,
// OpenRouter, etc. This is gcrab's local-model path, so timeouts are generous
// (slow prefill on CPU boxes is expected, not an error).
type OpenAICompat struct {
	cfg    config.OpenAIConfig
	client *http.Client
}

func NewOpenAICompat(cfg config.OpenAIConfig) *OpenAICompat {
	return &OpenAICompat{cfg: cfg, client: &http.Client{Timeout: 15 * time.Minute}}
}

func (o *OpenAICompat) Name() string { return "openai-compat/" + o.cfg.Model }

type oaiToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type oaiMessage struct {
	Role string `json:"role"`
	// Content is a pointer so an empty-but-present string (a tool that returned
	// "", e.g. reading an empty file) serializes as "" rather than being
	// dropped by omitempty — a bare `omitempty` produced a schema-invalid `tool`
	// message that OpenAI/OpenRouter/vLLM reject with 400.
	Content    *string       `json:"content,omitempty"`
	ToolCalls  []oaiToolCall `json:"tool_calls,omitempty"`
	ToolCallID string        `json:"tool_call_id,omitempty"`
}

func strptr(s string) *string { return &s }

type oaiRequest struct {
	Model     string       `json:"model"`
	Messages  []oaiMessage `json:"messages"`
	MaxTokens int          `json:"max_tokens,omitempty"`
	Tools     []any        `json:"tools,omitempty"`
}

type oaiResponse struct {
	Choices []struct {
		Message      oaiMessage `json:"message"`
		FinishReason string     `json:"finish_reason"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func (o *OpenAICompat) Chat(ctx context.Context, system string, msgs []Message, tools []ToolDef, maxOutputTokens int) (*Response, error) {
	req := oaiRequest{Model: o.cfg.Model, MaxTokens: maxOutputTokens}
	if system != "" {
		req.Messages = append(req.Messages, oaiMessage{Role: "system", Content: strptr(system)})
	}
	for _, m := range msgs {
		switch {
		case len(m.ToolOutcomes) > 0:
			for _, tr := range m.ToolOutcomes {
				// Content always present (even ""), as the tool role requires.
				req.Messages = append(req.Messages, oaiMessage{Role: "tool", ToolCallID: tr.ID, Content: strptr(tr.Content)})
			}
		case len(m.ToolUses) > 0:
			am := oaiMessage{Role: "assistant"}
			if m.Text != "" {
				am.Content = strptr(m.Text) // omit for a pure tool-call turn
			}
			for _, tu := range m.ToolUses {
				args, _ := json.Marshal(tu.Input)
				tc := oaiToolCall{ID: tu.ID, Type: "function"}
				tc.Function.Name = tu.Name
				tc.Function.Arguments = string(args)
				am.ToolCalls = append(am.ToolCalls, tc)
			}
			req.Messages = append(req.Messages, am)
		default:
			req.Messages = append(req.Messages, oaiMessage{Role: m.Role, Content: strptr(m.Text)})
		}
	}
	for _, t := range tools {
		req.Tools = append(req.Tools, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        t.Name,
				"description": t.Description,
				"parameters":  t.InputSchema,
			},
		})
	}

	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	status, respBody, err := doWithRetry(ctx, o.client, func() (*http.Request, error) {
		hr, e := http.NewRequestWithContext(ctx, http.MethodPost, o.cfg.BaseURL+"/chat/completions", bytes.NewReader(body))
		if e != nil {
			return nil, e
		}
		hr.Header.Set("content-type", "application/json")
		if o.cfg.APIKey != "" {
			hr.Header.Set("authorization", "Bearer "+o.cfg.APIKey)
		}
		return hr, nil
	}, 8<<20)
	if err != nil {
		return nil, err
	}

	var or oaiResponse
	if err := json.Unmarshal(respBody, &or); err != nil {
		return nil, fmt.Errorf("openai-compat: bad response (%d): %.200s", status, respBody)
	}
	if status != http.StatusOK {
		msg := "unknown error"
		if or.Error != nil {
			msg = or.Error.Message
		}
		return nil, fmt.Errorf("openai-compat: HTTP %d: %s", status, msg)
	}
	if len(or.Choices) == 0 {
		return nil, fmt.Errorf("openai-compat: empty choices")
	}

	ch := or.Choices[0]
	text := ""
	if ch.Message.Content != nil {
		text = *ch.Message.Content
	}
	out := &Response{
		Text:         text,
		StopReason:   ch.FinishReason,
		InputTokens:  or.Usage.PromptTokens,
		OutputTokens: or.Usage.CompletionTokens,
	}
	for _, tc := range ch.Message.ToolCalls {
		var input map[string]any
		_ = json.Unmarshal([]byte(tc.Function.Arguments), &input)
		out.ToolUses = append(out.ToolUses, ToolUse{ID: tc.ID, Name: tc.Function.Name, Input: input})
	}
	if len(out.ToolUses) > 0 {
		out.StopReason = "tool_use"
	}
	return out, nil
}
