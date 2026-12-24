// Package migrate imports an existing OpenClaw or Hermes install into gcrab's
// config + memory formats. Migration is a proven switch-driver (Hermes's
// one-command OpenClaw import is a top adoption reason), so gcrab courts the
// churn already leaving OpenClaw with `gcrab migrate`.
//
// Both incumbents scatter their state differently — OpenClaw is a TypeScript
// monorepo with per-agent workspaces and JSON/`.env` config; Hermes is a Python
// app with bounded MEMORY.md / USER.md and `.env` secrets. Rather than hard-code
// two brittle schemas, the importer SCAVENGES: it reads the well-known files
// each ships (JSON, `.env`, and known markdown), matches keys by a normalized
// alias table, and reports exactly what did and did not map. Unknown structure
// is skipped and reported, never silently dropped.
//
// Stdlib only (gcrab is a single static binary): JSON and `.env` are parsed
// fully; YAML is scanned best-effort for top-level `key: value` pairs.
package migrate

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/gcrab/gcrab/internal/config"
)

// MemoryNamespace is the namespace imported memory is seeded into: the one in
// the returned config, or this default when the config named none.
const MemoryNamespace = "default"

// Source identifies which incumbent a directory came from.
type Source string

const (
	OpenClaw Source = "openclaw"
	Hermes   Source = "hermes"
	Auto     Source = "auto" // detect from directory contents
)

// Report records what the import did, so the operator can trust it: every
// mapping is named, every skip is explained, and secrets are surfaced as
// env-var guidance (never copied as raw values into the report).
type Report struct {
	Source   Source
	Detected Source   // what auto-detection concluded (== Source unless Auto)
	Mapped   []string // "agent.system_prompt ← persona.md"
	Skipped  []string // "exec allowlist (12 entries) — gcrab uses a deny backstop"
	Secrets  []string // env-var guidance
}

func (r *Report) mapped(s string) { r.Mapped = append(r.Mapped, s) }
func (r *Report) skip(s string)   { r.Skipped = append(r.Skipped, s) }
func (r *Report) secret(s string) { r.Secrets = append(r.Secrets, s) }

// scavenged is the merged, source-agnostic view of a config directory.
type scavenged struct {
	// kv maps normalized leaf key → first value seen (JSON leaves, .env, YAML).
	kv map[string]any
	// env holds raw KEY→VALUE from all .env files (case preserved).
	env map[string]string
	// memory is concatenated markdown from MEMORY.md / USER.md / memory*.md.
	memory string
	// prompt is the best-RANKED system-prompt / persona file body found.
	prompt     string
	promptSrc  string
	promptRank int
	// memFiles counts the memory files concatenated into memory, and
	// memRedactions records credential-shaped strings removed from them.
	memFiles      int
	memRedactions map[string]int
	// root is the directory being imported, for naming files relative to it.
	root string
	// symlinks counts entries skipped because they were symlinks, and
	// truncated names files larger than maxBytes whose tail was not read.
	symlinks  int
	truncated []string
	// files counts what was read (for the report).
	files int
}

