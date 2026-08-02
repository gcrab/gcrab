// Package provider abstracts LLM backends behind one small interface.
package provider

import "context"

// ToolDef describes a tool exposed to the model.
type ToolDef struct {
	Name        string
	Description string
	// InputSchema is a JSON Schema object (as a generic map).
	InputSchema map[string]any
}

// ToolUse is a model-requested tool invocation.
type ToolUse struct {
	ID    string
	Name  string
	Input map[string]any
}

// ToolOutcome is the result fed back to the model.
type ToolOutcome struct {
	ID      string
	Content string
	IsError bool
}

// Message is one conversational turn. Exactly one of Text / ToolUses /
// ToolOutcomes is meaningful depending on Role and position.
type Message struct {
	Role         string // "user" | "assistant"
	Text         string
	ToolUses     []ToolUse     // assistant turns may carry tool calls
	ToolOutcomes []ToolOutcome // user turns may carry tool results
}

// Response is a provider reply.
type Response struct {
	Text         string
	ToolUses     []ToolUse
	StopReason   string // "end_turn" | "tool_use" | "max_tokens" | ...
	InputTokens  int
	OutputTokens int
}

// Provider is the minimal LLM contract gcrab needs.
type Provider interface {
	Name() string
	// Chat sends system + messages (+ tools) and returns one response.
	Chat(ctx context.Context, system string, msgs []Message, tools []ToolDef, maxOutputTokens int) (*Response, error)
}
