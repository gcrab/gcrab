//go:build !windows

package tools

import (
	"os/exec"
	"syscall"
)

// oNoFollow makes open(2) fail if the final path component is a symlink,
// closing the check-then-open race in the workspace jail.
const oNoFollow = syscall.O_NOFOLLOW

// setProcGroup puts the child in its own process group so the whole tree can be
// killed on timeout. Without this, `sh -c "sleep 99999 &"` outlives the timeout.
func setProcGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

// killProcGroup SIGKILLs the entire process group, not just the direct child.
// Called on timeout AND after normal exit, so backgrounded grandchildren never
// linger holding pipes or CPU.
func killProcGroup(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	// Negative pid targets the group. Fall back to the single process if the
	// group is gone.
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
		_ = cmd.Process.Kill()
	}
}
