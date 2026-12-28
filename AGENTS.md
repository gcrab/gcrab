# Notes for coding agents

gcrab is a single Go module (`github.com/gcrab/gcrab`) that builds one static binary. Security is the product, so changes are judged first on whether they keep its guarantees.

## Build and test

```sh
make build                      # CGO_ENABLED=0 static binary ./gcrab
make test                       # go vet ./... && go test ./...
go test -race ./...             # what CI runs
go test -tags=audit ./...       # the security regression suite: each test reproduces a past vulnerability
gofmt -l ./cmd ./internal       # must print nothing
```

CI (`.github/workflows/ci.yml`) runs all of the above on Go 1.22 and current stable, plus `make release` for every target, staticcheck, gosec, govulncheck and CodeQL.

## Layout

- `cmd/gcrab` — CLI entry point and subcommands
- `internal/kernel` — the agent loop
- `internal/policy` — exec policy engine and deny backstop
- `internal/eventlog` — append-only, hash-chained JSONL log (`replay`, `verify`)
- `internal/ctxbudget`, `internal/budget` — context budget and spend caps
- `internal/tools` — the tools (four core, two web) and the taint rule; `internal/channel` — Telegram and terminal
- `internal/web` — fetch, search, HTML-to-text, the connect-time address guard and untrusted-content framing
- `internal/config`, `internal/migrate`, `internal/memory`, `internal/provider`, `internal/doctor`
- `docs/` — config schema, security audit; `deploy/gcrab.service` — hardened systemd unit

## Rules a change must keep

- No third-party dependencies. Use the standard library.
- Never shrink the deny backstop: operator config is additive to the built-in rules.
- Nothing the model outputs may reach the approval path.
- File tools stay jailed to the workspace; exec must not be able to name the data directory.
- Web tools stay off by default. A model-chosen URL reaches the public internet only, checked at connect time. Anything a third party wrote is returned with `Result.Untrusted` set and inside `web.Frame`; an error after a request has left carries only wording gcrab wrote (`web.Error.Public`), with the underlying detail kept for the event log.
- Every action is logged before or as it happens; a failed log write aborts the turn.
- A security fix comes with a test under the `audit` build tag that fails before the fix.
- Docs must match the code. Don't describe a feature as shipped until it is.
