package check

import (
	"errors"
	"io/fs"
	"os"
	"syscall"
)

var errNotFile = errors.New("it is not a regular file")

// OpenFile opens a restored file for reading. Between Resolve and the open, a running
// app can swap the file for a link or a named pipe: a link is refused, and a pipe is
// refused without waiting for a writer.
func OpenFile(hostPath string) (*os.File, error) {
	f, err := os.OpenFile(hostPath, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	return regular(f, nil)
}

// openIn is OpenFile for a path inside root, where swapped parent folders cannot lead
// out either. os.Root follows links itself whatever the flags say, so the file it
// opened is compared with what the name stands for.
func openIn(root *os.Root, rel string) (*os.File, error) {
	named, err := root.Lstat(rel)
	if err != nil {
		return nil, err
	}
	f, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	return regular(f, named)
}

func regular(f *os.File, named fs.FileInfo) (*os.File, error) {
	info, err := f.Stat()
	if err == nil && (!info.Mode().IsRegular() || (named != nil && !os.SameFile(info, named))) {
		err = errNotFile
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}
