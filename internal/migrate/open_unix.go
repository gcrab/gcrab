//go:build !windows

package migrate

import "syscall"

// oNoFollow makes the open itself fail on a symlink, closing the gap between
// the Lstat check and the open.
const oNoFollow = syscall.O_NOFOLLOW
