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
	"os"
	"path/filepath"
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
	// protected are paths exec must not name — the data dir above all, which
	// holds config.json (API keys), the event log, and the memory files that are
	// re-injected into every prompt. Without this, one `cat` reads the operator's
	// credentials, and one `>>` gives a prompt-injected turn PERSISTENT standing
	// orders in every future context.
	//
	// This is defense-in-depth, NOT containment: it is textual, so a determined
	// command can still evade it (relative paths, `cd`, string building). Real
	// confinement needs an OS boundary (Landlock/seccomp); until gcrab ships one,
	// do not claim exec is sandboxed.
	protected []string
}

// New builds the policy engine. protectedPaths are directories exec must not
// reference (pass the data dir); they are variadic so existing callers and tests
// keep working unchanged.
func New(cfg config.PolicyConfig, protectedPaths ...string) *Engine {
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
	var protected []string
	seenP := map[string]bool{}
	for _, p := range protectedPaths {
		for _, v := range protectedVariants(p) {
			if v != "" && !seenP[v] {
				seenP[v] = true
				protected = append(protected, v)
			}
		}
	}
	return &Engine{cfg: cfg, deny: deny, protected: protected}
}

// protectedVariants expands a path into the textual forms a command would
// plausibly use to name it: the absolute path, and (when the path is under the
// operator's home) the ~ and $HOME spellings.
func protectedVariants(p string) []string {
	if strings.TrimSpace(p) == "" {
		return nil
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return nil
	}
	abs = filepath.Clean(abs)
	// Refuse to protect a path so broad it would deny everything.
	if abs == "/" || abs == "." {
		return nil
	}
	out := []string{strings.ToLower(abs)}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if rel, err := filepath.Rel(home, abs); err == nil &&
			rel != "." && !strings.HasPrefix(rel, "..") {
			rel = filepath.ToSlash(rel)
			out = append(out, strings.ToLower("~/"+rel), strings.ToLower("$home/"+rel))
		}
	}
	return out
}

// ProtectedPaths returns the effective protected-path rules (for doctor).
func (e *Engine) ProtectedPaths() []string { return append([]string(nil), e.protected...) }

// containsPath reports whether s names the path p — as a path, not as a bare
// substring. A plain strings.Contains would make the data dir "~/.gcrab" match
// the workspace "~/.gcrab-workspace" and block ordinary work, so a hit only
// counts when p ends at a real boundary: end of string, a "/" (naming something
// inside it), or a shell delimiter. A following [A-Za-z0-9._-] means this is a
// DIFFERENT path that merely starts with the same characters.
func containsPath(s, p string) bool {
	if p == "" {
		return false
	}
	for i := 0; ; {
		idx := strings.Index(s[i:], p)
		if idx < 0 {
			return false
		}
		end := i + idx + len(p)
		if end >= len(s) {
			return true
		}
		c := s[end]
		if c == '/' {
			return true
		}
		isPathChar := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '-' || c == '.' || c == '_'
		if !isPathChar {
			return true
		}
		i = i + idx + 1
	}
}

// DenyRules returns the effective backstop (for `gcrab doctor` / policy test).
func (e *Engine) DenyRules() []string { return append([]string(nil), e.deny...) }

// CheckMemory decides whether the remember tool may write.
//
// Separate from CheckExec because the risk is different in kind, not degree.
// exec is immediate and visible in its result; a memory write is quiet now and
// loud later — it lands in the system prompt of every subsequent turn in that
// namespace, including turns long after whatever prompted it has scrolled out
// of history. Operators who want a human in the loop for durable state can set
// memory_mode=ask without paying the approval cost on every command.
//
// Defaults to Allow when unset: that is what gcrab did before the mode
// existed, and a config written against an older version must keep working.
func (e *Engine) CheckMemory() (Decision, string) {
	switch strings.ToLower(strings.TrimSpace(e.cfg.MemoryMode)) {
	case "deny":
		return Deny, "policy.memory_mode=deny"
	case "ask":
		return Ask, "policy.memory_mode=ask"
	default:
		return Allow, "policy.memory_mode=allow"
	}
}

