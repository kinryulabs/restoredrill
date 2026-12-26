package engine

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func mark(t *testing.T, dir string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, MarkerFile), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func write(t *testing.T, name string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func symlink(t *testing.T, to, at string) {
	t.Helper()
	if err := os.Symlink(to, at); err != nil {
		t.Fatal(err)
	}
}

// Real system paths go to checkTree only, which cannot delete. RemoveTree itself
// is never pointed outside the test's own folder: a bug must not cost the
// developer their machine.
func TestCheckTreeRefusesSystemPaths(t *testing.T) {
	for _, dir := range []string{"", ".", "x", "/", "//", "/tmp", "/tmp/", "/usr", "/var/lib", "/../etc", "/a/b/../../c/d/e"} {
		if real, err := checkTree(dir); err == nil || err == errGone {
			t.Errorf("checkTree(%q) = %q, %v", dir, real, err)
		}
	}
}

func TestRemoveTreeRefuses(t *testing.T) {
	base := t.TempDir()
	at := func(name string) string { return filepath.Join(base, name) }
	for _, d := range []string{"good", "bare", "nested", "nested/inner", "dirmarker", "linkmarker", "home", "home/user"} {
		write(t, at(d+"/keep"))
	}
	for _, d := range []string{"good", "nested/inner", "home"} {
		mark(t, at(d))
	}
	if err := os.Mkdir(at("dirmarker/"+MarkerFile), 0o755); err != nil {
		t.Fatal(err)
	}
	symlink(t, at("good/"+MarkerFile), at("linkmarker/"+MarkerFile))
	symlink(t, at("good"), at("link"))
	t.Setenv("HOME", at("home/user"))

	for name, dir := range map[string]string{
		"trailing slash":      at("good") + "/",
		"dotdot":              at("good") + "/../good",
		"double slash":        "/" + at("good"),
		"NUL":                 at("good") + "\x00",
		"symlink":             at("link"),
		"file":                at("good/keep"),
		"marker itself":       at("good/" + MarkerFile),
		"no marker":           at("bare"),
		"marker only deeper":  at("nested"),
		"marker is a folder":  at("dirmarker"),
		"marker is a symlink": at("linkmarker"),
		"holds home":          at("home"),
	} {
		if err := noEngine.RemoveTree(context.Background(), dir); err == nil || !strings.Contains(err.Error(), "refusing") {
			t.Errorf("%s: %q not refused: %v", name, dir, err)
		}
	}
	for _, d := range []string{"good", "bare", "nested", "nested/inner", "dirmarker", "linkmarker", "home", "home/user"} {
		if _, err := os.Stat(at(d + "/keep")); err != nil {
			t.Errorf("a refused folder was touched: %v", err)
		}
	}
}

// The depth rule must hold for where a path leads, not only for how it is spelt.
func TestCheckTreeShallowThroughSymlink(t *testing.T) {
	link := filepath.Join(t.TempDir(), "root")
	symlink(t, "/", link)
	if real, err := checkTree(filepath.Join(link, "usr")); err == nil || !strings.Contains(err.Error(), "too close") {
		t.Errorf("got %q, %v", real, err)
	}
}

func TestRemoveTreePlain(t *testing.T) {
	base := t.TempDir()
	outside, dir := filepath.Join(base, "outside"), filepath.Join(base, "real", "run")
	write(t, filepath.Join(outside, "keep"))
	write(t, filepath.Join(dir, "a", "b", "f"))
	mark(t, dir)
	symlink(t, outside, filepath.Join(dir, "top"))
	symlink(t, outside, filepath.Join(dir, "a", "b", "deep"))
	// A symlinked parent is allowed: /home is one on some systems.
	symlink(t, filepath.Join(base, "real"), filepath.Join(base, "alias"))
	for range 2 { // the second call finds nothing and succeeds
		if err := noEngine.RemoveTree(context.Background(), filepath.Join(base, "alias", "run")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Errorf("still there: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "keep")); err != nil {
		t.Errorf("a symlink was followed: %v", err)
	}
}

func TestRemoveTreeFailureKeepsMarker(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores permissions")
	}
	dir := filepath.Join(t.TempDir(), "run")
	locked := filepath.Join(dir, "locked")
	write(t, filepath.Join(locked, "f"))
	mark(t, dir)
	if err := os.Chmod(locked, 0o555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(locked, 0o755)
	if err := noEngine.RemoveTree(context.Background(), dir); err == nil {
		t.Fatal("no error")
	}
	if _, err := os.Stat(filepath.Join(dir, MarkerFile)); err != nil {
		t.Errorf("marker gone, so a retry would be refused: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := noEngine.RemoveTree(ctx, dir); err != context.Canceled {
		t.Errorf("cancelled context: %v", err)
	}
}

func TestMountWithin(t *testing.T) {
	info := "36 35 98:0 / / rw - ext4 /dev/a rw\n" +
		"37 36 98:1 / /srv/w/run\\040one/data rw - ext4 /dev/b rw\n" +
		"38 36 98:2 / /srv/w/other rw - ext4 /dev/c rw\n"
	for dir, want := range map[string]string{
		"/srv/w/run one":      "/srv/w/run one/data",
		"/srv/w/run one/data": "/srv/w/run one/data",
		"/srv/w/run":          "",
		"/srv/w/oth":          "",
	} {
		if got := mountWithin(info, dir); got != want {
			t.Errorf("mountWithin(%q) = %q, want %q", dir, got, want)
		}
	}
}

func TestRemoveTreeArgs(t *testing.T) {
	want := []string{"unshare", "find", "/w/x/run", "-mindepth", "1", "-maxdepth", "1",
		"!", "-name", MarkerFile, "-exec", "rm", "-rf", "--", "{}", "+"}
	p := fake("podman")
	if got := p.removeTreeArgs("/w/x/run"); !reflect.DeepEqual(got, want) {
		t.Errorf("podman: %q", got)
	}
	p.rootless = false
	if got := p.removeTreeArgs("/w/x/run"); got != nil {
		t.Errorf("rootful podman: %q", got)
	}
	d := fake("docker").removeTreeArgs("/w/x,y:z/run")
	for _, s := range []string{"--network=none", "--pull=never", "--label=restoredrill=1", "--label=restoredrill.run=remove-tree", "--label=restoredrill.scope=s1",
		`--mount=type=bind,"source=/w/x,y:z/run",target=/tree`, "--cap-drop=ALL", "/tree"} {
		if !slices.Contains(d, s) {
			t.Errorf("docker: missing %s in %q", s, d)
		}
	}
}
