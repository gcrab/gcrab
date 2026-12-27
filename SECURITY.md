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

Keep `exec_mode: "ask"` unless you have a sandbox around gcrab itself. Set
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