// CheckWeb decides whether a web tool (web_search, web_fetch) may run.
//
// The default is Deny, unlike memory: a config that never mentions web_mode
// must not find its agent on the network after an upgrade. Which hosts may be
// fetched is a separate rule (web.allow_hosts / deny_hosts) enforced by the
// fetcher on every hop; this is only the mode.
func (e *Engine) CheckWeb() (Decision, string) {
	switch strings.ToLower(strings.TrimSpace(e.cfg.WebMode)) {
	case "allow":
		return Allow, "policy.web_mode=allow"
	case "ask":
		return Ask, "policy.web_mode=ask"
	default:
		return Deny, "policy.web_mode=deny"
	}
}

// WebMode reports the effective web policy, resolving the empty value to its
// default (deny).
func (e *Engine) WebMode() string {
	d, _ := e.CheckWeb()
	return string(d)
}

// CheckMCP decides whether a tool from an MCP server may run.
//
// The default is Deny, as for the web tools and for the same reason: a config
// that never mentions mcp_mode must not find its agent driving a browser
// after an upgrade. Which tools exist at all is a separate, per-server
// allowlist (mcp.servers.<name>.tools); this is only the mode.
func (e *Engine) CheckMCP() (Decision, string) {
	switch strings.ToLower(strings.TrimSpace(e.cfg.MCPMode)) {
	case "allow":
		return Allow, "policy.mcp_mode=allow"
	case "ask":
		return Ask, "policy.mcp_mode=ask"
	default:
		return Deny, "policy.mcp_mode=deny"
	}
}

// MCPMode reports the effective MCP policy, resolving the empty value to its
// default (deny).
func (e *Engine) MCPMode() string {
	d, _ := e.CheckMCP()
	return string(d)
}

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
	// Normalize shell word-splitting obfuscation ($IFS/${IFS}) before any
	// analysis: a real shell expands these to whitespace, so `curl x |${IFS}sh`
	// runs sh. Detectors that tokenize on literal whitespace would otherwise
	// miss it entirely. Applied to both the substring scan and the RCE parser.
	norm := normalizeIFS(command)
	lc := strings.ToLower(norm)

	for _, bad := range e.deny {
		if strings.Contains(lc, bad) {
			return Deny, "blocked substring: " + bad, "blocked by policy (destructive-command backstop)"
		}
	}
	// The data dir holds credentials, the audit log, and the memory that is
	// re-injected into every prompt. exec has no business naming it.
	for _, p := range e.protected {
		if containsPath(lc, p) {
			return Deny, "blocked protected path: " + p, "blocked by policy (protected path)"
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
	if segs := splitTop(cmd, '|'); len(segs) > 1 {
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
			bin := leadingBinary(seg)
			// (a) run a downloaded file through an interpreter: `python3 /tmp/x`
			if interpreters[bin] {
				if script := interpreterScript(seg); script != "" {
					for _, t := range targets {
						if sameFile(script, t) {
							return "running a downloaded file (" + script + ") is always blocked"
						}
					}
				}
			}
			// (b) execute a downloaded file directly: `chmod +x /tmp/x && /tmp/x`.
			// The executed binary itself is a downloaded target.
			for _, t := range targets {
				if sameFile(bin, t) {
					return "executing a downloaded file (" + bin + ") is always blocked"
				}
			}
		}
	}
	return ""
}

// splitChain splits a command on top-level chain operators (&&, ||, ;, &, and
// newline), ignoring operators inside single or double quotes.
func splitChain(cmd string) []string {
	var segs []string
	var b strings.Builder
	var q byte // current quote char, 0 if none
	flush := func() {
		segs = append(segs, b.String())
		b.Reset()
	}
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		if q != 0 {
			b.WriteByte(c)
			if c == q {
				q = 0
			}
			continue
		}
		switch c {
		case '\'', '"':
			q = c
			b.WriteByte(c)
		case '\n', ';':
			flush()
		case '&':
			if i+1 < len(cmd) && cmd[i+1] == '&' {
				i++
			}
			flush()
		case '|':
			if i+1 < len(cmd) && cmd[i+1] == '|' {
				i++
				flush()
			} else {
				b.WriteByte(c) // a single | is a pipe, not a chain separator
			}
		default:
			b.WriteByte(c)
		}
	}
	flush()
	return segs
}

