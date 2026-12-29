package source

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/kinryulabs/undisaster/internal/model"
)

var old = time.Date(2020, 3, 4, 5, 6, 7, 891000000, time.UTC)

func put(t *testing.T, root, name, text string, mode os.FileMode, mtime time.Time) {
	t.Helper()
	p := filepath.Join(root, name)
	must(t, os.MkdirAll(filepath.Dir(p), 0o755))
	must(t, os.WriteFile(p, []byte(text), 0o600))
	must(t, os.Chmod(p, mode))
	must(t, os.Chtimes(p, mtime, mtime))
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func wantErr(t *testing.T, err error, parts ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("no error, want one with %q", parts)
	}
	for _, p := range parts {
		if !strings.Contains(err.Error(), p) {
			t.Errorf("error lacks %q: %v", p, err)
		}
	}
}

// fingerprint maps every path under root to its mode, time and contents.
func fingerprint(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	must(t, filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		s := fmt.Sprint(info.Mode(), info.ModTime().UnixNano())
		switch {
		case info.Mode().IsRegular():
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			s += fmt.Sprintf(" %x", sha256.Sum256(data))
		case info.Mode()&fs.ModeSymlink != 0:
			target, _ := os.Readlink(p)
			s += " -> " + target
		}
		rel, _ := filepath.Rel(root, p)
		out[rel] = s
		return nil
	}))
	return out
}

