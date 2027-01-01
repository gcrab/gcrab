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
| `gcrab mcp list` | Start each configured MCP server and list its tools: which are offered, which are not and why, the fingerprint to pin, and what the offered tools cost in tokens. `gcrab mcp show <server>` also prints what the model is told about each offered tool |
| `gcrab migrate <dir>` | Import an OpenClaw or Hermes install (provider, model, system prompt, allowlists, memory) and report what did and didn't map. Secrets are never copied into `config.json`, and credential-shaped strings are redacted from imported memory, persona and history. `--history` also imports chat history and is safe to re-run (sessions already imported are skipped); `--force` backs up the config it replaces. Imported memory is written as searchable note files with nothing cut. Importing again replaces the earlier import: notes from a source file that is no longer there, and a single memory file written by an older `gcrab migrate`, are moved aside (kept on disk, no longer recalled) and reported; notes the agent wrote itself are kept. Symlinks in the source are not followed. `--dry-run`, `--from auto\|openclaw\|hermes` |
| `gcrab serve` | Run the local service mode: gcrab's loop behind a JSON API on a Unix socket or loopback port, for programs in any language. See [docs/SERVICE.md](docs/SERVICE.md) |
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
    "memory_mode": "allow",             // allow | ask | deny, for the remember tool
    "web_mode": "deny",                 // deny | ask | allow, for web_search and web_fetch
    "mcp_mode": "deny",                 // deny | ask | allow, for tools from MCP servers
    "exec_timeout_seconds": 60,
    "deny_substrings": ["my-custom-rule"]   // ADDED to the built-ins, never replaces them
  },
  "web": {                              // used only when policy.web_mode is ask or allow
    "search": {
      "provider": "",                   // "" (no search) | "brave" | "searxng"
      "api_key": "",                    // brave only; or GCRAB_BRAVE_API_KEY
      "base_url": "",                   // required for searxng
      "daily_searches": 30,             // HALT before exceeding (0 = no count cap)
      "usd_per_1k": 0                   // price counted toward daily_usd; 0 = provider's list price
    },
    "allow_hosts": [],                  // non-empty = the ONLY hosts web_fetch may read
    "deny_hosts": [],                   // never fetched; wins over allow_hosts
    "timeout_seconds": 20
  },
  "mcp": {                              // used only when policy.mcp_mode is ask or allow
    "servers": {
      "browser": {                      // name: lowercase letters, digits, hyphens
        "command": "npx",               // a name on PATH or an absolute path; run directly, never through a shell
        "args": ["@playwright/mcp@0.0.88", "--headless", "--isolated"],
        "env": {},                      // added to a minimal environment; gcrab's own is not passed on
        "tools": [],                    // ALLOWLIST: only these tools exist for the model. Empty = none
        "pin": "",                      // fingerprint from `gcrab mcp list`; a mismatch offers nothing
        "allow_after_untrusted": false, // true = in allow mode, keep running unasked after third-party content
        "timeout_seconds": 60,          // per call; a server that misses it is stopped and restarted
        "start_timeout_seconds": 30
      }
    }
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

Environment overrides: `GCRAB_CONFIG`, `GCRAB_ANTHROPIC_API_KEY` (or `ANTHROPIC_API_KEY`), `GCRAB_TELEGRAM_BOT_TOKEN`, `GCRAB_PROVIDER`, `GCRAB_BRAVE_API_KEY` (or `BRAVE_API_KEY` when `web.search.provider` is `brave`).

## Tools

Four core tools, always present, plus two web tools and tools from MCP servers, which are **off until you turn them on**.

| Tool | Behavior |
|---|---|
| `exec` | Shell command; policy-checked every time; 8KB output cap; timeout kill |
| `read_file` | Workspace-jailed read |
| `write_file` | Workspace-jailed write |
| `remember` | Append a dated note as its own file under `memory/<namespace>/` |
| `web_search` | Search the web through Brave Search or your own SearXNG. Off by default (`policy.web_mode`); daily cap |
| `web_fetch` | Read a public web page as text. Off by default; public internet only; about 7KB per call, with an offset to read on |
| `mcp__<server>__<tool>` | A tool from an MCP server you configured and allowlisted, such as a real browser. Off by default (`policy.mcp_mode`) |
| `mcp_read_more` | Read further into an MCP tool result that was too long to show at once. Offered with the MCP tools |

### Web tools

`web_search` and `web_fetch` are not offered to the model at all unless you set `policy.web_mode` to `ask` or `allow`. They are plain HTTP in the same static binary: no browser, no second process, nothing to install. They do not run JavaScript, log in, click or fill in forms; a real browser is a job for an MCP server once the MCP client lands.

```jsonc
{
  "policy": { "web_mode": "ask", "memory_mode": "ask" },
  "web": {
    "search": { "provider": "brave", "daily_searches": 30 },
    "allow_hosts": []          // empty = any public host; list hosts to hold the agent to them
  }
}
```

```sh
export GCRAB_BRAVE_API_KEY=...    # or web.search.api_key in the config
gcrab doctor                      # shows what is on, and warns about risky combinations
```

What turning them on does and does not change:

- **The gate is the one exec uses.** `deny` (default), `ask` or `allow`, decided before the call and logged every time. In `ask` you are shown the exact query or the exact URL, in full. A URL too long to show in full is refused, not asked about.
- **`web_fetch` only reaches the public internet.** http and https on ports 80 and 443. The address is checked when the connection is made, on the IP actually being dialed, so a hostname that resolves to a private address, a redirect to one, and a DNS answer that changes after the check are all refused. Loopback, private and CGNAT ranges, link-local (cloud metadata) and the IPv6 forms that wrap an IPv4 address are blocked. Proxy settings from the environment are ignored.
- **Host rules.** `web.deny_hosts` are never fetched. A non-empty `web.allow_hosts` is the complete list of hosts that may be. Both cover subdomains and apply to every redirect hop.
- **What comes back is marked as untrusted.** Page text is reduced to plain text with scripts, comments, navigation menus and elements hidden from a human visitor removed (best effort: text hidden by a stylesheet class cannot be seen), invisible Unicode stripped, and wrapped in a frame whose boundary is random per call, so a page cannot close the frame and speak outside it. This makes a prompt injection less likely to work. It does not make it impossible.
- **The taint rule is the containment.** Once web content has entered a turn, `exec` and `remember` need your approval for the rest of that turn even if their mode is `allow`, and are refused if there is nobody to ask. The approval prompt says that is why it is asking. The rule lasts for one user message; it does not follow text the agent later writes to a file or repeats in its own reply, so with web on, keep `exec_mode: "ask"` and set `memory_mode: "ask"`.
- **A fetch can also send.** The URL is whatever the model writes, so in `web_mode: "allow"` with no `allow_hosts`, a model that has been talked round by a page can put text from the conversation, memory or workspace into a URL. gcrab's own API keys are never in the model's context. If that trade is not acceptable, use `ask` or list the hosts.
- **In `ask`, you approve the URL the model wrote.** If that URL redirects, the redirect is followed (up to 5 hops) under the same address and host rules without asking again. The page comes back labelled with the final URL.
- **Search has a brake.** `web.search.daily_searches` (default 30, counted per gcrab instance) halts before the search that would exceed it, and each search's price (`web.search.usd_per_1k`; Brave's list price of $5 per 1,000 is built in) counts toward `limits.daily_usd`. `gcrab budget` shows today's count. The counter lives in each instance's data directory, so instances that share one API key each count separately: divide the quota between them. A self-hosted SearXNG (`"provider": "searxng", "base_url": "http://127.0.0.1:8888"`, with JSON output enabled in its settings) costs nothing per search and needs no key.