// Import reads srcDir as an OpenClaw/Hermes install and returns a gcrab config
// (base, mutated with anything that mapped), the memory text to seed, and a
// Report. It never reads a secret into the returned config; provider selection,
// model, base URL, allowlists, system prompt, and memory are mapped, while API
// keys and bot tokens are surfaced as env-var guidance.
func Import(srcDir string, want Source, base config.Config) (config.Config, string, Report, error) {
	rep := Report{Source: want}
	info, err := os.Stat(srcDir)
	if err != nil {
		return base, "", rep, fmt.Errorf("source %s: %w", srcDir, err)
	}
	if !info.IsDir() {
		return base, "", rep, fmt.Errorf("source %s is not a directory", srcDir)
	}

	sc, err := scavenge(srcDir)
	if err != nil {
		return base, "", rep, err
	}

	detected := want
	if want == Auto {
		detected = detect(srcDir, sc)
	}
	rep.Detected = detected
	if want == Auto {
		rep.Source = detected
	}
	if sc.files == 0 {
		rep.skip("no recognizable config files found under " + srcDir)
	}

	// --- provider / model / base URL ---
	mapProvider(&base, sc, &rep)

	// --- system prompt / persona ---
	if p := firstString(sc, systemPromptKeys); p != "" {
		// A persona is sent to the model on every turn, exactly like memory,
		// so it gets the same credential pass.
		p, found := redactCredentials(p)
		sc.addRedactions(found)
		base.Agent.SystemPrompt = p
		rep.mapped("agent.system_prompt ← config key")
	} else if sc.prompt != "" {
		base.Agent.SystemPrompt = sc.prompt
		rep.mapped("agent.system_prompt ← " + sc.promptSrc)
	} else {
		rep.skip("system prompt / persona — none found (keeping gcrab default)")
	}

	// --- telegram allowlist + bot token guidance ---
	mapTelegram(&base, sc, &rep)

	// --- exec/tool allowlists don't map to gcrab's deny-based policy ---
	for _, k := range []string{"allowed_commands", "command_allowlist", "tools_allowlist", "allowed_tools"} {
		if _, ok := sc.kv[normalize(k)]; ok {
			rep.skip(fmt.Sprintf("%q — gcrab uses a non-disableable deny backstop plus exec_mode=deny|ask|allow, not an allowlist; review docs/CONFIG-SCHEMA.md", k))
		}
	}

	// --- memory ---
	mem := strings.TrimSpace(sc.memory)
	if mem != "" {
		rep.mapped(fmt.Sprintf("memory ← %d bytes from %d file(s) (namespace %q)", len(mem), sc.memFiles, MemoryNamespace))
		// With memory_namespace empty, every chat reads a namespace named
		// after its own session, so memory seeded into "default" would sit on
		// disk and never reach a prompt. Imported memory belonged to the agent
		// as a whole, so the import shares it the same way — and says so,
		// because it also means chats share what they remember from now on.
		if base.Agent.MemoryNamespace == "" {
			base.Agent.MemoryNamespace = MemoryNamespace
			rep.mapped(fmt.Sprintf("agent.memory_namespace ← %q, so every chat reads the imported memory (and shares new notes). Clear it for per-chat memory; the imported memory will then not be read.", MemoryNamespace))
		}
		// Imported memory is written as note files, which have no corpus cap:
		// nothing is cut. agent.memory_max_bytes is the per-turn recall
		// budget, so it decides how much of this is read on one turn, not how
		// much is kept.
		if cap := base.Agent.MemoryMaxBytes; cap > 0 && len(mem) > cap {
			rep.mapped(fmt.Sprintf("memory is %d bytes and agent.memory_max_bytes is %d — all of it is kept as searchable notes; each turn recalls up to %d bytes of the notes that match", len(mem), cap, cap))
		}
	} else {
		rep.skip("memory — none found")
	}
	if len(sc.memRedactions) > 0 {
		kinds := make([]string, 0, len(sc.memRedactions))
		total := 0
		for k, n := range sc.memRedactions {
			kinds = append(kinds, fmt.Sprintf("%s x%d", k, n))
			total += n
		}
		sort.Strings(kinds)
		rep.secret(fmt.Sprintf("%d credential-shaped string(s) were REDACTED from imported memory and persona files (%s). The values were not copied into the config, the memory, or this report. Treat them as compromised and rotate them.",
			total, strings.Join(kinds, ", ")))
	}

	if sc.symlinks > 0 {
		rep.skip(fmt.Sprintf("%d symlink(s) were NOT followed — an import reads only files that are really inside %s; copy the targets in if you want them", sc.symlinks, srcDir))
	}
	if len(sc.truncated) > 0 {
		sort.Strings(sc.truncated)
		rep.skip(fmt.Sprintf("%d file(s) are larger than %d KB and only their first %d KB was read: %s",
			len(sc.truncated), maxBytes/1024, maxBytes/1024, strings.Join(sc.truncated, ", ")))
	}

	rep.mapped(fmt.Sprintf("(scanned %d config files)", sc.files))
	return base, mem, rep, nil
}

// --- alias tables (normalized keys) ---

