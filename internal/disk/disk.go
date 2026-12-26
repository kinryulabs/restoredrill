// Package disk keeps restoredrill from filling a disk that live apps also use.
package disk

import (
	"errors"
	"fmt"
	"syscall"
)

// Margin stays free whatever restoredrill writes.
const Margin = 1 << 30

// ErrFull means the drill needs more room; it says nothing about the backup.
var ErrFull = errors.New("not enough free disk space")

// Free returns the bytes an ordinary user can still write to dir's disk.
func Free(dir string) (int64, error) {
	var s syscall.Statfs_t
	if err := syscall.Statfs(dir, &s); err != nil {
		return 0, err
	}
	return int64(s.Bavail) * int64(s.Bsize), nil
}

// Room returns an error wrapping ErrFull unless need bytes fit in dir and leave Margin free.
func Room(dir string, need int64) error {
	free, err := Free(dir)
	if err != nil {
		return err
	}
	if need > free-Margin {
		return fmt.Errorf("%w: %s are needed plus 1 GB to spare, and %s are free", ErrFull, Text(need), Text(free))
	}
	return nil
}

// Text writes a size for people.
func Text(n int64) string {
	if n < 1000 {
		return fmt.Sprintf("%d bytes", n)
	}
	v, unit := float64(n), ""
	for _, unit = range []string{"KB", "MB", "GB", "TB"} {
		if v /= 1000; v < 1000 {
			break
		}
	}
	return fmt.Sprintf("%.1f %s", v, unit)
}