### Tools from MCP servers (a real browser, and others)

`web_fetch` reads a page; it does not click, type, log in or run JavaScript. For that, and for anything else gcrab does not do itself, gcrab can start an [MCP](https://modelcontextprotocol.io) server (a separate program that offers tools over its stdin and stdout) and let the agent call the tools you pick. A browser is the first use: [Playwright MCP](https://github.com/microsoft/playwright-mcp) drives a real Chromium.

gcrab does not install anything. Install the server yourself, as the user gcrab runs as, then:

```jsonc
{
  "policy": { "mcp_mode": "ask", "memory_mode": "ask" },
  "mcp": {
    "servers": {
      "browser": {
        "command": "npx",
        "args": ["@playwright/mcp@0.0.88", "--headless", "--isolated"],
        "tools": ["browser_navigate", "browser_snapshot", "browser_click", "browser_type", "browser_press_key", "browser_wait_for"]
      }
    }
  }
}
```

```sh
gcrab mcp list            # starts the server and shows every tool it has, offered or not
gcrab mcp show browser    # what the model will be told about each offered tool
gcrab doctor              # warns about risky combinations
```

What turning this on does and does not change:

- **Nothing runs until two things are true.** A server is started only when `policy.mcp_mode` is `ask` or `allow`, and a tool exists for the model only if it is in that server's `tools` list. Playwright MCP also has `browser_evaluate`, `browser_run_code_unsafe` and `browser_file_upload`; unless you list them they are not offered, and a call that guesses their names is refused by gcrab without reaching the server. An empty list offers nothing.
- **The gate is the one exec uses.** In `ask` you approve each call and are shown the server, the tool and the arguments in full. The values you are shown are the values sent: invisible characters are removed from the arguments first, and a call too long to show in full is refused, not asked about. Every call is logged with its server, tool and arguments.
- **Tool descriptions are third-party text, so they are pinned.** A tool's name, description and schema are sent to the model with every request, outside any frame, which makes them the place a compromised or updated server could leave instructions. gcrab removes invisible characters, leaves out any tool whose description or schema is over its size limits or is not a shape model providers accept, and fingerprints what remains. Put the fingerprint from `gcrab mcp list` in `pin` and a server whose definitions change is not offered at all until you have looked. Pinned or not, a server restarted mid-run must come back with the definitions it started with, or it stays down until gcrab is restarted. A server's free-text "instructions" are never passed to the model. Name a version in `args`; `@latest` runs whatever was published this morning.
- **Results are untrusted, like web pages.** Everything a server returns, errors included, is wrapped in the same random-boundary frame and taints the turn: `exec` and `remember` then need your approval for the rest of that turn whatever their mode. gcrab passes on text only; images and other content are counted and left out.
- **In `allow`, third-party content still puts a person back in the loop.** With `mcp_mode: "allow"`, calls run unasked until third-party content (a web page, a search result, an MCP result) enters the turn. After that they are held to `ask`, and refused if nobody can be asked. A browser cannot work that way, since every page it reads is third-party content, so a server can be marked `"allow_after_untrusted": true`. Understand what that buys: a page can then steer that server's tools with nobody asked. Do it only for a server you have boxed in (for the browser: `--isolated` so there are no logged-in profiles, and `--allowed-origins` if it only needs a few sites), and keep other servers unmarked.
- **A server is a program you chose to trust.** It runs as the gcrab user with a minimal environment (gcrab's API keys and bot token are not passed on; add what it needs under `env`), in its own process group, and is killed when gcrab stops or when a call times out. Its working directory is its own, `<data_dir>/mcp/<name>`, and never the agent workspace: the agent can write anything into the workspace without asking, and a launcher such as `npx` runs what it finds in its working directory. A tool that saves a file by relative path (Playwright's snapshot tool takes a filename) writes there too, out of `read_file`'s reach. It is not sandboxed by gcrab: it can read what the gcrab user can read and reach whatever network that user can. gcrab's address guard for `web_fetch` does not apply to a browser. The gate decides whether a call is made, not what the server does with it.
- **It costs context.** Tool definitions ride along on every request. Six browser tools are roughly 950 tokens; all 25 of Playwright MCP 0.0.88's are about 4,700, more than half of the default 8,000-token budget. `gcrab mcp list` prints the cost; allowlist what the agent needs, or raise `agent.context_budget_tokens`.
- **Long results are paged.** A page snapshot is often tens of kilobytes. gcrab shows about 7KB and keeps the rest (the last 8 long results, up to 256KB each, in memory) for `mcp_read_more`, which re-reads the kept text and does not call the tool again.
- A build made with `-tags=noexec` cannot start a process, so it cannot run MCP servers. `gcrab doctor` says so.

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

Per-turn options (`agent.Turn`) add named model routes, value routing by difficulty (`Options.ValueRouting`), effort, pictures, JSON output, streaming, a per-turn system prompt and tool list, and per-turn token and dollar caps. `agent.Complete` makes one capped, logged call with no tools. `agent.DeleteSession` and `agent.Prune` erase a session's log and memory.

Names may change before v1.

## Service mode (v0.3)

`gcrab serve` puts the same loop behind a small JSON API on a Unix socket (or a loopback port with a token), so a program in Python or anything else can send every model call through gcrab. The caller lists its tools per request and gcrab sends each tool call to a callback address the operator allowed. Prompt caching, streaming, pictures, model routing with fallbacks, value routing by difficulty, per-request caps and session deletion are all there. None of gcrab's own tools is offered in this mode. The API and config are in [docs/SERVICE.md](docs/SERVICE.md); `deploy/gcrab-serve.service` is a hardened example unit.

## Roadmap

- **Shipped (v0.1 to v0.2.0)** — kernel, event log with `gcrab verify` hash chain, context budget compiler, fail-closed spend cap ($5/day default), policy engine, CLI + Telegram, crash-safe Telegram inbound spool, per-conversation memory, local-model tool-call shim, `gcrab migrate` (OpenClaw and Hermes), versioned config schema with a downgrade path, doctor, replay.
- **v0.3.0** — `gcrab serve` (local service mode), the `harness` embedding package, prompt caching, streaming, pictures, effort and JSON output on the Anthropic backend, named model routes with fallbacks, value routing by difficulty (the cheapest model scoring at least a set share of the best, stepping up on failure or refusal), per-turn caps, session delete and retention, current model prices with cache pricing. Also first released here: `web_search` and `web_fetch`, off by default, with untrusted-content framing and the taint rule, and an MCP client (stdio servers, tools only), off by default, with a per-server tool allowlist and pinned tool definitions.
- **v0.5 (planned)** — MCP over HTTP, WhatsApp + Discord (hardened reconnect), cron with token-frugal heartbeats, injection-aware provenance tags on tool output, deterministic session-isolated compaction.
- **v1.0 (planned)** — LTS branch, upgrade tests, reproducible builds, published threat model, prompt-injection robustness benchmark.

## What gcrab deliberately does not do

No plugin marketplace. No 20-channel matrix. No browser automation in core (`web_fetch` reads a page as text; a real browser is an MCP server you install and allowlist yourself). No self-modifying "skills." No hidden background summarization. Boring is the feature.

## FAQ

**What is gcrab?** A small self-hosted AI agent: one Go binary that gives a language model four tools (`exec`, `read_file`, `write_file`, `remember`), plus web search, page reading and tools from MCP servers if you turn them on, behind a policy engine, a hard context budget, a spend cap, and an append-only event log.

**Can it search the web or read a page?** Yes, if you turn it on: `policy.web_mode` is `deny` by default. `web_search` uses Brave Search (API key) or your own SearXNG; `web_fetch` reads a public page as text. Neither runs JavaScript or drives a browser. See [Web tools](#web-tools) for what is and is not contained.

**Can it use a real browser (click, type, log in)?** Through an MCP server such as Playwright MCP, which you install and gcrab starts. It is off by default, only the tools you list are offered, and in `ask` mode you approve every click. See [Tools from MCP servers](#tools-from-mcp-servers-a-real-browser-and-others).

**Which models does it work with?** Anthropic's API (`provider: "anthropic"`) or any OpenAI-compatible endpoint (`provider: "openai-compat"`), which covers Ollama, llama.cpp, vLLM and LM Studio. The 8K default context budget is sized for an 8B local model on CPU.

**Is `exec` sandboxed?** No. Commands are policy-checked in every mode, run with a minimal environment and a timeout, and cannot name the data directory, but gcrab does not yet confine them with Landlock or seccomp. [`SECURITY.md`](SECURITY.md) lists what is and isn't defended.

**Can I move from OpenClaw or Hermes?** `gcrab migrate <dir> --dry-run` shows what would be imported (provider, model, system prompt, allowlists, memory) and what wouldn't; drop `--dry-run` to write it. API keys are reported as environment-variable steps, never copied.

**Does it support MCP or plugins?** MCP, yes: local (stdio) servers and their tools, off by default and allowlisted per tool. Not MCP prompts, resources, sampling or remote (HTTP) servers. There is no plugin marketplace, by design.

**What does it cost?** gcrab is free (MIT). You pay your model provider, and the spend cap (`limits.daily_usd`, $5 by default) stops gcrab before the call that would cross it.

**How do I report a bug or suggest a feature?** Bugs go in [Issues](https://github.com/gcrab/gcrab/issues), ideas and questions in [Discussions](https://github.com/gcrab/gcrab/discussions), and security problems through [private vulnerability reporting](https://github.com/gcrab/gcrab/security/advisories/new). See [`CONTRIBUTING.md`](CONTRIBUTING.md).

## License

MIT
