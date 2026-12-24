//go:build windows

package migrate

// Windows has no O_NOFOLLOW; openRegular's Lstat check is the guard there.
const oNoFollow = 0
