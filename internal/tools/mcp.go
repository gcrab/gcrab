package tools

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/gcrab/gcrab/internal/mcp"
	"github.com/gcrab/gcrab/internal/policy"
	"github.com/gcrab/gcrab/internal/provider"
	"github.com/gcrab/gcrab/internal/web"
)

// This file is the gate between the model and MCP servers.
//
// internal/mcp decides which of a server's tools exist (the operator's
// allowlist) and keeps their definitions from changing. This file decides
// whether one call to one of them runs, and what comes back:
//
//   - Off by default. policy.mcp_mode is deny unless the operator sets it; in
//     deny no server is started and no MCP tool is offered.
//   - Same gate as exec: deny, ask, allow, decided before the call and logged
//     every time. In ask the operator is shown the server, the tool and the
//     arguments, in full, and the values they are shown are the values sent.
//   - Everything a server returns is untrusted, errors included: it is framed
//     for the model and it taints the turn for the kernel (taint.go).
//   - The taint rule covers MCP tools too. In allow mode a call made after
//     third-party content entered the turn is held to ask, unless the operator
//     marked that server allow_after_untrusted. Without that, "allow" would
//     mean a web page can drive whatever the operator plugged in.

// MCPBackend is what the registry needs from the MCP host. *mcp.Host is the
// real one; tests substitute a fake.
type MCPBackend interface {
	Tools() []mcp.Tool
	Call(ctx context.Context, fullName string, args map[string]any) (mcp.CallResult, error)
}

const (
	// maxMCPArgs bounds the JSON arguments of one call. (In ask mode the
	// approval channel's own, smaller display limit applies first.)
	maxMCPArgs = 16 << 10
	// maxArgDepth bounds argument nesting.
	maxArgDepth = 16
	// moreSlots is how many long results are kept for mcp_read_more.
	moreSlots = 8
	// moreTool is the built-in tool that reads further into a long result.
	moreTool = "mcp_read_more"
)

// EnableMCP attaches MCP tools to the registry. Until it is called, and
// whenever policy.mcp_mode is deny, they do not exist as far as the model is
// concerned. The tool list is read once, here: what a server offers later in
// the run does not change what the model is shown.
func (r *Registry) EnableMCP(b MCPBackend) {
	r.mcp = b
	r.mcpTools = map[string]mcp.Tool{}
	r.mcpOrder = nil
	for _, t := range b.Tools() {
		r.mcpTools[t.FullName] = t
		r.mcpOrder = append(r.mcpOrder, t.FullName)
	}
	sort.Strings(r.mcpOrder)
	r.more = &moreCache{entries: map[string]moreEntry{}}
}

// mcpOffered reports whether MCP tools are available to the model now.
func (r *Registry) mcpOffered() bool {
	if r.mcp == nil || r.pol == nil || len(r.mcpTools) == 0 {
		return false
	}
	d, _ := r.pol.CheckMCP()
	return d != policy.Deny
}

func (r *Registry) mcpDefs() []provider.ToolDef {
	if !r.mcpOffered() {
		return nil
	}
	defs := make([]provider.ToolDef, 0, len(r.mcpOrder)+1)
	for _, full := range r.mcpOrder {
		t := r.mcpTools[full]
		// The description is the server's own text, cleaned and bounded by
		// internal/mcp. The prefix is gcrab's, so the model can always tell
		// which tools came from outside.
		defs = append(defs, provider.ToolDef{
			Name:        t.FullName,
			Description: "[external tool, server " + t.Server + "] " + t.Description,
			InputSchema: t.InputSchema,
		})
	}
	defs = append(defs, provider.ToolDef{
		Name: moreTool,
		Description: "Read further into an external tool result that was too long to show at once. " +
			"Use the id and offset the shortened result gave you.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id":     map[string]any{"type": "string", "description": "The id from the shortened result"},
				"offset": map[string]any{"type": "integer", "description": "Byte offset to continue from"},
			},
			"required": []string{"id", "offset"},
		},
	})
	return defs
}

// cleanArgs returns a copy of a call's arguments with invisible characters
// removed from every string, keys included.
//
// The copy is what gets sent AND what an operator is shown. Cleaning only the
// displayed version would let a model put text in front of a server that the
// person approving the call never saw; sending the cleaned version makes the
// two the same thing.
func cleanArgs(v any, depth int) (any, error) {
	if depth > maxArgDepth {
		return nil, errors.New("arguments are nested too deeply")
	}
	switch x := v.(type) {
	case string:
		return web.Sanitize(x), nil
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			c, err := cleanArgs(val, depth+1)
			if err != nil {
				return nil, err
			}
			ck := web.Sanitize(k)
			if _, dup := out[ck]; dup {
				// Two names that differ only by invisible characters. Which
				// value survived would depend on map order; refuse instead.
				return nil, errors.New("two argument names are the same once invisible characters are removed")
			}
			out[ck] = c
		}
		return out, nil
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			c, err := cleanArgs(val, depth+1)
			if err != nil {
				return nil, err
			}
			out[i] = c
		}
		return out, nil
	default:
		return v, nil
	}
}