var systemPromptKeys = []string{"system_prompt", "systemprompt", "persona", "instructions", "prompt", "agent_prompt", "character", "system_message", "systemmessage"}
var providerKeys = []string{"provider", "llm_provider", "backend", "llm"}
var modelKeys = []string{"model", "model_name", "llm_model", "chat_model", "anthropic_model", "openai_model", "default_model"}
var baseURLKeys = []string{"base_url", "baseurl", "api_base", "apibase", "openai_base_url", "ollama_host", "ollama_base_url", "endpoint"}
var allowedChatKeys = []string{"allowed_chat_ids", "allowedchatids", "allowlist", "allowed_users", "allowed_ids", "admins", "admin_ids", "owner_id", "owner", "whitelist", "allowed_user_ids"}
var botTokenKeys = []string{"telegram_bot_token", "bot_token", "telegram_token"}

func mapProvider(base *config.Config, sc *scavenged, rep *Report) {
	model := firstString(sc, modelKeys)
	baseURL := firstString(sc, baseURLKeys)
	provider := strings.ToLower(firstString(sc, providerKeys))

	// Infer provider from the strongest available signal.
	looksLocal := baseURL != "" && (strings.Contains(baseURL, "11434") || strings.Contains(baseURL, "127.0.0.1") || strings.Contains(baseURL, "localhost") || strings.Contains(baseURL, "ollama"))
	looksOpenRouter := baseURL != "" && strings.Contains(baseURL, "openrouter")
	looksAnthropic := strings.Contains(provider, "anthropic") || strings.Contains(strings.ToLower(model), "claude") || sc.env["ANTHROPIC_API_KEY"] != ""

	// A placeholder like "default"/"auto" is not a real model — importing it
	// verbatim would write a config that resolves to nothing.
	modelUsable := model != "" && !isPlaceholder(model)
	if model != "" && !modelUsable {
		rep.skip(fmt.Sprintf("model — found placeholder %q, keeping gcrab default (set a real model in config)", model))
	}

	switch {
	case looksLocal || looksOpenRouter || strings.Contains(provider, "openai") || strings.Contains(provider, "ollama") || sc.env["OPENAI_API_KEY"] != "" || sc.env["OPENROUTER_API_KEY"] != "":
		base.Provider = "openai-compat"
		if baseURL != "" {
			base.OpenAI.BaseURL = baseURL
			rep.mapped("openai_compat.base_url ← " + baseURL)
		}
		if modelUsable {
			base.OpenAI.Model = model
			rep.mapped("openai_compat.model ← " + model)
		}
		rep.mapped("provider ← openai-compat (inferred)")
	case looksAnthropic:
		base.Provider = "anthropic"
		if modelUsable {
			base.Anthropic.Model = model
			rep.mapped("anthropic.model ← " + model)
		}
		rep.mapped("provider ← anthropic (inferred)")
	default:
		rep.skip("provider/model — no clear signal (keeping gcrab default: " + base.Provider + ")")
	}

	// Secrets: never copied into config.json. gcrab reads them from the
	// environment; tell the operator which vars matter.
	if sc.env["ANTHROPIC_API_KEY"] != "" {
		rep.secret("ANTHROPIC_API_KEY found — gcrab reads it from the environment automatically; export it for the gcrab service (not copied into config.json).")
	}
	if sc.env["OPENROUTER_API_KEY"] != "" {
		rep.secret("OPENROUTER_API_KEY found — gcrab uses it only when the base URL is openrouter.ai; export it for the service.")
	}
	if sc.env["OPENAI_API_KEY"] != "" {
		rep.secret("OPENAI_API_KEY found — set GCRAB_OPENAI_COMPAT_API_KEY for gcrab's openai-compat provider.")
	}
}

