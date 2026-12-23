//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package skv

import (
	"errors"
	"os"
	"syscall"
)

// The WAL can be removed while it is still locked, which avoids races with
// other processes that are opening it
const removeBeforeClose = true

// lockFile locks a file until it is closed
func lockFile(file *os.File) error {
	for {
		err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		switch {
		case err == syscall.EINTR:
			continue
		case err == syscall.EWOULDBLOCK:
			return ErrLocked
		case errors.Is(err, errors.ErrUnsupported) || err == syscall.ENOLCK:
			return nil // The file system does not support locks
		}
		return err
	}
}

// isSharingViolation is only relevant in Windows
func isSharingViolation(error) bool { return false }

// isAccessDenied is only relevant in Windows
func isAccessDenied(error) bool { return false }
