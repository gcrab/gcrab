# gcrab

**A small, safe, replayable self-hosted AI agent.**

Single static Go binary. Zero dependencies. Runs on a 512MB VPS. Talks to you on Telegram or the terminal. Every action it takes is written to a linear, replayable event log you can read.

gcrab exists because the big self-hosted agents got heavy: multi-hundred-MB installs, 15–20K tokens injected per request, silent context compaction, approval prompts a model can talk its way past, and channel daemons that drop or misroute messages. gcrab is the opposite bet — a narrow-waist kernel that does less, predictably.

## Design principles

1. **Hard context budget.** The context compiler enforces a token ceiling *before* every provider call. Trims are logged, never silent. Default 8K — local-model friendly.
2. **Replayable event log.** Session history is *derived* from an append-only JSONL log — there is no separate mutable store to poison. `gcrab replay <session>` shows exactly what happened, including every policy decision.
3. **Policy outside the tools.** Exec goes through the policy engine every time, in every mode, on every backend. The deny backstop (destructive commands, pipe-to-shell) cannot be disabled.
4. **Out-of-band approvals.** Approval is a question to the *operator* (terminal y/n, or a reply from an allowlisted Telegram chat). Nothing the model outputs can satisfy it.
5. **Deny-by-default channels.** An empty Telegram allowlist means the bot refuses to start — not that it's open to the world.
6. **Plaintext, bounded memory.** One human-editable `MEMORY.md` with a byte cap. No database, no embeddings. Symlink it into a git repo if you want versioned memory.
7. **Workspace jail.** File tools cannot touch anything outside the workspace directory.

## Quickstart

```sh
# build (Go 1.22+)
CGO_ENABLED=0 go build -ldflags="-s -w" -o gcrab ./cmd/gcrab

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
    "memory_max_bytes": 16384,
    "workspace_dir": "~/.gcrab/workspace"
  },
  "telegram": { "enabled": false, "bot_token": "", "allowed_chat_ids": [] },
  "policy": {
    "exec_mode": "ask",                 // deny | ask | allow
    "exec_timeout_seconds": 60,
    "deny_substrings": ["rm -rf /", "mkfs", ...]   // applies in EVERY mode
  },
  "data_dir": "~/.gcrab"
}
```

Environment overrides: `GCRAB_CONFIG`, `GCRAB_ANTHROPIC_API_KEY` (or `ANTHROPIC_API_KEY`), `GCRAB_TELEGRAM_BOT_TOKEN`, `GCRAB_PROVIDER`.

## Tools (v0.1)

Exactly four. Everything else belongs to MCP (arriving in v0.5).

| Tool | Behavior |
|---|---|
| `exec` | Shell command; policy-checked every time; 8KB output cap; timeout kill |
| `read_file` | Workspace-jailed read |
| `write_file` | Workspace-jailed write |
| `remember` | Append a dated note to bounded `MEMORY.md` |

## Roadmap

- **v0.1 (this)** — kernel, event log, budget compiler, policy engine, CLI + Telegram, doctor, replay.
- **v0.5** — MCP client, WhatsApp + Discord (hardened reconnect), cron with token-frugal heartbeats, injection-aware provenance tags on tool output, deterministic session-isolated compaction, `gcrab migrate` (import OpenClaw config/memory).
- **v1.0** — LTS branch, upgrade tests, reproducible builds, published threat model, prompt-injection robustness benchmark.

## What gcrab deliberately does not do

No plugin marketplace. No 20-channel matrix. No browser automation in core. No self-modifying "skills." No hidden background summarization. Boring is the feature.

## License

MIT