func mapTelegram(base *config.Config, sc *scavenged, rep *Report) {
	var ids []int64
	for _, k := range allowedChatKeys {
		if v, ok := sc.kv[normalize(k)]; ok {
			ids = append(ids, toInt64s(v)...)
		}
	}
	ids = dedupeInt64(ids)
	if len(ids) > 0 {
		base.Telegram.AllowedChatIDs = ids
		rep.mapped(fmt.Sprintf("telegram.allowed_chat_ids ← %d id(s)", len(ids)))
	}

	tokenFound := false
	for _, k := range botTokenKeys {
		if _, ok := sc.kv[normalize(k)]; ok {
			tokenFound = true
		}
	}
	if sc.env["TELEGRAM_BOT_TOKEN"] != "" || sc.env["BOT_TOKEN"] != "" {
		tokenFound = true
	}
	if tokenFound {
		rep.secret("a Telegram bot token was found — set GCRAB_TELEGRAM_BOT_TOKEN for gcrab (not copied into config.json). Then set telegram.enabled=true.")
	}
}

// --- scavenging ---

const (
	maxFiles = 800
	maxDepth = 7
	maxBytes = 512 * 1024 // per file
)

var skipDirs = map[string]bool{
	"node_modules": true, ".git": true, "venv": true, ".venv": true,
	"__pycache__": true, "dist": true, "build": true, ".cache": true,
}

func scavenge(root string) (*scavenged, error) {
	sc := &scavenged{kv: map[string]any{}, env: map[string]string{}, root: root}
	rootDepth := strings.Count(filepath.Clean(root), string(filepath.Separator))

	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil // unreadable entries are skipped, not fatal
		}
		if d.IsDir() {
			if skipDirs[d.Name()] {
				return filepath.SkipDir
			}
			if strings.Count(filepath.Clean(path), string(filepath.Separator))-rootDepth > maxDepth {
				return filepath.SkipDir
			}
			return nil
		}
		if sc.files >= maxFiles {
			return filepath.SkipDir
		}
		// A symlink is never followed. WalkDir already declines to descend
		// into a symlinked directory; a symlinked FILE would otherwise be
		// opened and read, so `memory/notes.md -> /etc/shadow` (or a link to
		// another user's file) would be copied into memory and from there into
		// every prompt.
		if d.Type()&os.ModeSymlink != 0 {
			sc.symlinks++
			return nil
		}
		name := strings.ToLower(d.Name())
		ext := strings.ToLower(filepath.Ext(name))

		switch {
		case ext == ".json":
			sc.readJSON(path)
			sc.files++
		case name == ".env" || strings.HasPrefix(name, ".env.") || ext == ".env":
			sc.readEnv(path)
			sc.files++
		case ext == ".yaml" || ext == ".yml":
			sc.readYAMLish(path)
			sc.files++
		case isMemoryPath(path, name):
			sc.readMemory(path)
			sc.files++
		case isPromptFile(name):
			sc.readPrompt(path, d.Name())
			sc.files++
		}
		return nil
	})
	return sc, err
}

// isMemoryPath decides whether a file is memory CONTENT.
//
// Name matching alone missed almost all of it. On a real install, 109 of 129
// memory files were dated or topic-named markdown sitting INSIDE a directory
// called memory/ ("2026-03-20.md", "2026-02-08-playbook.md"); only the 20
// literal MEMORY.md files matched. The directory is the signal, not the name.
func isMemoryPath(path, name string) bool {
	if name == "memory.md" || name == "user.md" ||
		(strings.HasPrefix(name, "memory") && strings.HasSuffix(name, ".md")) {
		return true
	}
	return strings.HasSuffix(name, ".md") &&
		strings.EqualFold(filepath.Base(filepath.Dir(path)), "memory")
}

// promptFileRank orders persona/system-prompt files by how directly they
// describe WHO the agent is. Lower wins.
//
// SOUL.md is OpenClaw's persona convention and was previously not recognised
// at all, so every SOUL.md on an install was silently skipped and the import
// reported "system prompt / persona — none found". It ranks first: an agent's
// soul file is its identity, while AGENTS.md and TOOLS.md describe how it
// operates.
//
// The rank also replaces "whichever file the directory walk reached first",
// which made the result depend on filesystem order when an install had both.
var promptFileRank = map[string]int{
	"soul.md":           0,
	"persona.md":        1,
	"character.md":      2,
	"system.md":         3,
	"system_prompt.txt": 4,
	"agents.md":         5,
	"agent.md":          6,
	"prompt.md":         7,
	"instructions.md":   8,
}

