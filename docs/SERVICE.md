# `gcrab serve`: the local service mode (v0.3)

`gcrab serve` runs gcrab's loop behind a small JSON API on a Unix socket (recommended) or a loopback port, so a program in any language can send every model call through gcrab. The caller owns its tools: each request lists the tools the model may use and names a callback address, and gcrab sends each tool call there. gcrab keeps what it always keeps: the hash-chained event log, the context budget, the daily and per-request spend caps, prompt caching and model routing.

None of gcrab's own tools (exec, files, web, MCP, memory notes) is offered in this mode.

## Config

Add a `service` block to `config.json`:

```json
"service": {
  "listen": "unix:/run/gcrab/gcrab.sock",
  "socket_mode": 432,
  "routes": {
    "easy":   {"model": "claude-haiku-5-5",  "effort": "low"},
    "medium": {"model": "claude-sonnet-5-6", "effort": "medium"},
    "hard":   {"model": "claude-sonnet-5-6", "effort": "high", "fallbacks": ["claude-opus-5-6"]}
  },
  "default_route": "medium",
  "allow_models": [],
  "tool_callbacks": ["unix:/run/myapp/gcrab-tools.sock"],
  "tool_timeout_seconds": 60,
  "retain_hours": 24,
  "max_concurrent": 2,
  "max_request_bytes": 33554432
}
```

- `listen`: `unix:/path.sock`, or a loopback address such as `127.0.0.1:8787`. Anything else is refused. TCP needs `token_file` (every local process can reach a loopback port); each request then sends `Authorization: Bearer <token>`.
- `socket_mode`: permission bits for the socket (decimal in JSON; 432 is 0660).
- `routes`: named model settings. A request picks one with `route`. `fallbacks` are tried in order, once each, when the upstream call fails after its retries (overloaded, 5xx, 429, network).
- `value_routing`: see below. A request then sends `"difficulty"` instead of `"route"`.
- `allow_models`: models a request may name directly with `model`. Route models and the configured model are always allowed.
- `tool_callbacks`: the complete list of places a request may ask gcrab to send tool calls: `unix:/abs/path.sock` or `http://127.0.0.1:port/path` (or `[::1]`). Redirects are never followed.
- `retain_hours`: every 10 minutes, sessions whose log was last written longer ago are deleted (log and memory). 0 keeps them until deleted.
- The daily and session caps are `limits` as for every gcrab mode. Context budget and output limits come from `agent`.

## Value routing by difficulty

```json
"value_routing": {
  "thresholds": {"easy": 0.60, "medium": 0.75, "hard": 0.90},
  "models": [
    {"model": "claude-haiku-5-5",  "score": 61, "effort": "low"},
    {"model": "claude-sonnet-5-6", "score": 82},
    {"model": "claude-opus-5-6",   "score": 90},
    {"model": "claude-fable-5-2",  "score": 100}
  ],
  "scores_file": "",
  "max_step_ups": 2
}
```

