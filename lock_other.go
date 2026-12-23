//go:build !(darwin || dragonfly || freebsd || linux || netbsd || openbsd || windows)

package skv

import "os"

const removeBeforeClose = false

// lockFile does nothing: locks are not supported in this platform
func lockFile(*os.File) error { return nil }