func isPromptFile(name string) bool {
	_, ok := promptFileRank[name]
	return ok
}

func (sc *scavenged) readJSON(path string) {
	b, err := sc.read(path)
	if err != nil {
		return
	}
	var v any
	if json.Unmarshal(b, &v) != nil {
		return
	}
	flatten(v, sc.kv)
}

// flatten records every leaf value under its normalized LAST key segment
// (first-wins), so alias matching works regardless of nesting depth.
func flatten(v any, out map[string]any) {
	switch m := v.(type) {
	case map[string]any:
		for k, child := range m {
			nk := normalize(k)
			switch child.(type) {
			case map[string]any:
				flatten(child, out)
			default:
				if _, exists := out[nk]; !exists {
					out[nk] = child
				}
				// still recurse into arrays of objects
				if arr, ok := child.([]any); ok {
					for _, e := range arr {
						if _, isObj := e.(map[string]any); isObj {
							flatten(e, out)
						}
					}
				}
			}
		}
	}
}

func (sc *scavenged) readEnv(path string) {
	b, err := sc.read(path)
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		val = strings.Trim(strings.TrimSpace(val), `"'`)
		sc.env[k] = val
		if _, exists := sc.kv[normalize(k)]; !exists {
			sc.kv[normalize(k)] = val
		}
	}
}

// readYAMLish is a best-effort top-level `key: value` scanner (no YAML dep).
func (sc *scavenged) readYAMLish(path string) {
	b, err := sc.read(path)
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(b), "\n") {
		if line == "" || line[0] == ' ' || line[0] == '\t' || line[0] == '#' || line[0] == '-' {
			continue // only unindented scalars; skip nesting/lists/comments
		}
		k, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		val = strings.TrimSpace(val)
		val = strings.Trim(val, `"'`)
		if val == "" {
			continue // a mapping/section header, not a scalar
		}
		if nk := normalize(k); nk != "" {
			if _, exists := sc.kv[nk]; !exists {
				sc.kv[nk] = val
			}
		}
	}
}

func (sc *scavenged) readMemory(path string) {
	b, err := sc.read(path)
	if err != nil {
		return
	}
	body := strings.TrimSpace(string(b))
	if body == "" {
		return
	}
	// Memory is injected into the system prompt on EVERY turn, so a credential
	// sitting in a memory file is handed to the model on every request. Found
	// on a real install: live-looking Telegram bot tokens in three files.
	// Importing them as-is would copy the credential into a second system and
	// a second prompt surface.
	body, found := redactCredentials(body)
	sc.addRedactions(found)
	sc.memFiles++
	if sc.memory != "" {
		sc.memory += "\n\n"
	}
	// The path relative to the source, not the bare file name: an install has
	// one MEMORY.md per agent, and "imported from MEMORY.md" twenty times says
	// nothing about whose memory each block was.
	sc.memory += fmt.Sprintf("<!-- imported from %s -->\n%s", sc.rel(path), body)
}

func (sc *scavenged) addRedactions(found map[string]int) {
	for kind, n := range found {
		if sc.memRedactions == nil {
			sc.memRedactions = map[string]int{}
		}
		sc.memRedactions[kind] += n
	}
}

// rel names a file relative to the directory being imported.
func (sc *scavenged) rel(path string) string {
	if r, err := filepath.Rel(sc.root, path); err == nil && !strings.HasPrefix(r, "..") {
		return filepath.ToSlash(r)
	}
	return filepath.Base(path)
}

// read is readCapped that records a file whose tail was cut off, so the report
// can say so instead of importing a silent prefix.
func (sc *scavenged) read(path string) ([]byte, error) {
	b, truncated, err := readCapped(path, maxBytes)
	if err == nil && truncated {
		sc.truncated = append(sc.truncated, sc.rel(path))
	}
	return b, err
}

