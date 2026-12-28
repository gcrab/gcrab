# Security Policy

gcrab is an agent that runs shell commands on your machine on behalf of a
language model. Its security properties are the product, so they are stated
precisely here — including what they do **not** cover.

## Reporting a vulnerability

Use [private vulnerability reporting](https://github.com/gcrab/gcrab/security/advisories/new)
on this repository. Please do not open a public issue for an exploitable
finding.

Include the version (`gcrab version`), your `exec_mode`, and ideally a failing
test — the repo already has a suite for exactly this (see below).

Expect an initial response within 7 days.

## Threat model

**The model is assumed hostile.** Tool results — web pages, file contents,
command output — are fed back into the prompt, so anything the model emits may
be attacker-controlled. Every boundary below is designed on that assumption.

What gcrab defends:

| Boundary | Guarantee |
|---|---|
| Approvals | Out-of-band. Telegram approvals are bound to the requesting chat and correlated by a per-request nonce; terminal approvals discard buffered input first. Nothing the model outputs can satisfy one. |
| exec | Policy-checked in every mode. The destructive-command and remote-code-execution backstop is the union of built-ins and operator rules — config is additive and cannot shrink it. |
| exec environment | Minimal env; gcrab's own API keys are never inherited by a child process. |
| exec lifetime | Own process group, SIGKILLed on timeout and after exit; output bounded as it streams. |
| exec, at link time | `-tags=noexec` leaves exec out of the binary: `os/exec` is not linked, the tool is not advertised to the model, and a call to it is refused before any policy check. |
| File tools | Jailed to the workspace: lexical containment, no symlink components, `O_NOFOLLOW`. The workspace must be disjoint from the data directory. |
| Channels | Deny-by-default allowlist; an empty allowlist refuses to start. `allowed_user_ids` gates individuals inside a group. |
| Memory | Interpolated into the system prompt with its `<memory>` delimiters escaped, so a note cannot close the block and become prompt. Writes are subject to `memory_mode`. |
| Web tools | Off unless `policy.web_mode` is `ask` or `allow`; in `deny` they are not offered to the model. Every call is gated and logged with its query or URL; in `ask` the operator sees that query or URL in full, and one too long to show is refused. |
| web_fetch reach | Public internet only: http/https, ports 80 and 443, no credentials in the URL, ASCII only. The address is checked at connect time on the IP being dialed, on every redirect hop, so private, loopback, link-local (cloud metadata), CGNAT and IPv4-in-IPv6 addresses are refused however they were reached, DNS rebinding included. Environment proxies are ignored. `web.deny_hosts` and `web.allow_hosts` apply to every hop. Responses are bounded as they are read. |
| Untrusted content | Web results reach the model as plain text inside a frame with a per-call random boundary; scripts, comments, attribute-hidden elements and invisible Unicode (zero-width, bidi, TAG block) are removed on a best-effort basis (see below). Error text shown to the model after a request is gcrab's own wording, never the server's. Once such a result enters a turn, `exec` and `remember` are held to `ask` for the rest of that turn regardless of mode, and refused when there is no approver. |
| Search spend | `web.search.daily_searches` and the search price counted into `limits.daily_usd` are checked before the request; the count is persisted and survives a restart. The search API key is sent only to the configured endpoint and never follows a redirect. |
| MCP servers | Off unless `policy.mcp_mode` is `ask` or `allow`; in `deny` the agent starts no server (the operator's own `gcrab mcp list` starts them in any mode, to show what they offer). Only tools named in a server's `tools` allowlist are offered, and a call to any other name is refused by gcrab without reaching the server. Every call is gated and logged with its server, tool and arguments; in `ask` the operator sees those arguments in full, with the values that are sent (invisible characters are removed first, from both), and a call too long to show is refused. |
| MCP tool definitions | Names, descriptions and schemas reach the model unframed, so they are cleaned of invisible Unicode, size-bounded (a tool over a limit, or with a schema model providers would reject, is left out, not cut) and fingerprinted. With `pin` set, a server whose offered definitions differ is not offered at all. Pinned or not, a server restarted mid-run must return the definitions it started with or it stays down. The tool list is read once at start; a server's `tools/list_changed` and its free-text `instructions` are ignored. |
| MCP results | Bounded as read (one message, one result). Returned as text inside the same random-boundary frame as web content, marked untrusted, errors included; a failed call reaches the model in gcrab's wording, with the server's text kept for the event log. An untrusted result holds `exec` and `remember` to `ask` for the rest of the turn, and holds further MCP calls to `ask` too unless their server is marked `allow_after_untrusted`. |
| MCP server process | Started directly (no shell) from operator config only: a program on PATH or an absolute path, never a relative one. It runs with a minimal environment that never includes gcrab's own API keys or bot token, in a directory of its own under the data directory and never in the model-writable workspace, in its own process group (on Windows only the server process itself is killed, not its children); killed on shutdown and when a call times out; consecutive restarts are bounded. Start-up and every write to the server are bounded by timeouts, and the requests a server makes of gcrab are bounded in size and number. gcrab declares no client capabilities: a server's request to sample the model, read roots or prompt the user is answered "method not found". Not available in a `-tags=noexec` build. |
| Event log | Append-only and sequence-numbered; each record carries the SHA-256 of the one before it, so `gcrab verify` detects edits, reordering and deletions within the log, and gaps are reported at replay. Write failures abort the turn rather than continuing unlogged. |
| Secrets | Config enforced at mode 0600 on load; the Telegram bot token is redacted from every logged error. |

What gcrab does **not** defend:

- **`exec` is not sandboxed.** A command approved by the operator can read
  anything the gcrab user can read. `cmd.Dir` is the workspace, but that is a
  working directory, not a jail. The boundary is `exec_mode` + the backstop +
  your approval. Container and SSH backends are planned for v0.5.
- **The event log is not tamper-evident against an attacker who already has
  filesystem access.** Records *are* hash-chained: each carries the SHA-256 of
  the previous line and `gcrab verify` names the first record where the chain
  breaks. But the chain is unkeyed and lives in the same file it protects, so
  anyone who can rewrite that file can recompute it. It catches accidental
  corruption, truncation, reordering and careless edits — not a motivated
  attacker with write access. A log written before chaining, or one whose
  `prev` fields have all been stripped, is reported as `unchained` rather than
  tampered. Signing, or anchoring the chain outside the data directory, is a
  v1.0 item.
- **Web content can still mislead the model.** Framing and stripping hidden
  text lower the odds that a page's instructions are followed; they do not
  remove them, and text hidden by a stylesheet class or an image is not
  detected. What gcrab guarantees is narrower: in a turn that has read the web,
  a command or a memory write does not happen without the operator. That
  guarantee is per user message. It does not follow content the agent copies
  into the workspace with `write_file`, or repeats in its own reply, into a
  later turn. With web on, run `exec_mode: "ask"` and `memory_mode: "ask"`;
  `gcrab doctor` warns when you do not.
- **`web_fetch` is an outbound channel.** A URL carries whatever the model
  puts in it. In `web_mode: "allow"` with no `web.allow_hosts`, a model that a
  page has talked round can send text from the conversation, memory or
  workspace to a server of the page's choosing, up to the 1,024-byte URL
  limit per request. gcrab's API keys and config are not in the model's
  context and cannot leave this way. Use `ask`, or an allowlist, where that
  matters. In `ask` mode a redirect from the approved URL is followed without
  a second question.
- **An MCP server is not sandboxed by gcrab.** It is a program the operator
  installed, running as the gcrab user: it can read what that user can read
  and reach whatever network that user can. gcrab's public-internet guard
  covers `web_fetch` only; a browser server can open internal addresses unless
  the server itself is told not to (for Playwright MCP, `--allowed-origins`).
  gcrab decides whether a call is made and what the model is shown of the
  answer. It does not, and cannot, vouch for what the server does. Tool
  descriptions are pinned against change, not vetted for content: read them
  (`gcrab mcp show`) before you allowlist.
- **`allow_after_untrusted` trades the taint rule for usability.** A server
  marked that way, in `mcp_mode: "allow"`, keeps acting after it has read
  third-party content. For a browser that means a page can drive the browser:
  navigate, click, type, and carry text from the conversation out in a URL or
  a form. Keep such a server isolated (no logged-in profiles) and prefer
  `mcp_mode: "ask"` wherever an approver is available.
- **gcrab is single-operator.** It is not a multi-tenant boundary. Run one
  instance per trust domain.
- **Token counts are estimates**, biased high deliberately. The budget is a
  safety ceiling, not billing-grade accounting.

## Hardening recommendations

Use the shipped systemd unit (`deploy/gcrab.service`), and consider adding:

```ini
PrivateDevices=true
ProtectKernelTunables=true
ProtectControlGroups=true
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX
SystemCallFilter=@system-service
```

Where the agent has no legitimate need to run commands, build with
`-tags=noexec`. That is a stronger guarantee than `exec_mode: "deny"` and a
different kind: `exec_mode` is a runtime setting, so it holds only as long as
the policy engine is consulted and the config on disk is what you think it is,
while a binary without `os/exec` linked cannot spawn a process however it is
configured or talked to. `gcrab doctor` prints which of the two is in force.
The file tools, memory and channels are unaffected.

Keep `exec_mode: "ask"` unless you have a sandbox around gcrab itself. If you
turn the web tools on, also set `memory_mode: "ask"`, and give `web.allow_hosts`
a list if the agent only needs a few sites. If you add MCP servers: use
`mcp_mode: "ask"`, list only the tools the agent needs, name a version of the
server rather than `@latest`, and set `pin` once you have read what
`gcrab mcp show` prints. Set
`allowed_user_ids` if the bot is in any group chat.

Consider `memory_mode: "ask"`. Memory is the model's only durable write
channel: a note is re-injected into the system prompt of any later turn in its
namespace whose text the note is relevant to, so a write made under a prompt
injection outlives the content that caused it. Retrieval narrows *which* turns
re-inject a given note; it does not bound how long one survives, and nothing is
evicted to make room, so a planted note persists until a human deletes the
file. Each turn's event log records which note files were injected
(`memory_notes`), which is where to start when an agent behaves oddly. The default is `"allow"`, which is what gcrab did before the
mode existed — an unattended bot with `memory_mode: "ask"` and nobody on the
channel cannot remember anything at all, so raising it is a deliberate
operator choice. If the agent reads untrusted input (fetched pages, files it
did not write, command output), set it.

## Security regression suite

Every vulnerability found in the 2026-08 audit has a proof-of-concept test that
failed before the fix and passes after:

```sh
go test -tags=audit ./...   # exploit suite
go test -race ./...         # full suite incl. concurrency
```

The audit report, including the exploits and their fixes, is public at
[`docs/SECURITY-AUDIT-2026-08-05.md`](docs/SECURITY-AUDIT-2026-08-05.md). CI
runs both suites plus `staticcheck`, `gosec`, `govulncheck`, and CodeQL on
every push.
