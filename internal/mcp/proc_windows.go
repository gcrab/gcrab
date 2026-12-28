//go:build windows && !noexec

package mcp

import "os/exec"

// setProcGroup is a no-op on Windows; a job object would be the equivalent.
func setProcGroup(cmd *exec.Cmd) {}

// killProcGroup kills the server process. Its children would need a job
// object to be killed with it.
func killProcGroup(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}
