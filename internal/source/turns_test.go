package source

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kinryulabs/undisaster/internal/model"
)

// A tag can stand for a job whose host or folder changes, but not for two at once.
func TestTaggedJobs(t *testing.T) {
	at := func(host string, day int) listed {
		return listed{Snapshot: model.Snapshot{ID: "x", Time: time.Date(2026, 12, day, 3, 0, 0, 0, time.UTC)}, Host: host, Paths: []string{"/srv"}}
	}
	with := func(paths string, day int) listed {
		l := at("a", day)
		l.Paths = strings.Fields(paths)
		return l
	}
	for name, tc := range map[string]struct {
		all []listed
		ok  bool
	}{
		"a new host every day":    {[]listed{at("0123456789ab", 1), at("1123456789ab", 2), at("2123456789ab", 3)}, true},
		"a new host now and then": {[]listed{at("0123456789ab", 1), at("0123456789ab", 2), at("1123456789ab", 3), at("1123456789ab", 4)}, true},
		"the other one stopped":   {[]listed{at("web1", 1), at("web2", 2), at("web2", 3)}, false},
		"a folder was added":      {[]listed{with("/srv", 1), with("/srv", 2), with("/srv /etc", 3)}, true},
		"a date in the folder":    {[]listed{with("/d/2026-12-01", 1), with("/d/2026-12-02", 2)}, true},
		"another folder":          {[]listed{with("/srv", 1), with("/home", 2)}, false},
		"two at once":             {[]listed{at("a", 1), at("b", 1), at("a", 2), at("b", 2)}, false},
		"one of two stopped":      {[]listed{at("a", 1), at("b", 2), at("a", 3), at("b", 4), at("b", 5), at("b", 6)}, false},
	} {
		if err := oneJob(tc.all, true); (err == nil) != tc.ok {
			t.Errorf("%s: %v", name, err)
		}
		if oneJob(tc.all, false) == nil {
			t.Errorf("%s: accepted without a tag", name)
		}
	}
}

func TestArchiveDatedByName(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "1712345678") // a number, no date
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	names := []string{now.AddDate(0, 0, -40).Format("2006-01-02"), now.AddDate(0, 0, -50).Format("2006-01-02")}
	for i, n := range names { // copied just now, the oldest last
		p := filepath.Join(dir, "app-"+n+".tar")
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, now, now.Add(time.Duration(i-2)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	src, err := New(model.SourceSpec{Type: "archive", Path: filepath.Join(dir, "app-*.tar")})
	if err != nil {
		t.Fatal(err)
	}
	snap, err := src.Latest(context.Background())
	if err != nil || snap.ID != "app-"+names[0]+".tar" || !snap.OldByName(30*24*time.Hour) || snap.OldByName(60*24*time.Hour) || now.Sub(snap.Time) < 37*24*time.Hour {
		t.Errorf("%+v, %v", snap, err)
	}
}

func TestArchiveWithLongWindow(t *testing.T) {
	if _, err := exec.LookPath("zstd"); err != nil {
		t.Skip("no zstd")
	}
	dir := t.TempDir()
	if out, err := exec.Command("sh", "-c", `cd "$1" && echo hi > a.txt && tar -cf - a.txt | zstd --long=31 -q > a.tar.zst`, "sh", dir).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	past := time.Now().Add(-time.Hour)
	os.Chtimes(filepath.Join(dir, "a.tar.zst"), past, past)
	src, err := New(model.SourceSpec{Type: "archive", Path: filepath.Join(dir, "a.tar.zst")})
	if err != nil {
		t.Fatal(err)
	}
	snap, err := src.Latest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "out")
	if err := src.Restore(context.Background(), snap, out); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(filepath.Join(out, "a.txt")); string(data) != "hi\n" {
		t.Errorf("%q", data)
	}
}

func TestFollow(t *testing.T) {
	for _, tc := range [][3]string{
		{"/.snapshots/*/snapshot/data", "/.snapshots/6/snapshot", "/.snapshots/6/snapshot/data"},
		{"/.snapshots/*", "/.snapshots/6/snapshot", "/.snapshots/6"},
		{"/a[1]/tmp.*/x", "/a[1]/tmp.Zx", "/a[1]/tmp.Zx/x"},
		{"/srv/*/x", "/home/a", ""},
	} {
		if got, _ := follow(tc[0], tc[1]); got != tc[2] {
			t.Errorf("%v: %s", tc, got)
		}
	}
}
