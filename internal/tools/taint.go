package tools

import "context"

// Taint is how gcrab contains untrusted content once it is in the prompt.
//
// Untrusted content is anything a third party shaped: a web page, search
// results, or what an MCP server returned (the page its browser rendered, the
// issue someone else filed).
//
// A frame around such text asks the model to treat it as data. That is a
// request, and the threat model assumes the model may not honour it. So the
// kernel also keeps a fact the model cannot influence: whether a result
// marked Untrusted has entered this turn. Once one has, the two tools that
// act outside the conversation are held to "ask", whatever their configured
// mode:
//
//   - exec, because a page that talks the model into running a command should
//     reach an operator, not a shell;
//   - remember, because a note is re-injected into every later turn, which
//     would let one page leave standing orders behind.
//
// MCP tools are held the same way, unless the operator marked their server
// allow_after_untrusted (see mcp.go).
//
// With no approver available the call is refused. The escalation is one-way
// and lasts until the turn ends: nothing the model says un-taints a turn.
//
// What this does NOT do, so nobody reads more into it than is there: it does
// not follow content into later turns. Text the model writes to the workspace
// with write_file, or repeats in its own reply, can come back in a turn that
// is not tainted. Operators who run web_mode on should keep exec_mode=ask and
// set memory_mode=ask; `gcrab doctor` says so.

type taintKey struct{}

// WithTaint marks ctx as belonging to a turn that has seen untrusted content.
func WithTaint(ctx context.Context) context.Context {
	return context.WithValue(ctx, taintKey{}, true)
}

// Tainted reports whether untrusted content has entered the turn ctx belongs to.
func Tainted(ctx context.Context) bool {
	v, _ := ctx.Value(taintKey{}).(bool)
	return v
}

// taintedAction is the label an operator sees on an approval that exists only
// because of the taint rule, so "why am I being asked? exec is on allow" has
// an answer in the prompt itself.
func taintedAction(tool string) string {
	return tool + " (asked because untrusted content entered this turn)"
}
