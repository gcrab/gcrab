//go:build !windows

package tools

import "syscall"

// oNoFollow makes open(2) fail if the final path component is a symlink,
// closing the check-then-open race in the workspace jail.
//
// This lives apart from the process helpers because the workspace jail exists
// in every build, including -tags=noexec, while setProcGroup and killProcGroup
// are exec-only and import os/exec.
const oNoFollow = syscall.O_NOFOLLOW