// splitTop splits on top-level occurrences of sep, ignoring quoted regions, so
// a `|` inside `git commit -m "curl | sh"` is not treated as a pipe.
func splitTop(s string, sep byte) []string {
	var segs []string
	var b strings.Builder
	var q byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if q != 0 {
			b.WriteByte(c)
			if c == q {
				q = 0
			}
			continue
		}
		switch c {
		case '\'', '"':
			q = c
			b.WriteByte(c)
		case sep:
			// A doubled separator (||) is a chain operator, not our target;
			// keep it intact within one segment for splitTop('|') callers.
			if sep == '|' && i+1 < len(s) && s[i+1] == '|' {
				b.WriteByte(c)
				b.WriteByte(s[i+1])
				i++
				continue
			}
			segs = append(segs, b.String())
			b.Reset()
		default:
			b.WriteByte(c)
		}
	}
	segs = append(segs, b.String())
	return segs
}

// normalizeIFS replaces $IFS and ${IFS} with a space, matching what a real
// shell does before word-splitting. Without this, whitespace-free payloads like
// `curl x|${IFS}sh` evade every tokenizing detector.
func normalizeIFS(cmd string) string {
	cmd = strings.ReplaceAll(cmd, "${IFS}", " ")
	// $IFS not followed by an identifier char (so we don't eat $IFSFOO).
	var b strings.Builder
	for i := 0; i < len(cmd); {
		if strings.HasPrefix(cmd[i:], "$IFS") {
			j := i + 4
			if j >= len(cmd) || !isIdentByte(cmd[j]) {
				b.WriteByte(' ')
				i = j
				continue
			}
		}
		b.WriteByte(cmd[i])
		i++
	}
	return b.String()
}

func isIdentByte(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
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

// valueFlags are short flags used by the wrapper commands that take a SEPARATE
// value token (e.g. `sudo -u root`, `nice -n 10`, `xargs -I {}`). Without
// consuming the value, unwrap would resolve the executed binary to the value
// (`root`, `10`) instead of the real command — the B1 RCE bypass.
var valueFlags = map[string]bool{
	"-u": true, "-g": true, "-U": true, "-C": true, // sudo
	"-n": true, "-c": true, "-p": true, "-t": true, // nice/ionice/watch
	"-I": true, "-P": true, "-s": true, "-L": true, "-a": true, "-d": true, "-E": true, // xargs/flock
	"-k": true, "-w": true, "-R": true, "-x": true,
}

// skipWrapperFlags advances past a wrapper's flags, consuming a following value
// token for any flag known to take one (and any --long=value single token).
func skipWrapperFlags(fs []string) []string {
	for len(fs) > 0 && strings.HasPrefix(fs[0], "-") && fs[0] != "-" {
		f := fs[0]
		fs = fs[1:]
		// --long=value is one token (already consumed). A bare --long or short
		// value-flag consumes the next token if it isn't itself a flag.
		if !strings.Contains(f, "=") && valueFlags[f] && len(fs) > 0 && !strings.HasPrefix(fs[0], "-") {
			fs = fs[1:]
		}
	}
	return fs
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
			fs = skipWrapperFlags(fs[1:])
		case argWrappers[bin]:
			fs = skipWrapperFlags(fs[1:])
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

// MemoryMode reports the effective remember policy, resolving the empty value
// to its default so doctor shows what gcrab will actually do rather than what
// the file happens to say.
func (e *Engine) MemoryMode() string {
	d, _ := e.CheckMemory()
	switch d {
	case Deny:
		return "deny"
	case Ask:
		return "ask"
	default:
		return "allow"
	}
}