// readPrompt keeps the best-RANKED prompt file rather than the first one the
// walk happened to reach, so an install carrying both SOUL.md and AGENTS.md
// maps its persona deterministically instead of by directory order.
func (sc *scavenged) readPrompt(path, display string) {
	rank, ok := promptFileRank[strings.ToLower(filepath.Base(path))]
	if !ok {
		return
	}
	if sc.prompt != "" && rank >= sc.promptRank {
		return
	}
	b, err := sc.read(path)
	if err != nil {
		return
	}
	if body := strings.TrimSpace(string(b)); body != "" {
		// Same credential pass as memory: the persona is in every prompt too.
		body, found := redactCredentials(body)
		sc.addRedactions(found)
		sc.prompt = body
		sc.promptSrc = display
		sc.promptRank = rank
	}
}

// errNotRegular is returned for a symlink, device, FIFO or directory.
var errNotRegular = errors.New("not a regular file (symlinks are not followed)")

// openRegular opens path only if it is a regular file. It refuses a symlink
// rather than following it, and refuses devices and FIFOs, which could block
// the import or feed it unbounded data.
func openRegular(path string) (*os.File, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, errNotRegular
	}
	// #nosec G304 -- operator-supplied source dir being imported
	return os.OpenFile(path, os.O_RDONLY|oNoFollow, 0)
}

// readCapped reads at most limit bytes of a regular file. truncated reports
// that the file was larger, so a caller can report or refuse instead of
// treating a prefix as the whole file.
func readCapped(path string, limit int) (b []byte, truncated bool, err error) {
	f, err := openRegular(path)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	b, err = io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil {
		return nil, false, err
	}
	if len(b) > limit {
		return b[:limit], true, nil
	}
	return b, false, nil
}

// detect guesses the incumbent from directory fingerprints. Real migration
// targets are the RUNTIME data dirs (~/.openclaw, a Hermes home), not the source
// checkouts, so the runtime layout is fingerprinted first.
func detect(root string, sc *scavenged) Source {
	has := func(rel string) bool {
		_, err := os.Stat(filepath.Join(root, rel))
		return err == nil
	}
	switch {
	// OpenClaw runtime data dir: per-agent workspaces plus its canvas/browser
	// panes or a fleet doc. This is what `~/.openclaw` actually looks like.
	case has("agents") && (has("canvas") || has("browser") || has("FLEET.md")):
		return OpenClaw
	// OpenClaw source checkout (TS monorepo markers).
	case has("pnpm-lock.yaml") || has("extensions") || has("gateway") || has("package.json"):
		return OpenClaw
	// Hermes: Python entrypoints, or its bounded MEMORY.md + USER.md pair
	// (require BOTH so a lone USER.md in an OpenClaw tree can't misclassify).
	case has("run_agent.py") || has("hermes_cli") || sc.env["HERMES_HOME"] != "" || (has("USER.md") && has("MEMORY.md")):
		return Hermes
	default:
		return OpenClaw
	}
}

// isPlaceholder rejects non-model sentinels that incumbents use for "pick a
// default" — importing them verbatim would write a config that resolves to no
// real model.
func isPlaceholder(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "default", "auto", "none", "null", "model", "your-model", "changeme", "example":
		return true
	}
	return false
}

// --- small helpers ---

func normalize(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func firstString(sc *scavenged, keys []string) string {
	for _, k := range keys {
		if v, ok := sc.kv[normalize(k)]; ok {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

// toInt64s coerces a scavenged value (number, string, comma list, or array) into
// chat IDs, ignoring anything non-numeric.
func toInt64s(v any) []int64 {
	var out []int64
	add := func(s string) {
		s = strings.TrimSpace(s)
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			out = append(out, n)
		}
	}
	switch t := v.(type) {
	case float64:
		out = append(out, int64(t))
	case string:
		for _, part := range strings.Split(t, ",") {
			add(part)
		}
	case []any:
		for _, e := range t {
			switch et := e.(type) {
			case float64:
				out = append(out, int64(et))
			case string:
				add(et)
			}
		}
	}
	return out
}

func dedupeInt64(in []int64) []int64 {
	seen := map[int64]bool{}
	var out []int64
	for _, n := range in {
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}
