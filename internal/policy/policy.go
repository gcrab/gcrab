// Package policy is gcrab's execution policy engine.
//
// Principles (each maps to a documented incumbent failure):
//   - Policy is evaluated OUTSIDE the tool, before execution, every time.
//     (Hermes skips dangerous-command checks in container backends; gcrab never skips.)
//   - Approval prompts are out-of-band operator questions, not strings the
//     model can echo. There is no sentinel phrase to inject.
//     (Hermes approval-guard was bypassed by user-controlled text echoing a sentinel.)
//   - Every decision — allow, deny, ask, timeout — is written to the event log.
//   - The deny backstop is built from config.DefaultDenySubstrings plus any
//     operator additions. Operator config is ADDITIVE: it cannot shrink the
//     backstop, so "it cannot be disabled" is true by construction, not by
//     convention.
package policy

import (
	"strings"

	"github.com/gcrab/gcrab/internal/config"
)

// Decision is the outcome of a policy check.
type Decision string

const (
	Allow Decision = "allow"
	Deny  Decision = "deny"
	Ask   Decision = "ask" // requires operator confirmation via the channel
)

// Approver asks the human operator for permission out-of-band.
// Implementations: CLI y/n prompt; Telegram reply from an allowlisted chat,
// correlated by a per-request nonce. The model's output can never satisfy one.
type Approver interface {
	// Approve returns true only on an explicit operator "yes".
	Approve(action, detail string) bool
}

// Engine evaluates tool actions against configured policy.
type Engine struct {
	cfg  config.PolicyConfig
	deny []string // defaults ∪ operator additions, lowercased, never empty
}

func New(cfg config.PolicyConfig) *Engine {
	// Union of defaults and operator entries. Defaults are always present:
	// an operator can extend the backstop but never remove from it.
	seen := map[string]bool{}
	var deny []string
	for _, s := range config.DefaultDenySubstrings {
		s = strings.ToLower(strings.TrimSpace(s))
		if s != "" && !seen[s] {
			seen[s] = true
			deny = append(deny, s)
		}
	}
	for _, s := range cfg.DenySubstrings {
		s = strings.ToLower(strings.TrimSpace(s))
		if s != "" && !seen[s] {
			seen[s] = true
			deny = append(deny, s)
		}
	}
	return &Engine{cfg: cfg, deny: deny}
}

// DenyRules returns the effective backstop (for `gcrab doctor` / policy test).
func (e *Engine) DenyRules() []string { return append([]string(nil), e.deny...) }

// CheckExec decides whether a shell command may run.
//
// The deny backstop applies in EVERY mode including "allow"; there is no
// backend or flag that disables it.
//
// It returns (decision, operatorReason, modelReason). operatorReason names the
// exact rule that matched and belongs in the event log and the approval prompt.
// modelReason is deliberately vague: telling the model which substring tripped
// the filter hands it a bypass oracle it can iterate against.
func (e *Engine) CheckExec(command string) (Decision, string, string) {
	lc := strings.ToLower(command)

	for _, bad := range e.deny {
		if strings.Contains(lc, bad) {
			return Deny, "blocked substring: " + bad, "blocked by policy (destructive-command backstop)"
		}
	}
	if why := fetchesAndExecutes(lc); why != "" {
		return Deny, why, "blocked by policy (remote code execution pattern)"
	}

	switch e.cfg.ExecMode {
	case "deny":
		return Deny, "exec_mode=deny", "exec is disabled by operator policy"
	case "allow":
		return Allow, "exec_mode=allow", ""
	default:
		return Ask, "exec_mode=ask", ""
	}
}

// interpreters are binaries that execute code read from stdin or a file.
// Piping downloaded content into any of them is remote code execution; the
// original implementation only knew about shells, so `curl x | python3` passed.
var interpreters = map[string]bool{
	"sh": true, "bash": true, "zsh": true, "dash": true, "ksh": true, "csh": true,
	"tcsh": true, "fish": true, "ash": true, "busybox": true,
	"python": true, "python2": true, "python3": true, "perl": true, "ruby": true,
	"node": true, "nodejs": true, "deno": true, "bun": true, "php": true, "lua": true,
	"osascript": true, "pwsh": true, "powershell": true,
}