// argsJSON renders arguments on one line, keys sorted, without HTML escaping
// (an operator should read "a&b", not "a\u0026b").
func argsJSON(args map[string]any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(args); err != nil {
		return "", err
	}
	return strings.TrimSpace(buf.String()), nil
}

func (r *Registry) mcpCall(ctx context.Context, name string, input map[string]any, ap policy.Approver) Result {
	// Disabled is decided first and answered one way, whatever was asked for.
	if !r.mcpOffered() {
		return Result{Content: "external tools are not enabled on this gcrab.", IsError: true,
			Meta: map[string]any{"decision": string(policy.Deny), "reason": "policy.mcp_mode=deny or no MCP tools configured"}}
	}
	tool, ok := r.mcpTools[name]
	if !ok {
		// Includes every tool a server has that the operator did not list.
		return Result{Content: "unknown tool: " + clipMeta(name), IsError: true}
	}

	cleaned, err := cleanArgs(input, 0)
	if err != nil {
		return argErr(err)
	}
	args, _ := cleaned.(map[string]any)
	if args == nil {
		args = map[string]any{}
	}
	shown, err := argsJSON(args)
	if err != nil {
		return argErr(errors.New("arguments cannot be encoded"))
	}
	if len(shown) > maxMCPArgs {
		return Result{Content: fmt.Sprintf("%s: refused: the arguments are %d bytes, over the %d-byte limit.", name, len(shown), maxMCPArgs),
			IsError: true, Meta: map[string]any{"decision": "rejected_too_large", "reason": "arguments over limit", "bytes": len(shown)}}
	}

	decision, reason := r.pol.CheckMCP()
	action := "external tool " + tool.Server + ": " + tool.Name
	escalated := false
	if decision == policy.Allow && Tainted(ctx) && !tool.AllowAfterUntrusted {
		decision = policy.Ask
		reason += "; escalated to ask: untrusted content entered this turn"
		action = taintedAction(action)
		escalated = true
	}
	meta := map[string]any{"decision": string(decision), "reason": reason, "server": tool.Server, "mcp_tool": tool.Name, "args": clipMeta(shown)}
	switch decision {
	case policy.Deny:
		return Result{Content: name + ": external tools are disabled by operator policy.", IsError: true, Meta: meta}
	case policy.Ask:
		if ap == nil {
			meta["decision"] = "denied_no_approver"
			if escalated {
				meta["reason"] = reason + ", but no operator approval channel is available"
			} else {
				meta["reason"] = "mcp_mode=ask but no operator approval channel is available"
			}
			return Result{Content: name + ": requires operator approval, but no approval channel is available.", IsError: true, Meta: meta}
		}
		if !ap.Approve(action, shown) {
			meta["decision"] = "denied_by_operator"
			return Result{Content: name + ": not approved by the operator.", IsError: true, Meta: meta}
		}
		meta["decision"] = "approved_by_operator"
	}

	// From here the call has reached someone else's program. Whatever comes
	// back, failure included, is untrusted.
	meta["untrusted"] = true
	res, err := r.mcp.Call(ctx, name, args)
	if err != nil {
		// Every sentence the model can receive here is one gcrab wrote. What
		// the server said goes to the event log.
		model := "the call failed"
		var ce *mcp.CallError
		if errors.As(err, &ce) {
			meta["error_kind"] = ce.Kind
			if ce.Detail != "" {
				meta["error_detail"] = clipMeta(ce.Detail)
			}
			switch ce.Kind {
			case "timeout":
				model = "the tool did not answer in time; its server was stopped and will start fresh on the next call, without the state it had"
			case "died":
				model = "the tool's server stopped unexpectedly; it will start fresh on the next call, without the state it had"
			case "down":
				model = "the tool's server is not running"
			case "rpc":
				model = "the server rejected the call (check the tool's arguments)"
			case "unknown_tool":
				model = "the tool is not available"
			}
		} else {
			meta["error_detail"] = clipMeta(err.Error())
		}
		return Result{Content: name + ": " + model + ".", IsError: true, Untrusted: true, Meta: meta}
	}

	text := web.Sanitize(res.Text)
	meta["bytes"] = len(text)
	if res.IsError {
		meta["tool_reported_error"] = true
	}
	var notes []string
	if len(res.Omitted) > 0 {
		kinds := make([]string, 0, len(res.Omitted))
		for k, n := range res.Omitted {
			kinds = append(kinds, fmt.Sprintf("%d %s", n, k))
		}
		sort.Strings(kinds)
		meta["omitted"] = strings.Join(kinds, ", ")
		notes = append(notes, "(not shown, gcrab passes text only: "+strings.Join(kinds, ", ")+")")
	}
	if res.Truncated {
		notes = append(notes, "(the result was larger than gcrab keeps; the end is cut)")
	}
	source := "tool " + tool.Name + " on external server " + tool.Server
	return r.mcpPage(source, text, 0, "", notes, res.IsError, meta)
}

