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

// Anthropic implements Provider against the Anthropic Messages API
// (POST {base}/v1/messages, x-api-key + anthropic-version headers).
type Anthropic struct {
	cfg    config.AnthropicConfig
	client *http.Client
}

func NewAnthropic(cfg config.AnthropicConfig) *Anthropic {
	if cfg.BaseURL == "" {
		cfg.BaseURL = "https://api.anthropic.com"
	}
	return &Anthropic{cfg: cfg, client: &http.Client{Timeout: 180 * time.Second}}
}

func (a *Anthropic) Name() string { return "anthropic/" + a.cfg.Model }

// --- wire types (subset of the Messages API we use) ---

type anthContent struct {
	Type string `json:"type"`
	// text
	Text string `json:"text,omitempty"`
	// tool_use
	ID    string         `json:"id,omitempty"`
	Name  string         `json:"name,omitempty"`
	Input map[string]any `json:"input,omitempty"`
	// tool_result
	ToolUseID string `json:"tool_use_id,omitempty"`
	Content   string `json:"content,omitempty"`
	IsError   bool   `json:"is_error,omitempty"`
}

type anthMessage struct {
	Role    string        `json:"role"`
	Content []anthContent `json:"content"`
}

type anthTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"input_schema"`
}

type anthRequest struct {
	Model     string        `json:"model"`
	MaxTokens int           `json:"max_tokens"`
	System    string        `json:"system,omitempty"`
	Messages  []anthMessage `json:"messages"`
	Tools     []anthTool    `json:"tools,omitempty"`
}

type anthResponse struct {
	Content    []anthContent `json:"content"`
	StopReason string        `json:"stop_reason"`
	Usage      struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
	} `json:"usage"`
	Error *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

func toAnthMessages(msgs []Message) []anthMessage {
	out := make([]anthMessage, 0, len(msgs))
	for _, m := range msgs {
		var content []anthContent
		if m.Text != "" {
			content = append(content, anthContent{Type: "text", Text: m.Text})
		}
		for _, tu := range m.ToolUses {
			content = append(content, anthContent{Type: "tool_use", ID: tu.ID, Name: tu.Name, Input: tu.Input})
		}
		for _, tr := range m.ToolOutcomes {
			content = append(content, anthContent{Type: "tool_result", ToolUseID: tr.ID, Content: tr.Content, IsError: tr.IsError})
		}
		if len(content) == 0 {
			continue
		}
		out = append(out, anthMessage{Role: m.Role, Content: content})
	}
	return out
}

func (a *Anthropic) Chat(ctx context.Context, system string, msgs []Message, tools []ToolDef, maxOutputTokens int) (*Response, error) {
	req := anthRequest{
		Model:     a.cfg.Model,
		MaxTokens: maxOutputTokens,
		System:    system,
		Messages:  toAnthMessages(msgs),
	}
	for _, t := range tools {
		req.Tools = append(req.Tools, anthTool{Name: t.Name, Description: t.Description, InputSchema: t.InputSchema})
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, a.cfg.BaseURL+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("content-type", "application/json")
	httpReq.Header.Set("x-api-key", a.cfg.APIKey)
	httpReq.Header.Set("anthropic-version", "2023-06-01")

	resp, err := a.client.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}

	var ar anthResponse
	if err := json.Unmarshal(respBody, &ar); err != nil {
		return nil, fmt.Errorf("anthropic: bad response (%d): %.200s", resp.StatusCode, respBody)
	}
	if resp.StatusCode != http.StatusOK {
		msg := "unknown error"
		if ar.Error != nil {
			msg = ar.Error.Type + ": " + ar.Error.Message
		}
		return nil, fmt.Errorf("anthropic: HTTP %d: %s", resp.StatusCode, msg)
	}

	out := &Response{StopReason: ar.StopReason, InputTokens: ar.Usage.InputTokens, OutputTokens: ar.Usage.OutputTokens}
	for _, c := range ar.Content {
		switch c.Type {
		case "text":
			out.Text += c.Text
		case "tool_use":
			out.ToolUses = append(out.ToolUses, ToolUse{ID: c.ID, Name: c.Name, Input: c.Input})
		}
	}
	return out, nil
}
