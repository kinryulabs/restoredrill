package source

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/kinryulabs/undisaster/internal/disk"
	"github.com/kinryulabs/undisaster/internal/model"
)

type dir struct {
	path    string
	include []string // clean, relative
	datedBy string
	want    map[string]bool // include, or what RestoreOnly was asked for
	leads   map[string]bool // the folders above those
}

// only sets what walk visits. It must stay fast for many paths and many files.
func (d *dir) only(paths []string) {
	d.include, d.want, d.leads = paths, map[string]bool{}, map[string]bool{}
	for _, p := range paths {
		d.want[p] = true
		for up := filepath.Dir(p); up != "."; up = filepath.Dir(up) {
			d.leads[up] = true
		}
	}
}

func newDir(spec model.SourceSpec) (*dir, error) {
	d := &dir{path: spec.Path, datedBy: spec.DatedBy}
	if d.datedBy != "" && !filepath.IsLocal(d.datedBy) {
		return nil, fmt.Errorf("dated_by %q must be a path inside the backup folder", d.datedBy)
	}
	for _, inc := range spec.Include {
		if !filepath.IsLocal(inc) {
			return nil, fmt.Errorf("include %q must be a path inside the backup folder", inc)
		}
		d.include = append(d.include, filepath.Clean(inc))
	}
	d.only(d.include)
	return d, nil
}

// root follows links in Path itself, since "latest" is often a link to the newest
// dated folder. Links below it are never followed.
func (d *dir) root() (string, error) {
	if err := disk.Answers(d.path); err != nil {
		return "", err
	}
	root, err := filepath.EvalSymlinks(d.path)
	if err == nil {
		var info fs.FileInfo
		if info, err = os.Stat(root); err == nil && !info.IsDir() {
			return "", fmt.Errorf("the backup folder %s is a file, not a folder", d.path)
		}
	}
	if errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("the backup folder %s does not exist. If it is on another disk or a network share, check that it is mounted", d.path)
	}
	if err != nil {
		return "", fmt.Errorf("cannot open the backup folder: %w", err)
	}
	return root, nil
}

// walk visits the included files, and the folders leading to them, parents first.
func (d *dir) walk(ctx context.Context, root string, visit func(rel string, info fs.FileInfo) error) error {
	found := map[string]bool{}
	err := filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Every ext4 disk has one, for root only. It is no part of the backup.
		if errors.Is(err, fs.ErrPermission) && p == filepath.Join(root, "lost+found") {
			return nil
		}
		if err != nil {
			return fmt.Errorf("cannot read part of the backup: %w", err)
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if !d.wanted(rel, found) {
			if e.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := e.Info()
		if err != nil {
			return fmt.Errorf("cannot read part of the backup: %w", err)
		}
		return visit(rel, info)
	})
	if err != nil {
		return err
	}
	for _, inc := range d.include {
		if !found[inc] {
			return explain(ErrNotInBackup, "the backup has no %s, which include asks for", inc)
		}
	}
	return nil
}

func (d *dir) wanted(rel string, found map[string]bool) bool {
	if len(d.include) == 0 || rel == "." {
		found["."] = true
		return true
	}
	if d.want[rel] {
		found[rel] = true
	}
	if d.want["."] || d.leads[rel] {
		return true
	}
	for up := rel; up != "."; up = filepath.Dir(up) {
		if d.want[up] {
			return true
		}
	}
	return false
}

func (d *dir) Latest(ctx context.Context) (model.Snapshot, error) {
	root, err := d.root()
	if err != nil {
		return model.Snapshot{}, err
	}
	// Counting its files would only prove that a repository has files.
	if kind := repository(root); kind != "" {
		return model.Snapshot{}, fmt.Errorf("%s is %s", d.path, kind)
	}
	if d.datedBy != "" {
		return d.dated(root)
	}
	var newest time.Time
	err = d.walk(ctx, root, func(_ string, info fs.FileInfo) error {
		if info.Mode().IsRegular() && info.ModTime().After(newest) {
			newest = info.ModTime()
		}
		return nil
	})
	if err != nil {
		return model.Snapshot{}, err
	}
	if newest.IsZero() {
		return model.Snapshot{}, explain(ErrNoSnapshot, "the backup folder %s has no files in it", d.path)
	}
	return model.Snapshot{ID: newest.UTC().Format("20060102T150405Z"), Time: newest}, nil
}

// repository tells whether dir is where a backup program keeps its data.
func repository(dir string) string {
	has := func(names ...string) bool {
		return !slices.ContainsFunc(names, func(n string) bool { _, err := os.Lstat(filepath.Join(dir, n)); return err != nil })
	}
	readme, _ := os.ReadFile(filepath.Join(dir, "README"))
	switch {
	case has("config", "keys", "snapshots", "index"):
		return "a restic repository, not a plain copy. Use type: restic"
	case has("config", "data", "README") && strings.Contains(string(readme), "Borg Backup repository"):
		return "a Borg repository, not a plain copy. Use type: command"
	case has("kopia.repository.f"):
		return "a Kopia repository, not a plain copy. Use type: command"
	}
	return ""
}

