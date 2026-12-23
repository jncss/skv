package skv

import (
	"errors"
	"os"
	"syscall"
	"unsafe"
)

const removeBeforeClose = false

var procLockFileEx = syscall.NewLazyDLL("kernel32.dll").NewProc("LockFileEx")

// lockFile locks a file until it is closed
func lockFile(file *os.File) error {
	const (
		failImmediately = 1
		exclusive       = 2
		lockViolation   = syscall.Errno(33)
	)
	// Locks are mandatory in Windows: lock a byte far beyond the content so that
	// the file can still be read, e.g. to copy it
	overlapped := syscall.Overlapped{OffsetHigh: 0x7FFFFFFF}
	ok, _, err := procLockFileEx.Call(file.Fd(), exclusive|failImmediately, 0, 1, 0,
		uintptr(unsafe.Pointer(&overlapped)))
	if ok != 0 {
		return nil
	}
	if err == lockViolation || err == syscall.ERROR_IO_PENDING {
		return ErrLocked
	}
	return err
}

// isSharingViolation reports whether a file could not be opened because another
// process is using it
func isSharingViolation(err error) bool {
	return errors.Is(err, syscall.Errno(32))
}

// isAccessDenied reports whether the access to a file was denied, which happens
// with files that are being removed
func isAccessDenied(err error) bool {
	return errors.Is(err, syscall.ERROR_ACCESS_DENIED)
}