func names(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	for p := range fingerprint(t, root) {
		if p != "." {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}

func newSource(t *testing.T, spec model.SourceSpec) model.Source {
	t.Helper()
	s, err := New(spec)
	must(t, err)
	return s
}

func drill(t *testing.T, s model.Source, dest string) (model.Snapshot, int64) {
	t.Helper()
	snap, err := s.Latest(t.Context())
	must(t, err)
	size, err := s.Size(t.Context(), snap)
	must(t, err)
	must(t, s.Restore(t.Context(), snap, dest))
	return snap, size
}

func TestDirRestoresFaithfully(t *testing.T) {
	src := t.TempDir()
	put(t, src, "a.txt", "hello", 0o640, old)
	put(t, src, "sub/run.sh", "#!/bin/sh", 0o755, old.Add(time.Hour))
	put(t, src, "locked/secret", "x", 0o400, old)
	put(t, src, "empty", "", 0o644, old)
	must(t, os.Mkdir(filepath.Join(src, "hollow"), 0o700))
	must(t, os.Symlink("/etc/passwd", filepath.Join(src, "abs")))
	must(t, os.Symlink("a.txt", filepath.Join(src, "rel")))
	must(t, os.Symlink("sub", filepath.Join(src, "dirlink")))
	must(t, os.Symlink("gone", filepath.Join(src, "dangling")))
	must(t, os.Chmod(filepath.Join(src, "sub"), 0o2755))
	must(t, os.Chmod(filepath.Join(src, "locked"), 0o500))
	t.Cleanup(func() { os.Chmod(filepath.Join(src, "locked"), 0o700) })
	ts := unix.NsecToTimespec(old.UnixNano())
	must(t, unix.UtimesNanoAt(unix.AT_FDCWD, filepath.Join(src, "rel"), []unix.Timespec{ts, ts}, unix.AT_SYMLINK_NOFOLLOW))

	before := fingerprint(t, src)
	dest := filepath.Join(t.TempDir(), "out")
	snap, size := drill(t, newSource(t, model.SourceSpec{Type: "dir", Path: src}), dest)
	t.Cleanup(func() { os.Chmod(filepath.Join(dest, "locked"), 0o700) })

	if !snap.Time.Equal(old.Add(time.Hour)) || snap.ID != "20200304T060607Z" {
		t.Errorf("snapshot %+v", snap)
	}
	if size != 15 {
		t.Errorf("size %d, want 15", size)
	}
	if got := fingerprint(t, dest); !reflect.DeepEqual(got, before) {
		t.Errorf("restored\n%v\nwant\n%v", got, before)
	}
	if after := fingerprint(t, src); !reflect.DeepEqual(after, before) {
		t.Error("the backup changed")
	}
}

func TestDirSkipsSpecialFiles(t *testing.T) {
	src := t.TempDir()
	put(t, src, "f", "x", 0o600, old)
	must(t, syscall.Mkfifo(filepath.Join(src, "pipe"), 0o600))
	l, err := net.Listen("unix", filepath.Join(src, "sock"))
	if err != nil {
		t.Skip(err)
	}
	defer l.Close()
	dest := t.TempDir()
	drill(t, newSource(t, model.SourceSpec{Type: "dir", Path: src}), dest)
	if got := names(t, dest); !slices.Equal(got, []string{"f"}) {
		t.Errorf("restored %v", got)
	}
}

func TestDirInclude(t *testing.T) {
	src, elsewhere := t.TempDir(), t.TempDir()
	put(t, elsewhere, "private", "x", 0o600, old)
	put(t, src, "a/b/one", "1", 0o600, old)
	put(t, src, "a/b/two", "22", 0o600, old)
	put(t, src, "a/bb/no", "333", 0o600, old.Add(time.Hour))
	put(t, src, "c.*", "4444", 0o600, old)
	put(t, src, "c.x", "55555", 0o600, old.Add(time.Hour))
	must(t, os.Symlink(elsewhere, filepath.Join(src, "link")))

	for name, tc := range map[string]struct {
		include, want []string
		size          int64
	}{
		"folder":        {[]string{"a/b"}, []string{"a", "a/b", "a/b/one", "a/b/two"}, 3},
		"trailing /":    {[]string{"./a/b/"}, []string{"a", "a/b", "a/b/one", "a/b/two"}, 3},
		"file":          {[]string{"a/b/one"}, []string{"a", "a/b", "a/b/one"}, 1},
		"not a pattern": {[]string{"c.*"}, []string{"c.*"}, 4},
		"overlapping":   {[]string{"a/b", "a/b/two", "c.*"}, []string{"a", "a/b", "a/b/one", "a/b/two", "c.*"}, 7},
	} {
		t.Run(name, func(t *testing.T) {
			dest := t.TempDir()
			snap, size := drill(t, newSource(t, model.SourceSpec{Type: "dir", Path: src, Include: tc.include}), dest)
			if got := names(t, dest); !slices.Equal(got, tc.want) {
				t.Errorf("restored %v, want %v", got, tc.want)
			}
			if size != tc.size || !snap.Time.Equal(old) {
				t.Errorf("size %d, time %s", size, snap.Time)
			}
		})
	}
	for _, inc := range []string{"nope", "a/b/three", "link/private", "a/b/one/x"} {
		err := newSource(t, model.SourceSpec{Type: "dir", Path: src, Include: []string{"a", inc}}).Restore(t.Context(), model.Snapshot{}, t.TempDir())
		if !errors.Is(err, ErrNotInBackup) || !BackupAtFault(err) {
			t.Errorf("%s: %v", inc, err)
		}
	}
	for _, inc := range []string{"../x", "/etc", ""} {
		if _, err := New(model.SourceSpec{Type: "dir", Path: src, Include: []string{inc}}); err == nil {
			t.Errorf("include %q accepted", inc)
		}
	}
}

func TestDirProblems(t *testing.T) {
	base := t.TempDir()
	put(t, base, "file", "x", 0o600, old)
	put(t, base, "full/x", "x", 0o600, old)
	must(t, os.MkdirAll(filepath.Join(base, "void/deeper"), 0o700))
	must(t, os.Symlink("full", filepath.Join(base, "latest")))
	at := func(name string) model.Source {
		return newSource(t, model.SourceSpec{Type: "dir", Path: filepath.Join(base, name)})
	}

	_, err := at("gone").Latest(t.Context())
	wantErr(t, err, "does not exist", "mounted")
	_, err = at("file").Latest(t.Context())
	wantErr(t, err, "not a folder")
	if _, err = at("void").Latest(t.Context()); !errors.Is(err, ErrNoSnapshot) {
		t.Errorf("empty folder: %v", err)
	}

	dest := t.TempDir()
	drill(t, at("latest"), dest)
	if got := names(t, dest); !slices.Equal(got, []string{"x"}) {
		t.Errorf("through a link: %v", got)
	}
	wantErr(t, at("full").Restore(t.Context(), model.Snapshot{}, dest), "not empty")

	must(t, os.Symlink(filepath.Join(base, "full"), filepath.Join(dest, "back")))
	for _, inside := range []string{filepath.Join(base, "full"), filepath.Join(base, "full/new/er"), filepath.Join(dest, "back/new")} {
		wantErr(t, at("full").Restore(t.Context(), model.Snapshot{}, inside), "inside the backup folder")
	}
	if got := names(t, filepath.Join(base, "full")); !slices.Equal(got, []string{"x"}) {
		t.Errorf("the backup was written to: %v", got)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := at("full").Restore(ctx, model.Snapshot{}, t.TempDir()); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
	if os.Geteuid() != 0 {
		must(t, os.Chmod(filepath.Join(base, "full/x"), 0))
		wantErr(t, at("full").Restore(t.Context(), model.Snapshot{}, t.TempDir()), "cannot read part of the backup")
	}
}

func TestNewRejects(t *testing.T) {
	for _, spec := range []model.SourceSpec{{}, {Type: "borg"}, {Type: "dir"}, {Type: "restic", Repo: "/r"}, {Type: "restic", PasswordFile: "/p"}} {
		if _, err := New(spec); err == nil {
			t.Errorf("%+v accepted", spec)
		}
	}
}

// Every ext4 disk has a lost+found at its top, for root only.
func TestDirSkipsLostAndFound(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can read it")
	}
	dir := t.TempDir()
	put(t, dir, "a", "abc", 0o600, old)
	must(t, os.Mkdir(filepath.Join(dir, "lost+found"), 0o000))
	src := newSource(t, model.SourceSpec{Type: "dir", Path: dir})
	snap, err := src.Latest(t.Context())
	must(t, err)
	must(t, src.Restore(t.Context(), snap, filepath.Join(t.TempDir(), "out")))
	must(t, os.Mkdir(filepath.Join(dir, "other"), 0o000))
	if _, err := src.Latest(t.Context()); err == nil {
		t.Error("another folder that cannot be read was skipped without a word")
	}
}
