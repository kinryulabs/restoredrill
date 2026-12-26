//go:build unix

package report

import (
	"os"
	"syscall"
)

// lock is released when f is closed.
func lock(f *os.File) error { return syscall.Flock(int(f.Fd()), syscall.LOCK_EX) }