// mcpPage frames one window of a result. A result longer than the window is
// kept, under a random id, so mcp_read_more can return the rest: calling the
// tool again is not a way to read on, because a tool call is an action, not a
// fetch.
func (r *Registry) mcpPage(source, text string, offset int, id string, notes []string, isErr bool, meta map[string]any) Result {
	total := len(text)
	if offset > total {
		offset = total
	}
	for offset < total && offset > 0 && !isRuneStart(text[offset]) {
		offset++
	}
	window := text[offset:]
	more := false
	if len(window) > webBodyMax {
		window = truncateUTF8(window, webBodyMax, "")
		more = true
	}
	end := offset + len(window)

	// These lines are gcrab's own, so they go OUTSIDE the frame: the frame
	// tells the model not to act on what is inside it, and "call
	// mcp_read_more for the rest" is something it should act on.
	var head strings.Builder
	switch {
	case total == 0:
		head.WriteString("(the tool returned no text)\n")
	case more:
		if id == "" {
			id = r.more.put(source, text)
		}
		if id == "" {
			fmt.Fprintf(&head, "Showing bytes %d-%d of %d. The rest could not be kept.\n", offset, end, total)
		} else {
			fmt.Fprintf(&head, "Showing bytes %d-%d of %d. Call %s with id=%s and offset=%d for more.\n", offset, end, total, moreTool, id, end)
		}
	case offset > 0:
		fmt.Fprintf(&head, "Showing bytes %d-%d of %d (end of result).\n", offset, end, total)
	}
	for _, n := range notes {
		head.WriteString(n + "\n")
	}

	framed, err := web.FrameTool(source, window)
	if err != nil {
		// No frame, no content: a server's text is never returned unmarked.
		return Result{Content: "internal error preparing the tool result; nothing was returned.", IsError: true, Untrusted: true, Meta: meta}
	}
	return Result{Content: head.String() + framed, IsError: isErr, Untrusted: true, Meta: meta}
}

// mcpReadMore returns a further window of a kept result. It needs no approval
// of its own: the call that produced the text already passed the gate, and
// reading more of its answer acts on nothing. What it returns is as untrusted
// as the first window was.
func (r *Registry) mcpReadMore(id string, offset int) Result {
	if !r.mcpOffered() {
		return Result{Content: "external tools are not enabled on this gcrab.", IsError: true,
			Meta: map[string]any{"decision": string(policy.Deny), "reason": "policy.mcp_mode=deny or no MCP tools configured"}}
	}
	if offset < 0 {
		return argErr(errors.New(`argument "offset" must be >= 0`))
	}
	// The id comes back in gcrab's own line outside the frame, so from here
	// on it is the trimmed value that was looked up, never the model's raw
	// string. (A raw string that is not a real id finds nothing.)
	id = strings.TrimSpace(id)
	e, ok := r.more.get(id)
	if !ok {
		return Result{Content: moreTool + ": no kept result has that id. Only the most recent long results are kept; run the tool again if you still need it.", IsError: true}
	}
	meta := map[string]any{"untrusted": true, "bytes": len(e.text), "offset": offset}
	return r.mcpPage(e.source, e.text, offset, id, nil, false, meta)
}

// moreCache keeps the last few long results. Entries are addressed by an id
// drawn from crypto/rand and handed only to the conversation that received
// the result, so one conversation cannot read another's page by counting.
type moreCache struct {
	mu      sync.Mutex
	entries map[string]moreEntry
	order   []string
}

type moreEntry struct{ source, text string }

func (c *moreCache) put(source, text string) string {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	id := hex.EncodeToString(b)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[id] = moreEntry{source: source, text: text}
	c.order = append(c.order, id)
	for len(c.order) > moreSlots {
		delete(c.entries, c.order[0])
		c.order = c.order[1:]
	}
	return id
}

func (c *moreCache) get(id string) (moreEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[id]
	return e, ok
}
