package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// realPath follows the symlinks in p as far as p exists, and keeps the rest as written.
func realPath(p string) string {
	return followLinks(filepath.Clean(p), 0)
}

func followLinks(p string, depth int) string {
	if real, err := filepath.EvalSymlinks(p); err == nil {
		return real
	}
	parent := filepath.Dir(p)
	if parent == p || depth > 40 {
		return p
	}
	// A link to something that does not exist yet still says where p would end up.
	if target, err := os.Readlink(p); err == nil {
		if !filepath.IsAbs(target) {
			target = filepath.Join(followLinks(parent, depth+1), target)
		}
		return followLinks(filepath.Clean(target), depth+1)
	}
	return filepath.Join(followLinks(parent, depth), filepath.Base(p))
}

// checkWorkDir refuses a work folder that is too close to the top to be deleted from,
// or where another user could read restored data or swap folders while they are in use.
func checkWorkDir(dir string, euid int) error {
	real := realPath(dir)
	for _, p := range []string{filepath.Clean(dir), real} {
		// The engine refuses to delete anything closer to the top than this.
		if strings.Count(p, "/") < 2 {
			return fmt.Errorf("work_dir must be a folder of its own, such as /var/lib/restoredrill, got %q", p)
		}
	}
	info, err := os.Stat(real)
	if err == nil {
		st, ok := info.Sys().(*syscall.Stat_t)
		switch {
		case !info.IsDir():
			return fmt.Errorf("work_dir (%s) is a file, not a folder", real)
		case ok && int(st.Uid) != euid:
			return fmt.Errorf("work_dir (%s) belongs to another user. Restored data is private, so set work_dir to a folder that belongs to the user who runs restoredrill", real)
		case info.Mode()&0o022 != 0:
			return fmt.Errorf("work_dir (%s) can be changed by other users. Restored data is private: run \"chmod 700 %s\", or set work_dir to another folder", real, real)
		}
		return nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("cannot open work_dir: %w", err)
	}
	if euid != 0 {
		return nil
	}
	for p := filepath.Dir(real); ; p = filepath.Dir(p) {
		info, err := os.Stat(p)
		if err != nil && p != filepath.Dir(p) {
			continue
		}
		if err == nil && info.Mode()&0o002 != 0 && info.Mode()&fs.ModeSticky == 0 {
			return fmt.Errorf("work_dir (%s) would be created in %s, where any user can change things. Set work_dir to a folder somewhere else, such as /var/lib/restoredrill", real, p)
		}
		return nil
	}
}
