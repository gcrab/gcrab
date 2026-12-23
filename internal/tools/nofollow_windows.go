//go:build windows

package tools

// Windows has no O_NOFOLLOW; the jail's explicit per-component symlink check
// still applies, so this only forgoes the final-component race guard.
//
// Kept apart from the process helpers: the jail exists in every build,
// including -tags=noexec.
const oNoFollow = 0
