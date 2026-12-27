//go:build !noexec

// Package tools' exec half, compiled in by default.
//
// Build with -tags=noexec to leave it out entirely: the exec tool is then not
// offered to the model, a call to it is refused before any policy check, and
// os/exec is not linked into the binary at all. That is a LINK-TIME guarantee,
// which is a different and stronger thing from policy.exec_mode=deny — a
// runtime setting depends on the policy engine being consulted and on the
// config being what the operator thinks it is. A build that cannot spawn a
// process cannot be talked into spawning one.

package tools

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/gcrab/gcrab/internal/policy"
	"github.com/gcrab/gcrab/internal/provider"
)

// execCompiledIn reports whether this build can run commands. doctor prints it
// so an operator can tell the two kinds of "exec is off" apart.
const execCompiledIn = true

// execDefs is the exec tool as offered to the model: one definition here, none
// under -tags=noexec, so a build without exec never advertises it.
func execDefs() []provider.ToolDef {
	return []provider.ToolDef{{
		Name:        "exec",
		Description: "Run a shell command on the host. Output is truncated to 8KB. Subject to operator policy; may require approval.",
		InputSchema: map[string]any{
			"type":       "object",
			"properties": map[string]any{"command": map[string]any{"type": "string", "description": "The shell command to run"}},
			"required":   []string{"command"},
		},
	}}
}

func (r *Registry) runExec(ctx context.Context, command string, ap policy.Approver) Result {
	if strings.TrimSpace(command) == "" {
		return Result{Content: "exec: empty command", IsError: true}
	}
	decision, operatorReason, modelReason := r.pol.CheckExec(command)
	// operatorReason names the matched rule: it goes to the event log and the
	// approval prompt. modelReason is vague on purpose — naming the rule that
	// tripped would give the model a bypass oracle to iterate against.
	action := "exec"
	// The taint rule: exec_mode=allow means "run what the model asks for",
	// and that stops being the operator's intent once a web page has had the
	// chance to do the asking. The deny backstop has already run above; this
	// only ever moves allow to ask, never the other way.
	if decision == policy.Allow && Tainted(ctx) {
		decision = policy.Ask
		operatorReason += "; escalated to ask: untrusted web content entered this turn"
		action = taintedAction("exec")
	}
	meta := map[string]any{"decision": string(decision), "reason": operatorReason}

	switch decision {
	case policy.Deny:
		return Result{Content: "Command denied by policy: " + modelReason, IsError: true, Meta: meta}
	case policy.Ask:
		if ap == nil {
			meta["decision"] = "denied_no_approver"
			meta["reason"] = "exec_mode=ask but no operator approval channel is available"
			if action != "exec" {
				meta["reason"] = operatorReason + ", but no operator approval channel is available"
			}
			return Result{Content: "Command requires operator approval, but no approval channel is available.", IsError: true, Meta: meta}
		}
		if !ap.Approve(action, command) {
			meta["decision"] = "denied_by_operator"
			return Result{Content: "Command was not approved by the operator.", IsError: true, Meta: meta}
		}
		meta["decision"] = "approved_by_operator"
	}

	out, timedOut, runErr := r.spawn(ctx, command)
	text := truncateUTF8(out, maxToolOutput, "\n[...output truncated at 8KB...]")

	if timedOut {
		meta["timed_out"] = true
		return Result{Content: text + "\n[command timed out and its process group was killed]", IsError: true, Meta: meta}
	}
	if runErr != nil {
		return Result{Content: fmt.Sprintf("%s\n[exit error: %v]", text, runErr), IsError: true, Meta: meta}
	}
	if text == "" {
		text = "[command succeeded with no output]"
	}
	return Result{Content: text, Meta: meta}
}

// spawn runs the command with the four properties that make exec survivable:
// minimal env, own process group, streaming-bounded output, and a timeout that
// actually kills the tree.
func (r *Registry) spawn(ctx context.Context, command string) (out string, timedOut bool, runErr error) {
	timeout := time.Duration(r.pol.TimeoutSeconds()) * time.Second

	// #nosec G204 -- running an operator-supplied shell command IS this tool.
	// Every invocation passes through policy.CheckExec first (deny backstop +
	// RCE-shape detection), then an out-of-band operator approval in ask mode.
	cmd := exec.Command("/bin/sh", "-c", command)
	cmd.Dir = r.ws
	cmd.Env = minimalEnv()
	setProcGroup(cmd)

	// An explicit pipe (an *os.File) is handed straight to the child, so
	// os/exec does NOT spawn an internal copier that Wait() would block on.
	// With cmd.Stdout as a plain io.Writer, a backgrounded grandchild holding
	// the write end kept Wait() blocked long past the timeout.
	pr, pw, err := os.Pipe()
	if err != nil {
		return "", false, err
	}
	cmd.Stdout = pw
	cmd.Stderr = pw

	if err := cmd.Start(); err != nil {
		_ = pw.Close()
		_ = pr.Close()
		return "", false, err
	}
	_ = pw.Close() // parent drops its copy; only the child holds the write end now

	var buf bytes.Buffer
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		// Bound what we keep, then drain so the child never blocks on a full pipe.
		_, _ = io.CopyN(&buf, pr, maxToolOutput+1)
		_, _ = io.Copy(io.Discard, pr)
	}()

	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()

	select {
	case runErr = <-waitDone:
	case <-ctx.Done():
		timedOut = true
		killProcGroup(cmd)
		<-waitDone
	case <-time.After(timeout):
		timedOut = true
		killProcGroup(cmd)
		<-waitDone
	}

	// Always reap the group: a command that backgrounded a child and exited
	// cleanly must not leave it running.
	killProcGroup(cmd)

	// Closing the read end unblocks the reader even when a surviving
	// grandchild still holds the write end.
	_ = pr.Close()
	<-readDone

	return buf.String(), timedOut, runErr
}

// minimalEnv is the entire environment a command sees. The agent's own
// credentials (OPENROUTER_API_KEY, ANTHROPIC_API_KEY, GCRAB_TELEGRAM_BOT_TOKEN,
// …) are injected by systemd into gcrab's process and must never be inherited:
// otherwise `env` is a one-line key exfiltration.
func minimalEnv() []string {
	keep := []string{"PATH", "HOME", "LANG", "LC_ALL", "TZ", "TERM"}
	env := make([]string, 0, len(keep)+1)
	for _, k := range keep {
		if v, ok := os.LookupEnv(k); ok && v != "" {
			env = append(env, k+"="+v)
		}
	}
	if os.Getenv("PATH") == "" {
		env = append(env, "PATH=/usr/local/bin:/usr/bin:/bin")
	}
	env = append(env, "GCRAB_TOOL=1")
	return env
}

// ExecCompiledIn reports whether this build can run commands at all. False in
// a -tags=noexec build, where os/exec is not linked.
func ExecCompiledIn() bool { return execCompiledIn }
