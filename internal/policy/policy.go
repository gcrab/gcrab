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

// shells execute arbitrary bytes fed on stdin, so piping ANYTHING into one is
// the classic "run untrusted bytes" vector and is always blocked on a pipe.
var shells = map[string]bool{
	"sh": true, "bash": true, "zsh": true, "dash": true, "ksh": true, "csh": true,
	"tcsh": true, "fish": true, "ash": true, "busybox": true,
}

// interpreters run a script file (or stdin). Running a DOWNLOADED file through
// one is remote code execution. Shells are a subset. Deliberately excludes
// data tools like awk/sed: they need a specific -f/-e flag to execute a file,
// and treating them as interpreters false-positives on legitimate data
// processing (`awk '{...}' downloaded.csv`).
var interpreters = map[string]bool{
	"python": true, "python2": true, "python3": true, "perl": true, "ruby": true,
	"node": true, "nodejs": true, "deno": true, "bun": true, "php": true, "lua": true,
	"osascript": true, "pwsh": true, "powershell": true,
	"rscript": true, "tclsh": true, "wish": true, "expect": true,
	"jjs": true, "rhino": true, "groovy": true, "scala": true, "julia": true,
}

func init() {
	for s := range shells {
		interpreters[s] = true
	}
}

// downloaders fetch remote content.
var downloaders = map[string]bool{
	"curl": true, "wget": true, "fetch": true, "aria2c": true, "httpie": true, "http": true,
}

// flagWrappers run the command that follows, after their own flags (which never
// take a separate positional argument here). VAR=value prefixes are handled
// separately in leadingBinary.
var flagWrappers = map[string]bool{
	"sudo": true, "env": true, "nohup": true, "time": true, "doas": true,
	"nice": true, "stdbuf": true, "setsid": true, "command": true, "exec": true,
	"xargs": true, "unbuffer": true, "watch": true, "ionice": true,
}

// argWrappers consume exactly one positional argument (a duration, lock file,
// priority, or CPU mask) before the command they run. Without this, a pipe into
// `timeout 30 sh` or `flock /tmp/l bash` read the wrapper as the target and let
// the shell through.
var argWrappers = map[string]bool{
	"timeout": true, "flock": true, "chrt": true, "taskset": true,
}

// fetchesAndExecutes detects remote-code-execution shapes. Returns a reason, or
// "" if the command looks clean.
//
//	curl x | sh                     pipe into a shell (any pipe RHS shell)
//	curl x | python3                pipe FETCHED bytes into an interpreter
//	curl x -o /tmp/a && sh /tmp/a   download, then run the downloaded file
//	eval "$(curl x)"                execute command substitution of a fetch
//
// It deliberately does NOT block piping local data into an interpreter
// (`cat data | python3 script.py`) or fetching data then running a LOCAL script
// (`wget data.csv && python3 analyze.py data.csv`) — those are ordinary work.
func fetchesAndExecutes(cmd string) string {
	// 1. Pipe stages. The danger is piping bytes into an interpreter that reads
	//    its PROGRAM from stdin (no script-file argument): the piped bytes become
	//    code. Piping into `python3 script.py` is fine — the pipe is data for a
	//    local script. A stdin-program shell is always blocked (classic
	//    run-arbitrary-bytes vector); a stdin-program non-shell is blocked when
	//    fetched content is flowing into it.
	if segs := strings.Split(cmd, "|"); len(segs) > 1 {
		upstreamFetch := hasDownloader(segs[0])
		for _, seg := range segs[1:] {
			bin, isShell, stdinProgram := pipeTarget(seg)
			if stdinProgram && isShell {
				return "pipe-to-shell (" + bin + ") reading its program from stdin is always blocked"
			}
			if stdinProgram && upstreamFetch {
				return "piping downloaded content into " + bin + " is always blocked"
			}
			if hasDownloader(seg) {
				upstreamFetch = true
			}
		}
	}

	// 2. Command/process substitution wrapping a downloader: $(curl), `curl`, <(curl).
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

	// 3. Download-then-run: a downloader writes a file, and a later stage runs
	//    THAT file through an interpreter. Tracking the target filename avoids
	//    blocking the common "fetch data, run a local script on it" pattern.
	//    Targets are gathered per chain-segment so shell separators (`;`, `&&`)
	//    don't stick to the filename token.
	chain := splitChain(cmd)
	var targets []string
	for _, seg := range chain {
		targets = append(targets, downloadTargets(seg)...)
	}
	if len(targets) > 0 {
		for _, seg := range chain {
			if !interpreters[leadingBinary(seg)] {
				continue
			}
			script := interpreterScript(seg)
			if script == "" {
				continue
			}
			for _, t := range targets {
				if sameFile(script, t) {
					return "running a downloaded file (" + script + ") is always blocked"
				}
			}
		}
	}
	return ""
}

