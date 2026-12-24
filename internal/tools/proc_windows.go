//go:build windows && !noexec

package tools

import "os/exec"

// setProcGroup is a no-op on Windows; job objects would be the equivalent.
func setProcGroup(cmd *exec.Cmd) {}

// killProcGroup kills the direct child. Windows process trees would need a job
// object to kill transitively.
func killProcGroup(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}