// downloaders fetch remote content.
var downloaders = map[string]bool{
	"curl": true, "wget": true, "fetch": true, "aria2c": true, "httpie": true, "http": true,
}

// fetchesAndExecutes detects remote-code-execution shapes. Returns a reason, or
// "" if the command looks clean. Covers three families the original missed:
//
//	curl x | sh                (pipe into an interpreter — was partly covered)
//	curl x -o /tmp/a && sh a   (download, then execute — no pipe at all)
//	eval "$(curl x)"           (command substitution — no pipe at all)
func fetchesAndExecutes(cmd string) string {
	// 1. Pipe into an interpreter.
	if segs := strings.Split(cmd, "|"); len(segs) > 1 {
		for _, seg := range segs[1:] {
			if bin := leadingBinary(seg); interpreters[bin] {
				return "pipe-to-interpreter (" + bin + ") is always blocked"
			}
		}
	}

	// 2. Command substitution or process substitution wrapping a downloader.
	//    $(curl ...), `curl ...`, <(curl ...)
	for _, open := range []string{"$(", "`", "<("} {
		i := 0
		for {
			j := strings.Index(cmd[i:], open)
			if j < 0 {
				break
			}
			i += j + len(open)
			if bin := leadingBinary(cmd[i:]); downloaders[bin] {
				return "executing downloaded content via command substitution is always blocked"
			}
		}
	}

	// 3. A downloader and an interpreter both present in a chained command
	//    (";", "&&", "||", newline). This is the download-then-run shape.
	if hasDownloader(cmd) {
		for _, seg := range splitChain(cmd) {
			if bin := leadingBinary(seg); interpreters[bin] && !hasDownloader(seg) {
				return "download-then-execute sequence is always blocked"
			}
		}
	}
	return ""
}

func splitChain(cmd string) []string {
	r := strings.NewReplacer("&&", "\n", "||", "\n", ";", "\n", "&", "\n")
	return strings.Split(r.Replace(cmd), "\n")
}

func hasDownloader(s string) bool {
	for _, f := range strings.Fields(s) {
		if downloaders[basename(strings.Trim(f, "\"'`()$<>"))] {
			return true
		}
	}
	return false
}

// leadingBinary returns the basename of the first word of a command segment,
// unwrapping common prefixes like sudo/env/nohup/time and any VAR=value
// assignments, so "sudo /bin/sh" and "FOO=1 python3" both resolve correctly.
func leadingBinary(seg string) string {
	fields := strings.Fields(seg)
	for len(fields) > 0 {
		bin := basename(strings.Trim(fields[0], "\"'`()$<>{}"))
		switch {
		case bin == "":
			fields = fields[1:]
		case strings.Contains(fields[0], "=") && !strings.HasPrefix(fields[0], "="):
			fields = fields[1:] // VAR=value prefix
		case bin == "sudo" || bin == "env" || bin == "nohup" || bin == "time" ||
			bin == "doas" || bin == "nice" || bin == "stdbuf" || bin == "setsid" ||
			bin == "xargs" || bin == "command" || bin == "exec":
			fields = fields[1:]
			// skip flags belonging to the wrapper
			for len(fields) > 0 && strings.HasPrefix(fields[0], "-") {
				fields = fields[1:]
			}
		default:
			return bin
		}
	}
	return ""
}

func basename(s string) string {
	if i := strings.LastIndexAny(s, "/\\"); i >= 0 {
		return s[i+1:]
	}
	return s
}

// TimeoutSeconds returns the exec timeout.
func (e *Engine) TimeoutSeconds() int {
	if e.cfg.ExecTimeoutSeconds <= 0 {
		return 60
	}
	return e.cfg.ExecTimeoutSeconds
}

// ExecMode returns the configured mode (for doctor output).
func (e *Engine) ExecMode() string {
	if e.cfg.ExecMode == "" {
		return "ask"
	}
	return e.cfg.ExecMode
}
