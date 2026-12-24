//go:build windows

package memory

// Windows has no O_NOFOLLOW; readRegular's Lstat check is the guard there.
const oNoFollow = 0
