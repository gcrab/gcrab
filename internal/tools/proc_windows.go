//go:build windows

package tools

import "os/exec"

// Windows has no O_NOFOLLOW; the jail's explicit per-component symlink check
// still applies, so this only forgoes the final-component race guard.
const oNoFollow = 0

// setProcGroup is a no-op on Windows; job objects would be the equivalent.
func setProcGroup(cmd *exec.Cmd) {}

// killProcGroup kills the direct child. Windows process trees would need a job
// object to kill transitively.
func killProcGroup(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}
