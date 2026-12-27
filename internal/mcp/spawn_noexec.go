//go:build noexec

package mcp

import "errors"

// CanSpawn reports whether this build can start a server process. This build
// was made with -tags=noexec: os/exec is not linked, so it cannot.
const CanSpawn = false

// Spawn always fails in a -tags=noexec build. An MCP stdio server is a
// subprocess, and a binary built to be unable to start one stays unable.
func Spawn(Spec) (Conn, error) {
	return nil, errors.New("this build was compiled without exec support (-tags=noexec); MCP servers cannot be started")
}
