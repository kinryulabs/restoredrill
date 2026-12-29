package source

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"github.com/kinryulabs/undisaster/internal/model"
)

// listing maps the paths below strip to type, size and time.
func listing(t *testing.T, src model.Source, snap model.Snapshot, strip string) map[string]string {
	t.Helper()
	out := map[string]string{}
	must(t, src.(Lister).List(t.Context(), snap, func(e Entry) error {
		if strings.HasPrefix(e.Path, "/") {
			t.Errorf("%q starts with a slash", e.Path)
		}
		p, below := strings.CutPrefix("/"+e.Path, strip+"/")
		if !below {
			return nil
		}
		if _, twice := out[p]; twice {
			t.Errorf("%q came twice", p)
		}
		text := e.Type
		if e.Type == "file" {
			text += fmt.Sprintf(" %d %s", e.Size, e.ModTime.UTC().Format("2006-01-02 15:04:05"))
		}
		out[p] = text
		return nil
	}))
	return out
}

func TestList(t *testing.T) {
	r := newRepo(t)
	put(t, r.data, "db/app[1].sql", "01234", 0o600, old)
	put(t, r.data, "db/a\n\x1b[31mb", "0", 0o600, old)
	put(t, r.data, "files/deep/er/a", "abc", 0o600, old)
	must(t, os.Symlink("a", filepath.Join(r.data, "files/link")))
	must(t, syscall.Mkfifo(filepath.Join(r.data, "files/pipe"), 0o600))
	r.backup(old)
	src := newSource(t, r.spec)
	snap, err := src.Latest(t.Context())
	must(t, err)
	before := fingerprint(t, r.path)

	when := " 2020-03-04 05:06:07"
	want := map[string]string{
		"db": "dir", "db/app[1].sql": "file 5" + when, "db/a\n\x1b[31mb": "file 1" + when,
		"files": "dir", "files/deep": "dir", "files/deep/er": "dir", "files/deep/er/a": "file 3" + when,
		"files/link": "symlink",
	}
	folder := newSource(t, model.SourceSpec{Type: "dir", Path: r.data})
	if got := listing(t, folder, model.Snapshot{}, ""); !reflect.DeepEqual(got, want) {
		t.Errorf("dir: %q\nwant %q", got, want)
	}
	want["files/pipe"] = "fifo"
	if got := listing(t, src, snap, r.data); !reflect.DeepEqual(got, want) {
		t.Errorf("restic: %q\nwant %q", got, want)
	}

	part := map[string]string{"db/app[1].sql": want["db/app[1].sql"], "files/deep": "dir", "files/deep/er": "dir", "files/deep/er/a": want["files/deep/er/a"]}
	some := r.with(func(s *model.SourceSpec) { s.Include = []string{r.data + "/db/app[1].sql", r.data + "/files/deep/"} })
	if got := listing(t, some, snap, r.data); !reflect.DeepEqual(got, part) {
		t.Errorf("restic with include: %q\nwant %q", got, part)
	}
	folder = newSource(t, model.SourceSpec{Type: "dir", Path: r.data, Include: []string{"db/app[1].sql", "files/deep"}})
	if got := listing(t, folder, model.Snapshot{}, ""); !reflect.DeepEqual(got, part) {
		t.Errorf("dir with include: %q\nwant %q", got, part)
	}

	each := func(Entry) error { return nil }
	for _, gone := range []model.Source{
		r.with(func(s *model.SourceSpec) { s.Include = []string{r.data + "/files", r.data + "/gone"} }),
		newSource(t, model.SourceSpec{Type: "dir", Path: r.data, Include: []string{"gone"}}),
	} {
		if err := gone.(Lister).List(t.Context(), snap, each); !errors.Is(err, ErrNotInBackup) {
			t.Errorf("missing include: %v", err)
		}
	}
	for _, id := range []string{"", "latest", "--help"} {
		if err := src.(Lister).List(t.Context(), model.Snapshot{ID: id}, each); err == nil {
			t.Errorf("took ID %q", id)
		}
	}
	if after := fingerprint(t, r.path); !reflect.DeepEqual(after, before) {
		t.Error("the repository changed")
	}
}

func TestListStreamsAndStops(t *testing.T) {
	// It never ends by itself, so this passes only if entries arrive as they come.
	r := fakeRestic(t, `while :; do echo '{"struct_type":"node","path":"/a","type":"file","size":1}' || exit 1; done`)
	snap := model.Snapshot{ID: "0123456789abcdef"}
	enough := errors.New("enough")
	n := 0
	err := r.List(t.Context(), snap, func(Entry) error {
		if n++; n == 1000 {
			return enough
		}
		return nil
	})
	if !errors.Is(err, enough) || n != 1000 {
		t.Errorf("%d entries, %v", n, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	err = r.List(ctx, snap, func(Entry) error { cancel(); return nil })
	if !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
}

func TestListProblems(t *testing.T) {
	snap := model.Snapshot{ID: "0123456789abcdef"}
	each := func(Entry) error { return nil }
	for script, want := range map[string]string{
		`echo '{"struct_type":"node","path":"/a"}'; echo "Fatal: went away" >&2; exit 1`: "went away",
		`echo nonsense`:                         "cannot understand",
		`head -c 2000000 /dev/zero | tr '\0' x`: "too long",
	} {
		wantErr(t, fakeRestic(t, script).List(t.Context(), snap, each), want)
	}
	wantErr(t, newSource(t, model.SourceSpec{Type: "dir", Path: "/nonexistent"}).(Lister).List(t.Context(), snap, each), "does not exist")
}

func TestLineWriter(t *testing.T) {
	text := "one\n\ntwo\nthree\n"
	for size := 1; size <= len(text); size++ {
		var got []string
		w := &lineWriter{each: func(b []byte) error { got = append(got, string(b)); return nil }}
		for rest := text; rest != ""; {
			n := min(size, len(rest))
			if m, err := w.Write([]byte(rest[:n])); m != n || err != nil {
				t.Fatal(m, err)
			}
			rest = rest[n:]
		}
		if strings.Join(got, " ") != "one two three" {
			t.Errorf("in pieces of %d: %q", size, got)
		}
	}
}

// With one_job, a * stands for the folder that has another name in every backup.
func TestListOneJob(t *testing.T) {
	r := newRepo(t)
	put(t, r.data, "files/a", "abc", 0o600, old)
	put(t, r.data, "other/b", "abc", 0o600, old)
	r.backup(old)
	for _, tc := range []struct {
		include string
		found   bool
	}{{"files", true}, {"gone", false}} {
		spec := r.spec
		spec.OneJob, spec.Include = true, []string{filepath.Join(filepath.Dir(r.data), "*", tc.include)}
		src := newSource(t, spec)
		snap, err := src.Latest(t.Context())
		must(t, err)
		var files []string
		err = src.(Lister).List(t.Context(), snap, func(e Entry) error {
			if e.Type == "file" {
				files = append(files, e.Path)
			}
			return nil
		})
		if tc.found && (err != nil || len(files) != 1 || filepath.Base(files[0]) != "a") || !tc.found && err == nil {
			t.Errorf("%s: %q, %v", tc.include, files, err)
		}
	}
}