func splitChain(cmd string) []string {
	r := strings.NewReplacer("&&", "\n", "||", "\n", ";", "\n", "&", "\n")
	return strings.Split(r.Replace(cmd), "\n")
}

func fields(s string) []string { return strings.Fields(s) }

func clean(f string) string { return basename(strings.Trim(f, "\"'`()$<>{}")) }

func hasDownloader(s string) bool {
	for _, f := range fields(s) {
		if downloaders[clean(f)] {
			return true
		}
	}
	return false
}

// pipeTarget inspects a pipe-RHS segment. It returns the interpreter binary it
// resolves to, whether that is a shell, and whether the interpreter will read
// its PROGRAM from stdin (no script-file argument and no inline -c/-e code) —
// which is the only case where the piped bytes become executable code.
func pipeTarget(seg string) (bin string, isShell, stdinProgram bool) {
	fs := unwrap(fields(seg))
	if len(fs) == 0 {
		return "", false, false
	}
	b := clean(fs[0])
	if !interpreters[b] {
		return "", false, false
	}
	for _, f := range fs[1:] {
		if strings.HasPrefix(f, "-") {
			switch f {
			case "-c", "-e", "--eval":
				return b, shells[b], false // inline code; pipe is data
			}
			continue // other flags (e.g. -s, -q) don't name a file
		}
		return b, shells[b], false // positional script file; pipe is data
	}
	return b, shells[b], true // nothing to run but stdin
}

// downloadTargets returns the output filenames a downloader in seg writes to
// (-o F, -O F, --output F, --output=F, and > F / >> F redirections). Call it on
// a single chain segment so shell separators are already stripped.
func downloadTargets(seg string) []string {
	if !hasDownloader(seg) {
		return nil
	}
	var out []string
	fs := fields(seg)
	for i := 0; i < len(fs); i++ {
		f := fs[i]
		switch {
		case f == "-o" || f == "-O" || f == "--output":
			if i+1 < len(fs) {
				out = append(out, clean(fs[i+1]))
			}
		case strings.HasPrefix(f, "--output="):
			out = append(out, clean(strings.TrimPrefix(f, "--output=")))
		case f == ">" || f == ">>":
			if i+1 < len(fs) {
				out = append(out, clean(fs[i+1]))
			}
		case strings.HasPrefix(f, ">"):
			out = append(out, clean(strings.TrimLeft(f, ">")))
		}
	}
	return out
}

// interpreterScript returns the script-file argument an interpreter segment
// runs: the first non-flag token after the interpreter binary. Returns "" for
// inline code (`-c`, `-e`) or a REPL, which cannot name a downloaded file.
func interpreterScript(seg string) string {
	fs := fields(seg)
	fs = unwrap(fs)
	if len(fs) == 0 || !interpreters[clean(fs[0])] {
		return ""
	}
	for _, f := range fs[1:] {
		if strings.HasPrefix(f, "-") {
			if f == "-c" || f == "-e" || f == "--eval" || f == "-" {
				return "" // inline code / stdin, not a file
			}
			continue
		}
		return clean(f)
	}
	return ""
}

func sameFile(a, b string) bool {
	return a != "" && b != "" && (a == b || basename(a) == basename(b))
}

// unwrap strips VAR=value prefixes and wrapper commands, returning the fields
// starting at the actually-executed binary.
func unwrap(fs []string) []string {
	for len(fs) > 0 {
		f := fs[0]
		bin := clean(f)
		switch {
		case bin == "":
			fs = fs[1:]
		case strings.Contains(f, "=") && !strings.HasPrefix(f, "="):
			fs = fs[1:] // VAR=value prefix
		case flagWrappers[bin]:
			fs = fs[1:]
			for len(fs) > 0 && strings.HasPrefix(fs[0], "-") {
				fs = fs[1:]
			}
		case argWrappers[bin]:
			fs = fs[1:]
			for len(fs) > 0 && strings.HasPrefix(fs[0], "-") {
				// A few wrapper flags take their own value (timeout -s SIG /
				// -k DUR, flock -w SEC / -E CODE); consume it so it isn't
				// mistaken for the wrapper's positional.
				takesValue := map[string]bool{"-s": true, "-k": true, "-w": true, "-E": true}
				f := fs[0]
				fs = fs[1:]
				if takesValue[f] && len(fs) > 0 && !strings.HasPrefix(fs[0], "-") {
					fs = fs[1:]
				}
			}
			if len(fs) > 0 {
				fs = fs[1:] // the one positional (duration/file/mask)
			}
		default:
			return fs
		}
	}
	return fs
}

// leadingBinary returns the basename of the actually-executed binary of a
// segment, unwrapping VAR=value prefixes and wrapper commands so "sudo sh",
// "timeout 30 bash", and "FOO=1 python3" all resolve to the real target.
func leadingBinary(seg string) string {
	fs := unwrap(fields(seg))
	if len(fs) == 0 {
		return ""
	}
	return clean(fs[0])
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
