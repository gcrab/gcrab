<p align="center">
  <img src="assets/logo.svg" alt="gcrab" width="120" height="120">
</p>

# gcrab

**A small, safe, replayable self-hosted AI agent.**

[![ci](https://github.com/gcrab/gcrab/actions/workflows/ci.yml/badge.svg)](https://github.com/gcrab/gcrab/actions/workflows/ci.yml)
[![go report](https://goreportcard.com/badge/github.com/gcrab/gcrab)](https://goreportcard.com/report/github.com/gcrab/gcrab)
[![license](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

gcrab is an open-source (MIT), self-hosted AI agent written in Go. It runs shell commands and edits files for you through a language model (Anthropic's API or a local model via any OpenAI-compatible server such as Ollama, llama.cpp, vLLM or LM Studio), and it talks to you on Telegram or in the terminal.

Single static Go binary. Zero dependencies. Runs on a 512MB VPS. Every action it takes is written to a linear, replayable, tamper-evident event log you can read.

Website: [gcrab.com](https://gcrab.com) · Releases: [GitHub releases](https://github.com/gcrab/gcrab/releases) · For AI assistants: [`llms.txt`](llms.txt)

gcrab exists because the big self-hosted agents got heavy: multi-hundred-MB installs, 15–20K tokens injected per request, silent context compaction, approval prompts a model can talk its way past, and channel daemons that drop or misroute messages. gcrab is the opposite bet — a narrow-waist kernel that does less, predictably.

> **Security is the product, so it is audited in public.** gcrab has been through a
> full adversarial audit — [read the report](docs/SECURITY-AUDIT-2026-08-05.md).
> Every finding is fixed, and every one has a proof-of-concept test that failed
> before the fix and runs in CI ever since, so a regression breaks the build
> instead of shipping. `staticcheck`, `gosec`, `govulncheck`, CodeQL, and the
> race detector run on every push.
>
> An agent that executes shell commands for a language model should be able to
> show you its scars. [`SECURITY.md`](SECURITY.md) states the threat model,
> including what gcrab deliberately does **not** defend.

## Design principles

1. **Hard context budget + a spend cap that *halts*.** The context compiler enforces a token ceiling before **every** provider call — including every round inside a tool loop, where feature-rich agents let context grow without bound (trims are logged, never silent; default 8K, local-model friendly). And set `limits.daily_usd` (or `daily_tokens`) and gcrab **stops before the call that would cross it** — a brake, not a gauge. The daily total is persisted, so a restart can't reset the meter. A token/$ meter rides on every reply.
2. **Replayable event log.** Session history is *derived* from an append-only JSONL log — there is no separate mutable store to poison. Every event carries a monotonic sequence number **and a SHA-256 link to the record before it**, so the log is tamper-*evident*: editing, reordering, or deleting any entry breaks the chain and `gcrab verify` names the exact record. Sequence numbers alone can't do that — an editor renumbers freely. `gcrab replay <session>` shows exactly what happened, including every policy decision.
3. **Policy outside the tools.** Exec goes through the policy engine every time, in every mode, on every backend. The deny backstop is the union of gcrab's built-in rules and yours: config is **additive and cannot shrink it**, so "cannot be disabled" is true by construction. It covers destructive commands and all three remote-code-execution shapes — `curl … | sh`, download-then-run, and `eval "$(curl …)"` — for shells *and* interpreters (python, perl, node, …).
4. **Out-of-band approvals.** Approval is a question to the *operator*. On Telegram it is bound to the requesting chat and correlated by a **per-request nonce** you must quote back, so a stale answer, a concurrent request, or a different chat cannot satisfy it. On the terminal, buffered input is discarded before the prompt is drawn, so pasted text cannot pre-answer it. Nothing the model outputs reaches this path.
5. **Deny-by-default channels.** An empty Telegram allowlist means the bot refuses to start — not that it's open to the world. A **group** chat additionally requires `allowed_user_ids`: without it gcrab refuses the group outright, because allowlisting a group ID would otherwise make every member an operator *and* an approver. A private chat needs no sender list — the chat ID is one human.
6. **Plaintext memory with local search — isolated per conversation.** Human-editable markdown, written atomically, one file per note under `<data_dir>/memory/<namespace>/` so two projects can't cross-contaminate. The corpus is unbounded; the budget applies to *retrieval*, so each turn injects only the notes relevant to what was actually said, chosen by a BM25 search in the standard library. No database, no embeddings, no index service — the whole corpus stays greppable. Which notes entered a prompt is recorded in the event log. Symlinks in a memory directory are never read, and a turn searches at most 5,000 notes (the agent's own first, newest first, then imported ones) (`gcrab doctor` warns past that). Put it in a git repo if you want versioned memory.
7. **Workspace jail.** File tools cannot touch anything outside the workspace directory: paths are lexically contained, **no path component may be a symlink**, and opens use `O_NOFOLLOW`. The workspace is required to live outside the data directory, so even a jail failure cannot reach `config.json` or the event log.
8. **exec is constrained — and honestly labelled.** Commands run with a minimal environment (never gcrab's own API keys), in their own process group so the timeout kills the whole tree, with output bounded as it streams. The policy engine also refuses any command that *names the data directory*, so exec cannot read `config.json` or rewrite the memory that is re-injected into every prompt. This is defense-in-depth, **not** an OS sandbox: gcrab does not yet confine exec with Landlock/seccomp, and does not claim to.

## Install

Prebuilt binaries for Linux (amd64, arm64), macOS (Apple silicon) and Windows (amd64) are attached to every [GitHub release](https://github.com/gcrab/gcrab/releases), with a `SHA256SUMS` file. Download the binary for your platform and `SHA256SUMS`, then check it before running it:

```sh
sha256sum --ignore-missing -c SHA256SUMS   # macOS: shasum -a 256 --ignore-missing -c SHA256SUMS
mkdir -p ~/.local/bin && chmod +x gcrab-linux-amd64 && mv gcrab-linux-amd64 ~/.local/bin/gcrab
```

The macOS and Windows binaries are not code-signed, so Gatekeeper and SmartScreen will warn on first run. [gcrab.com](https://gcrab.com/#install) also serves an install script that downloads to disk, verifies the checksum, and refuses to install if verification fails. Or build from source, as in the Quickstart below.

## Quickstart

```sh
# build (Go 1.22+)
CGO_ENABLED=0 go build -ldflags="-s -w" -o gcrab ./cmd/gcrab
# or, for a build that physically cannot run shell commands (no os/exec linked):
CGO_ENABLED=0 go build -tags=noexec -ldflags="-s -w" -o gcrab ./cmd/gcrab

./gcrab init                                # writes ~/.gcrab/config.json (0600)
export GCRAB_ANTHROPIC_API_KEY=sk-ant-...   # or edit the config
./gcrab doctor                              # everything green?
./gcrab chat                                # talk to it
```

### Local models (Ollama, llama.cpp, vLLM, LM Studio)

Set in `~/.gcrab/config.json`:

```json
{
  "provider": "openai-compat",
  "openai_compat": { "base_url": "http://127.0.0.1:11434/v1", "model": "qwen3:8b" }
}
```

The 8K default budget is chosen so an 8B model on CPU stays usable. gcrab's per-message context is measured in tens of tokens, not tens of thousands.

### Telegram

1. Create a bot with [@BotFather](https://t.me/BotFather), get the token.
2. Get your numeric chat ID (message [@userinfobot](https://t.me/userinfobot)).
3. Config:

```json
{
  "telegram": {
    "enabled": true,
    "bot_token": "123456:ABC...",
    "allowed_chat_ids": [123456789]
  }
}
```

4. `./gcrab run` — long-polling, no webhook, no inbound port, jittered-backoff reconnect that never storms the API.

### VPS deployment (systemd user service)

```sh
mkdir -p ~/.local/bin && cp gcrab ~/.local/bin/
mkdir -p ~/.config/systemd/user && cp deploy/gcrab.service ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now gcrab
loginctl enable-linger $USER
journalctl --user -u gcrab -f
```

The unit ships hardened: `ProtectSystem=strict`, `ProtectHome=read-only` (only `~/.gcrab` writable), `MemoryMax=256M`, `NoNewPrivileges`.

## Commands

| Command | What it does |
|---|---|
| `gcrab init` | Write starter config (`~/.gcrab/config.json`, chmod 600) |
| `gcrab doctor` | Diagnose config, permissions, credentials, connectivity, memory pressure |
| `gcrab chat` | Interactive CLI session |
| `gcrab run` | Start channel daemons (Telegram) — for systemd |
| `gcrab replay <session>` | Print linear event history (messages, tool calls, policy decisions, token counts) |
| `gcrab sessions` | List sessions |
| `gcrab budget` | Show today's spend and the configured caps |
| `gcrab verify [session]` | Re-hash the event log and report any tampering (exit 1 if broken) |
| `gcrab migrate <dir>` | Import an OpenClaw or Hermes install (provider, model, system prompt, allowlists, memory) and report what did and didn't map. Secrets are never copied into `config.json`, and credential-shaped strings are redacted from imported memory, persona and history. `--history` also imports chat history and is safe to re-run (sessions already imported are skipped); `--force` backs up the config it replaces. Imported memory is written as searchable note files with nothing cut. Importing again replaces the earlier import: notes from a source file that is no longer there, and a single memory file written by an older `gcrab migrate`, are moved aside (kept on disk, no longer recalled) and reported; notes the agent wrote itself are kept. Symlinks in the source are not followed. `--dry-run`, `--from auto\|openclaw\|hermes` |
| `gcrab version` | Print the version |

## Configuration reference

```jsonc
{
  "provider": "anthropic",              // or "openai-compat"
  "anthropic": { "api_key": "", "model": "claude-sonnet-4-6", "base_url": "https://api.anthropic.com" },
  "openai_compat": { "base_url": "http://127.0.0.1:11434/v1", "api_key": "", "model": "qwen3:8b" },
  "agent": {
    "system_prompt": "You are gcrab, a concise personal agent...",
    "context_budget_tokens": 8000,      // HARD ceiling on assembled prompt
    "max_output_tokens": 1024,
    "max_tool_turns": 8,                // runaway guard
    "memory_max_bytes": 4096,           // per-turn RECALL budget; must fit a quarter of the budget
    "workspace_dir": "~/.gcrab-workspace"  // MUST be outside data_dir
  },
  "telegram": { "enabled": false, "bot_token": "", "allowed_chat_ids": [], "allowed_user_ids": [] },
  "policy": {
    "exec_mode": "ask",                 // deny | ask | allow
    "exec_timeout_seconds": 60,
    "deny_substrings": ["my-custom-rule"]   // ADDED to the built-ins, never replaces them
  },
  "limits": {
    "daily_usd": 5.00,                  // HALT before crossing $5/day (0 = off)
    "daily_tokens": 0,                  // or cap tokens/day (0 = off)
    "session_usd": 0,                   // optional per-conversation ceiling
    "show_meter": true,                 // token/$ meter on every reply
    "input_usd_per_mtok": 0,            // override price ($/M tokens); 0 = built-in estimate
    "output_usd_per_mtok": 0            // required to enforce a $ cap on an unknown model
  },
  "data_dir": "~/.gcrab"
}
```

The spend cap is **fail-closed**: a call whose estimated cost would push the day (or session) over the ceiling is refused *before* it runs, and the turn stops with a clear message. gcrab knows approximate prices for common models (Claude/GPT/GLM/Qwen/…) out of the box; for an unknown model set `input_usd_per_mtok` / `output_usd_per_mtok` to enforce a dollar cap (a token cap always works). `gcrab budget` shows today's spend.

Environment overrides: `GCRAB_CONFIG`, `GCRAB_ANTHROPIC_API_KEY` (or `ANTHROPIC_API_KEY`), `GCRAB_TELEGRAM_BOT_TOKEN`, `GCRAB_PROVIDER`.

## Tools

Exactly four. Everything else belongs to MCP (arriving in v0.5).

| Tool | Behavior |
|---|---|
| `exec` | Shell command; policy-checked every time; 8KB output cap; timeout kill |
| `read_file` | Workspace-jailed read |
| `write_file` | Workspace-jailed write |
| `remember` | Append a dated note as its own file under `memory/<namespace>/` |

## Embedding gcrab in your own program (v0, experimental)

The `harness` package runs gcrab's loop inside another Go program, with your own tools, approval channel and model. The event log, its hash chain, the context budget and the spend caps all work as they do in the CLI.

`exec` is not exported by this package: the tool set is exactly what you pass in, and the builtins additionally run under `exec_mode: "deny"`. Build the host with `-tags=noexec` and exec is not in the binary at all.

```go
agent, err := harness.New(harness.Options{
    DataDir:  "/var/lib/myapp/gcrab",
    Provider: myProvider,                     // anything with Name() and Chat()
    Tools:    harness.WorkspaceTools("/srv/ws"), // the complete allowlist
    Gate:     myGate,                          // Allow, Deny or Ask, before every call
    Approver: myApprover,                      // answers Ask; nil refuses every Ask
})
reply, err := agent.Handle(ctx, "session-1", "hello")
status, err := harness.Verify("/var/lib/myapp/gcrab", "session-1")
```

- **The tool list is an allowlist.** The model can call only the tools you pass in. An empty list means no tools at all.
- **`exec` is not exported.** A program that wants a shell writes and owns that tool itself.
- **The gate fails closed.** An unknown decision counts as Deny, and Ask with no approver is refused. Every decision goes into the event log.
- **The gate sees the call that will run.** Argument keys are normalized before the gate is consulted, so a model cannot use an alias (`file` for `path`, `cmd` for `command`) to slip a call past a gate that inspected the raw map and found nothing to object to. An exact name in your tool list always wins over gcrab's aliases, so your own tool called `run` is still your own.
- **The approver is shown the arguments**, not just the tool name: `write_file path="notes/plan.md" content="..." — your reason`.
- **A call that cannot be shown in full is refused, not asked.** If an argument is too large to display, gcrab does not put the question to your approver at all — a yes must never approve content the operator never saw. The refusal names the argument, its size and a SHA-256 prefix, so it can be checked against the event log with `gcrab replay` and run deliberately if that is what you meant.
- **Spend caps are on by default** ($5 a day, as in the CLI). Set `Limits` to change them, or `NoLimits` to turn them off.

Names may change before v1.

## Roadmap

- **Shipped (v0.1 to v0.2.0)** — kernel, event log with `gcrab verify` hash chain, context budget compiler, fail-closed spend cap ($5/day default), policy engine, CLI + Telegram, crash-safe Telegram inbound spool, per-conversation memory, local-model tool-call shim, `gcrab migrate` (OpenClaw and Hermes), versioned config schema with a downgrade path, doctor, replay.
- **v0.5 (planned)** — MCP client, WhatsApp + Discord (hardened reconnect), cron with token-frugal heartbeats, injection-aware provenance tags on tool output, deterministic session-isolated compaction.
- **v1.0 (planned)** — LTS branch, upgrade tests, reproducible builds, published threat model, prompt-injection robustness benchmark.

## What gcrab deliberately does not do

No plugin marketplace. No 20-channel matrix. No browser automation in core. No self-modifying "skills." No hidden background summarization. Boring is the feature.

## FAQ

**What is gcrab?** A small self-hosted AI agent: one Go binary that gives a language model four tools (`exec`, `read_file`, `write_file`, `remember`) behind a policy engine, a hard context budget, a spend cap, and an append-only event log.

**Which models does it work with?** Anthropic's API (`provider: "anthropic"`) or any OpenAI-compatible endpoint (`provider: "openai-compat"`), which covers Ollama, llama.cpp, vLLM and LM Studio. The 8K default context budget is sized for an 8B local model on CPU.

**Is `exec` sandboxed?** No. Commands are policy-checked in every mode, run with a minimal environment and a timeout, and cannot name the data directory, but gcrab does not yet confine them with Landlock or seccomp. [`SECURITY.md`](SECURITY.md) lists what is and isn't defended.

**Can I move from OpenClaw or Hermes?** `gcrab migrate <dir> --dry-run` shows what would be imported (provider, model, system prompt, allowlists, memory) and what wouldn't; drop `--dry-run` to write it. API keys are reported as environment-variable steps, never copied.

**Does it support MCP or plugins?** Not yet. An MCP client is planned for v0.5. There is no plugin marketplace, by design.

**What does it cost?** gcrab is free (MIT). You pay your model provider, and the spend cap (`limits.daily_usd`, $5 by default) stops gcrab before the call that would cross it.

**How do I report a bug or suggest a feature?** Bugs go in [Issues](https://github.com/gcrab/gcrab/issues), ideas and questions in [Discussions](https://github.com/gcrab/gcrab/discussions), and security problems through [private vulnerability reporting](https://github.com/gcrab/gcrab/security/advisories/new). See [`CONTRIBUTING.md`](CONTRIBUTING.md).

## License

MIT