// dated reads the time of the backup from the file the user named.
func (d *dir) dated(root string) (model.Snapshot, error) {
	matches, err := fs.Glob(os.DirFS(root), filepath.Clean(d.datedBy))
	if err != nil {
		return model.Snapshot{}, fmt.Errorf("dated_by %q is not a valid pattern", d.datedBy)
	}
	var newest time.Time
	for _, m := range matches {
		info, err := os.Lstat(filepath.Join(root, m))
		if err == nil && info.Mode().IsRegular() && info.ModTime().After(newest) {
			newest = info.ModTime()
		}
	}
	if newest.IsZero() {
		return model.Snapshot{}, explain(ErrNotInBackup, "the backup has no file %s, which dated_by asks for", d.datedBy)
	}
	return model.Snapshot{ID: newest.UTC().Format("20060102T150405Z"), Time: newest}, nil
}

func (d *dir) Size(ctx context.Context, _ model.Snapshot) (int64, error) {
	root, err := d.root()
	if err != nil {
		return 0, err
	}
	var n int64
	err = d.walk(ctx, root, func(_ string, info fs.FileInfo) error {
		if info.Mode().IsRegular() {
			n += info.Size()
		}
		return nil
	})
	return n, err
}

func (d *dir) Restore(ctx context.Context, _ model.Snapshot, dest string) error {
	root, err := d.root()
	if err != nil {
		return err
	}
	if dest, err = filepath.Abs(dest); err != nil {
		return err
	}
	if err := outside(dest, root); err != nil {
		return err
	}
	if err := emptyDest(dest); err != nil {
		return err
	}

	type folder struct {
		path string
		info fs.FileInfo
	}
	var folders []folder
	err = d.walk(ctx, root, func(rel string, info fs.FileInfo) error {
		from, to := filepath.Join(root, rel), filepath.Join(dest, rel)
		switch {
		case info.IsDir():
			folders = append(folders, folder{to, info})
			if rel == "." {
				return nil
			}
			return os.Mkdir(to, 0o700)
		case info.Mode()&fs.ModeSymlink != 0:
			target, err := os.Readlink(from)
			if err != nil {
				return fmt.Errorf("cannot read part of the backup: %w", err)
			}
			if err := os.Symlink(target, to); err != nil {
				return err
			}
			return finish(to, info)
		case info.Mode().IsRegular():
			if err := copyFile(ctx, from, to); err != nil {
				return err
			}
			return finish(to, info)
		}
		return nil // sockets, devices and pipes hold no data to restore
	})
	if err != nil {
		return err
	}
	// Folders last and deepest first: filling one changes its time, and it may be read-only.
	for i := len(folders) - 1; i >= 0; i-- {
		if err := finish(folders[i].path, folders[i].info); err != nil {
			return err
		}
	}
	return nil
}

// outside refuses a dest that lies in root, seen through any links on the way.
func outside(dest, root string) error {
	for p := dest; ; p = filepath.Dir(p) {
		real, err := filepath.EvalSymlinks(p)
		if errors.Is(err, fs.ErrNotExist) && p != filepath.Dir(p) {
			continue
		}
		if err != nil {
			return err
		}
		if rel, err := filepath.Rel(root, real); err == nil && filepath.IsLocal(rel) {
			return fmt.Errorf("refusing to restore into %s, because it is inside the backup folder", dest)
		}
		return nil
	}
}

func copyFile(ctx context.Context, from, to string) error {
	// The flags keep a file swapped for a link or a pipe from being followed or waited on.
	in, err := os.OpenFile(from, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return fmt.Errorf("cannot read part of the backup: %w", err)
	}
	defer in.Close()
	if info, err := in.Stat(); err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("the backup changed while it was being read: %s", from)
	}
	out, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, err := io.CopyN(out, in, 64<<20); errors.Is(err, io.EOF) {
			return out.Close()
		} else if err != nil {
			return fmt.Errorf("copying %s: %w", from, err)
		}
	}
}

// finish gives a restored item the owner (when root), mode and time of the original.
func finish(p string, info fs.FileInfo) error {
	if st, ok := info.Sys().(*syscall.Stat_t); ok && os.Geteuid() == 0 {
		if err := os.Lchown(p, int(st.Uid), int(st.Gid)); err != nil {
			return err
		}
	}
	if info.Mode()&fs.ModeSymlink == 0 {
		if err := os.Chmod(p, info.Mode()&(fs.ModePerm|fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky)); err != nil {
			return err
		}
	}
	t, err := unix.TimeToTimespec(info.ModTime())
	if err != nil {
		return err
	}
	return unix.UtimesNanoAt(unix.AT_FDCWD, p, []unix.Timespec{t, t}, unix.AT_SYMLINK_NOFOLLOW)
}
