# Contributing to gcrab

Thanks for trying gcrab. The project is small on purpose, so the fastest way to help is a clear report.

- **Bugs:** open an [issue](https://github.com/gcrab/gcrab/issues) with `gcrab version`, your OS, the provider (`anthropic` or `openai-compat`), and the output of `gcrab doctor` with secrets removed. If you can, include the relevant lines of `gcrab replay <session>`.
- **Ideas and questions:** start a [discussion](https://github.com/gcrab/gcrab/discussions). Features that grow the core (more channels, plugins, browser automation) are usually better as MCP servers once the v0.5 MCP client lands.
- **Security problems:** use [private vulnerability reporting](https://github.com/gcrab/gcrab/security/advisories/new), never a public issue. See [`SECURITY.md`](SECURITY.md).

## Pull requests

Read [`AGENTS.md`](AGENTS.md) first; it lists the build and test commands and the rules a change must keep. In short: standard library only, `gofmt` clean, `go test -race ./...` and `go test -tags=audit ./...` green, and docs that match the code.

By contributing you agree that your contribution is licensed under the MIT license in [`LICENSE`](LICENSE).