For a request with `"difficulty": "medium"`, gcrab takes the best score among the models, keeps the models scoring at least 75% of it, and picks the cheapest of those (prices from gcrab's table, or `input_usd_per_mtok` / `output_usd_per_mtok` on the entry; ranked by three parts input to one part output, since a tool loop mostly resends context). If that call fails upstream, is refused, or fails its JSON schema, it steps up to the next higher-scoring models, next-best first, up to `max_step_ups`. Every attempt is billed and counted in the reply's `usage` and in the ledger.

Scores are on any scale (a leaderboard score works). `scores_file` holds `{"models": [...]}` in the same shape and replaces `models`; it is re-read when it changes, so a job can refresh scores without a restart, and a file that stops parsing keeps the last good list. The caller decides the label; gcrab only maps labels to models.

## Where data stays

- The event log (`data_dir/sessions/*.jsonl`) and memory are files on the machine running gcrab. gcrab sends nothing anywhere except the model call itself and the tool callback you configured.
- Pictures go to the model only; the log keeps their count, types and SHA-256 digests.
- The log does hold the words of each turn. Keep it no longer than the calling program keeps its own: set `retain_hours`, call `POST /v1/prune` with the caller's own age, and `DELETE /v1/sessions/{id}` when the caller deletes a person.
- For a spend backstop, set `limits.daily_usd` just above the calling program's own daily budget, and send `max_usd` per request from what the caller has left.

## Endpoints

All bodies are JSON, and unknown fields are refused (a misspelt limit is an error, not a silent default).

### `POST /v1/turn`: one turn of a stored conversation, with tools

```json
{
  "session": "user-1:builder",
  "text": "make the robot jump",
  "images": [{"media_type": "image/png", "data": "<base64>"}],
  "system": "optional: replaces the configured system prompt for this turn",
  "route": "hard",
  "difficulty": "",
  "model": "", "effort": "", "thinking": "",
  "json_schema": null,
  "no_cache": false,
  "stream": false,
  "max_output_tokens": 0, "max_tool_turns": 0, "max_usd": 0.05, "max_tokens": 0,
  "tools": [{"name": "save_project", "description": "Save the project", "input_schema": {"type": "object"}}],
  "tool_callback": "unix:/run/myapp/gcrab-tools.sock"
}
```

gcrab stores the conversation per `session` (user and assistant text only). Pictures go to the model with that turn only; the event log keeps their count, types and SHA-256 digests, never the bytes.

When the model calls a tool, gcrab POSTs to the callback:

```json
{"session": "user-1:builder", "tool": "save_project", "input": {"title": "robot"}}
```

and expects `{"content": "text for the model", "is_error": false}` within `tool_timeout_seconds`. An optional `"meta"` object is kept in the event log, nested under `tool_meta`. The caller does its own checks in the callback: a call it refuses is answered with `is_error: true`.

A tool call does not run when the reply stopped with `refusal`, `schema_enforcement_failed` or `max_tokens`.

### `POST /v1/complete`: one call, the caller sends the conversation

```json
{"session": "user-1:story", "system": "…", "route": "easy",
 "messages": [{"role": "user", "text": "…", "images": []}, {"role": "assistant", "text": "…"}, {"role": "user", "text": "…"}]}
```

No tools and no stored history; the call is still capped, priced and logged (as a provider request and response). The last message must be the user's.

### Replies

```json
{"text": "…", "usage": {"calls": 2, "input_tokens": 1230, "output_tokens": 45,
  "cache_read_tokens": 0, "cache_write_tokens": 3000, "usd": 0.0104,
  "models": ["claude-sonnet-5-6"], "stop_reason": "end_turn", "stopped": ""}}
```

`stopped` says why the turn ended early (a cap, a refusal); the text then ends with a `[stopped: …]` line. An upstream failure is HTTP 502 with `{"error": "…"}`; a bad request is 400.

With `"stream": true` the reply is NDJSON: `{"type":"text","text":"…"}` lines as the text arrives, then one `{"type":"done", …}` line shaped like the reply above, or `{"type":"error","error":"…"}`.

### Other endpoints

- `DELETE /v1/sessions/{id}`: erases the session's log and memory (waits for a running turn in it). Today's spend stays counted.
- `POST /v1/prune` with `{"older_than_hours": 24}`: erases every session last written longer ago. Answers `{"deleted": [...]}`.
- `GET /v1/spend`: today's tokens and dollars, and the daily caps.
- `GET /v1/health`: `{"ok": true, "version": "…"}`.

## What gcrab does with each call (Anthropic)

- Prompt caching is on: a breakpoint on the system prompt (which also covers the tools) and on the last message, so a tool loop and a follow-up turn read their prefix from the cache. Cache reads are priced at a tenth of input, writes at 1.25 times.
- Reasoning blocks from the model are sent back unchanged within a tool loop. If the API refuses one (the history was trimmed to fit the budget), gcrab retries once without them.
- `effort` and `json_schema` go in `output_config`; `thinking: "adaptive"` sends adaptive thinking. Leave both empty to use the model's defaults.
- Transient failures are retried 4 times with backoff, honouring `Retry-After`, before a fallback model is tried.

The OpenAI-compatible backend ignores caching, pictures, effort, thinking and JSON schema.

## Running it

`deploy/gcrab-serve.service` is a hardened systemd unit for this mode. It is not installed or enabled by anything: copy it, set the paths, and enable it yourself.
