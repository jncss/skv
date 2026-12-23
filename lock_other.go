//go:build !(darwin || dragonfly || freebsd || linux || netbsd || openbsd || windows)

package skv

import "os"

const removeBeforeClose = false

// lockFile does nothing: locks are not supported in this platform
func lockFile(*os.File) error { return nil }

// isSharingViolation is only relevant in Windows
func isSharingViolation(error) bool { return false }

// isAccessDenied is only relevant in Windows
func isAccessDenied(error) bool { return false }
