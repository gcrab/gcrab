package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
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
	Role       string        `json:"role"`
	Content    string        `json:"content,omitempty"`
	ToolCalls  []oaiToolCall `json:"tool_calls,omitempty"`
	ToolCallID string        `json:"tool_call_id,omitempty"`
}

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
		req.Messages = append(req.Messages, oaiMessage{Role: "system", Content: system})
	}
	for _, m := range msgs {
		switch {
		case len(m.ToolOutcomes) > 0:
			for _, tr := range m.ToolOutcomes {
				req.Messages = append(req.Messages, oaiMessage{Role: "tool", ToolCallID: tr.ID, Content: tr.Content})
			}
		case len(m.ToolUses) > 0:
			am := oaiMessage{Role: "assistant", Content: m.Text}
			for _, tu := range m.ToolUses {
				args, _ := json.Marshal(tu.Input)
				tc := oaiToolCall{ID: tu.ID, Type: "function"}
				tc.Function.Name = tu.Name
				tc.Function.Arguments = string(args)
				am.ToolCalls = append(am.ToolCalls, tc)
			}
			req.Messages = append(req.Messages, am)
		default:
			req.Messages = append(req.Messages, oaiMessage{Role: m.Role, Content: m.Text})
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
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, o.cfg.BaseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("content-type", "application/json")
	if o.cfg.APIKey != "" {
		httpReq.Header.Set("authorization", "Bearer "+o.cfg.APIKey)
	}

	resp, err := o.client.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}

	var or oaiResponse
	if err := json.Unmarshal(respBody, &or); err != nil {
		return nil, fmt.Errorf("openai-compat: bad response (%d): %.200s", resp.StatusCode, respBody)
	}
	if resp.StatusCode != http.StatusOK {
		msg := "unknown error"
		if or.Error != nil {
			msg = or.Error.Message
		}
		return nil, fmt.Errorf("openai-compat: HTTP %d: %s", resp.StatusCode, msg)
	}
	if len(or.Choices) == 0 {
		return nil, fmt.Errorf("openai-compat: empty choices")
	}

	ch := or.Choices[0]
	out := &Response{
		Text:         ch.Message.Content,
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
