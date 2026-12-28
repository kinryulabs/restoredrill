package source

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/kinryulabs/undisaster/internal/model"
)

func filesIn(t *testing.T, dir string) (out []string) {
	t.Helper()
	must(t, filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(dir, p)
			out = append(out, rel)
		}
		return err
	}))
	return out
}

var oddNames = []string{"a/$HOME", "a/*.jpg", "a/b/#x", "a/b/ space ", "a/new\nline", "a/[1]"}

func TestRestoreOnly(t *testing.T) {
	data := t.TempDir()
	for _, n := range append([]string{"a/HOME", "a/x.jpg", "a/b/c/no", "a/1", "ab"}, oddNames...) {
		put(t, data, n, "x", 0o600, old)
	}
	check := func(src model.Source, prefix string) {
		t.Helper()
		snap, err := src.Latest(context.Background())
		must(t, err)
		var paths []string
		must(t, src.(Lister).List(context.Background(), snap, func(e Entry) error {
			if rel, err := filepath.Rel(prefix, e.Path); err == nil && slices.Contains(oddNames, rel) {
				paths = append(paths, e.Path)
			}
			return nil
		}))
		dest := t.TempDir()
		must(t, src.(Picker).RestoreOnly(context.Background(), snap, dest, paths))
		got, want := filesIn(t, filepath.Join(dest, prefix)), slices.Clone(oddNames)
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("got %q, want %q", got, want)
		}
	}
	check(newSource(t, model.SourceSpec{Type: "dir", Path: data}), "")
	r := newRepo(t)
	r.data = data
	r.backup(old)
	check(newSource(t, r.spec), data[1:])
}

func TestOlderThan(t *testing.T) {
	r := newRepo(t)
	put(t, r.data, "f", "x", 0o600, old)
	r.backup(time.Now().Add(-40 * 24 * time.Hour))
	r.backup(time.Now().Add(-time.Hour))
	archives := t.TempDir()
	put(t, archives, "old.tar", "x", 0o600, time.Now().Add(-40*24*time.Hour))
	put(t, archives, "new.tar", "x", 0o600, time.Now())
	for name, src := range map[string]func(time.Duration) model.Source{
		"restic": func(d time.Duration) model.Source {
			return r.with(func(s *model.SourceSpec) { s.OlderThan = model.Duration(d) })
		},
		"archive": func(d time.Duration) model.Source {
			return newSource(t, model.SourceSpec{Type: "archive", Path: archives + "/*.tar", OlderThan: model.Duration(d)})
		},
	} {
		snap, err := src(30 * 24 * time.Hour).Latest(context.Background())
		must(t, err)
		if age := time.Since(snap.Time); age < 39*24*time.Hour {
			t.Errorf("%s: picked one that is %s old", name, age)
		}
		if _, err := src(50 * 24 * time.Hour).Latest(context.Background()); !BackupAtFault(err) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
