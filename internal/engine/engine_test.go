package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kinryulabs/undisaster/internal/disk"
	"github.com/kinryulabs/undisaster/internal/model"
)

func fake(bin string) *cli {
	return &cli{bin: bin, rootless: true, label: labelBase, scope: "s1", helpers: map[string]string{}}
}

// noEngine must never be reached: refusals come before any command.
var noEngine = &cli{bin: "/nonexistent", helpers: map[string]string{}}

func TestCreateArgs(t *testing.T) {
	for _, bin := range []string{"podman", "docker"} {
		a := fake(bin).createArgs("r1", "n", "db")
		for _, want := range []string{
			"--pull=never", "--network=undisaster-r1", "--cap-drop=ALL",
			"--security-opt=no-new-privileges", "--dns=127.0.0.1",
			"--pids-limit=1024", "--memory=2g", "--memory-swap=2g",
			"--label=undisaster=1", "--label=undisaster.run=r1", "--label=undisaster.scope=s1", "--hostname=db",
			"--sysctl=net.ipv6.conf.all.disable_ipv6=1", "--sysctl=net.ipv6.conf.default.disable_ipv6=1",
		} {
			if !slices.Contains(a, want) {
				t.Errorf("%s: missing %s in %q", bin, want, a)
			}
		}
		for _, s := range a {
			for _, bad := range []string{"--publish", "-p", "--privileged", "--add-host", "--volume"} {
				if strings.HasPrefix(s, bad) {
					t.Errorf("%s: unexpected %s", bin, s)
				}
			}
		}
		if got := slices.Contains(a, "--network-alias=db"); got != (bin == "docker") {
			t.Errorf("%s: network alias = %v", bin, got)
		}
		if got := slices.Contains(a, "--http-proxy=false"); got != (bin == "podman") {
			t.Errorf("%s: http-proxy = %v", bin, got)
		}
	}
}

func TestNetworkArgs(t *testing.T) {
	p, d := fake("podman").networkArgs("r1"), fake("docker").networkArgs("r1")
	for _, a := range [][]string{p, d} {
		if !slices.Contains(a, "--internal") || !slices.Contains(a, "--label=undisaster.run=r1") || a[len(a)-1] != "undisaster-r1" {
			t.Errorf("bad network args %q", a)
		}
	}
	if !slices.Contains(p, "--disable-dns") {
		t.Errorf("podman DNS left on: %q", p)
	}
	if !slices.Contains(d, "--opt=com.docker.network.bridge.inhibit_ipv4=true") {
		t.Errorf("docker bridge keeps a host address: %q", d)
	}
}

func TestSelinuxLevel(t *testing.T) {
	if a, b := selinuxLevel("r1"), selinuxLevel("r1"); a != b || !strings.HasPrefix(a, "s0:c") {
		t.Fatalf("unstable level %q %q", a, b)
	}
}

func TestBindArgs(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "a b")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink("/etc", link); err != nil {
		t.Fatal(err)
	}
	got, err := bindArgs(map[string]string{sub: "/data/x", dir: "/data"}, true)
	want := []string{"--volume=" + dir + ":/data:Z", "--volume=" + sub + ":/data/x:Z"}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, %v", got, err)
	}
	marked := t.TempDir()
	mark(t, marked)
	for _, b := range []map[string]string{
		{"rel": "/x"}, {dir: "x"}, {dir: "/"}, {dir: "/x/.."}, {dir: "/x:ro"},
		{dir + "/none": "/x"}, {link: "/x"}, {marked: "/x"},
	} {
		if a, err := bindArgs(b, true); err == nil {
			t.Errorf("accepted %v as %q", b, a)
		}
	}
}

func TestSplitEnv(t *testing.T) {
	file, names, extra, err := splitEnv(map[string]string{
		"B": `a "b" $C #d`, "A": "", "PEM": "l1\nl2", "PATH": "/bin",
	}, []string{"PATH=/x"})
	if err != nil {
		t.Fatal(err)
	}
	if string(file) != "A=\nB=a \"b\" $C #d\nPATH=/bin\n" {
		t.Errorf("file = %q", file)
	}
	if !reflect.DeepEqual(names, []string{"PEM"}) || !reflect.DeepEqual(extra, []string{"PEM=l1\nl2"}) {
		t.Errorf("names %q extra %q", names, extra)
	}
	for k, v := range map[string]string{
		"A=B": "x", "": "x", "#A": "x", "A*": "x", "A\nB": "x", "NUL": "a\x00b",
		"DOCKER_HOST": "a\nb", "LD_PRELOAD": "a\nb", "https_proxy": "a\nb", "MINE": "a\nb",
	} {
		if _, _, _, err := splitEnv(map[string]string{k: v}, []string{"MINE=1"}); err == nil {
			t.Errorf("accepted %q=%q", k, v)
		} else if strings.Contains(err.Error(), "a\nb") {
			t.Errorf("error shows the value: %v", err)
		}
	}
}

func TestQualify(t *testing.T) {
	for in, want := range map[string]string{
		"alpine:3":             "docker.io/library/alpine:3",
		"grafana/grafana:1":    "docker.io/grafana/grafana:1",
		"ghcr.io/a/b:1":        "ghcr.io/a/b:1",
		"localhost/x":          "localhost/x",
		"reg:5000/x":           "reg:5000/x",
		"docker.io/library/x1": "docker.io/library/x1",
	} {
		if got := qualify(in); got != want {
			t.Errorf("qualify(%q) = %q", in, got)
		}
	}
	for _, bad := range []string{"", "-v", "dir:/etc", "docker-archive:/x", "a b", "docker://x/y"} {
		if _, err := noEngine.localImage(context.Background(), bad); err == nil || !strings.Contains(err.Error(), "bad image") {
			t.Errorf("image %q: %v", bad, err)
		}
	}
}

func TestBadNamesRefused(t *testing.T) {
	c, ctx := noEngine, context.Background()
	for _, id := range []string{"", "-f", "a b", "a/b", "../x", "a,b", "a=b"} {
		if _, err := c.Start(ctx, id, model.Service{Name: "db"}, nil); err == nil || !strings.Contains(err.Error(), "bad run ID") {
			t.Errorf("run ID %q: %v", id, err)
		}
		if _, err := c.Start(ctx, "r", model.Service{Name: id}, nil); err == nil || !strings.Contains(err.Error(), "bad service name") {
			t.Errorf("service %q: %v", id, err)
		}
		if id != "" { // "" means every run
			if err := c.Cleanup(ctx, id); err == nil || !strings.Contains(err.Error(), "bad run ID") {
				t.Errorf("cleanup %q: %v", id, err)
			}
		}
	}
	for _, id := range []string{"", "-f", "--all", "a b"} {
		if _, err := c.Exec(ctx, id, []string{"true"}, nil); err == nil || !strings.Contains(err.Error(), "bad container ID") {
			t.Errorf("exec %q: %v", id, err)
		}
	}
	if _, err := New("lxc", "s"); err == nil {
		t.Error("unknown engine accepted")
	}
	for _, scope := range []string{"", "a b", "a,b", "a=b"} {
		if _, err := New("podman", scope); err == nil || !strings.Contains(err.Error(), "bad engine scope") {
			t.Errorf("scope %q: %v", scope, err)
		}
	}
}

func TestRemoveArgsNeverForceSharedItems(t *testing.T) {
	for _, bin := range []string{"podman", "docker"} {
		c := fake(bin)
		for _, kind := range []string{"network", "volume"} {
			if got := c.removeArgs(kind, "x"); !reflect.DeepEqual(got, []string{kind, "rm", "x"}) {
				t.Errorf("%s: %q", bin, got)
			}
		}
		if got := c.removeArgs("container", "x"); !slices.Contains(got, "--volumes") {
			t.Errorf("%s: anonymous volumes stay: %q", bin, got)
		}
	}
}

func TestCurlConfig(t *testing.T) {
	conf, err := curlConfig(model.HTTPProbe{
		URL:     `http://web/a?q="x"`,
		Headers: map[string]string{"X-B": `a\b"c`, "Accept": "", "Host": "h"},
	}, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`url = "http://web/a?q=\"x\""`, `header = "X-B: a\\b\"c"`, `header = "Accept;"`,
		`header = "Host: h"`, "max-time = 5.0", `proto = "=http,https"`,
	} {
		if !strings.Contains(conf, want+"\n") {
			t.Errorf("missing %s in\n%s", want, conf)
		}
	}
	if strings.Contains(conf, "location") {
		t.Error("redirects followed")
	}
	for _, p := range []model.HTTPProbe{
		{URL: "file:///etc/passwd"}, {URL: "web/x"}, {URL: "http://"}, {URL: "http://web/\nx"},
		{URL: "http://web", Headers: map[string]string{"@/etc/passwd": "x"}},
		{URL: "http://web", Headers: map[string]string{"A": "x\r\nB: y"}},
		{URL: "http://web", Headers: map[string]string{"A": "x\nurl = \"http://y\""}},
		{URL: "http://web", Headers: map[string]string{"A B": "x"}},
	} {
		if _, err := curlConfig(p, time.Second); err == nil {
			t.Errorf("accepted %+v", p)
		}
	}
}

func TestParseStatus(t *testing.T) {
	for _, tc := range []struct {
		in      string
		bodyLen int
		status  int
		ok      bool
	}{
		{"\nundisaster-status 200 0 ", 3, 200, true},
		{"noise\nundisaster-status 302 0 ", 0, 302, true},
		{"\nundisaster-status 200 23 Failure writing", maxBody, 200, true},
		{"\nundisaster-status 200 23 Failure writing", 10, 0, false},
		{"\nundisaster-status 200 18 transfer closed", 10, 0, false},
		{"\nundisaster-status 000 7 Could not connect", 0, 0, false},
		{"", 0, 0, false},
	} {
		st, err := parseStatus(tc.in, tc.bodyLen)
		if st != tc.status || (err == nil) != tc.ok {
			t.Errorf("%q: %d, %v", tc.in, st, err)
		}
	}
}

// fakeCLI puts a script in place of podman or docker, for failures that cannot be
// caused on demand. $1 is the subcommand.
func fakeCLI(t *testing.T, bin, script string) *cli {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, bin), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	return fake(bin)
}

func TestExecErrors(t *testing.T) {
	const up = "[ $1 = container ] && { echo true; exit; }\n"
	const down = "[ $1 = container ] && { echo false; exit; }\n"
	const gone = "[ $1 = container ] && { echo no such container >&2; exit 1; }\n"
	for _, tc := range []struct {
		name, bin, script string
		code              int // 0: must not look like a failed command
	}{
		{"command fails", "podman", up + "exit 1", 1},
		{"killed", "podman", up + "exit 137", 137},
		{"255 from the command", "podman", up + "echo oops >&2; exit 255", 255},
		{"locked database", "podman", up + "echo 'Error: database is locked' >&2; exit 125", 0},
		{"podman's own 255", "podman", up + "echo 'Error: container state improper' >&2; exit 255", 0},
		{"no such command", "podman", up + "exit 127", 0},
		{"container stopped", "podman", down + "exit 137", 0},
		{"container gone", "podman", gone + "exit 1", 0},
		{"client killed", "podman", up + "kill -9 $$", 0},
		{"too much output", "podman", up + "head -c 70000000 /dev/zero; exit 1", 0},
		{"docker command fails", "docker", up + "exit 1", 1},
		{"docker daemon error", "docker", up + "echo 'Error response from daemon: x' >&2; exit 1", 0},
		{"docker container stopped", "docker", down + "exit 1", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := fakeCLI(t, tc.bin, tc.script).Exec(t.Context(), "c1", []string{"x"}, nil)
			code, ok := model.ExitCode(err)
			if err == nil || ok != (tc.code != 0) || (ok && code != tc.code) {
				t.Errorf("code %d, %v, err %v", code, ok, err)
			}
		})
	}
	// A command that says itself that it tested nothing. What it prints is the reason.
	out, err := fakeCLI(t, "podman", up+"echo why; exit 126").Exec(t.Context(), "c1", []string{"x"}, nil)
	if code, ok := model.ExitCode(err); code != 126 || ok || out != "why\n" {
		t.Errorf("code %d, %v, output %q", code, ok, out)
	}
	// Every other method talks to the engine, never to the app.
	c := fakeCLI(t, "podman", "exit 1")
	if _, err := c.Start(t.Context(), "r", model.Service{Name: "db", Image: "x"}, nil); err == nil {
		t.Error("no error")
	} else if _, ok := model.ExitCode(err); ok {
		t.Errorf("an engine failure looks like a command's: %v", err)
	}
}

func TestCopyInNeedsRoom(t *testing.T) {
	big := filepath.Join(t.TempDir(), "dump")
	f, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	c := fakeCLI(t, "podman", "exit 0")
	free, err := disk.Free(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(free + 1); err != nil { // sparse
		t.Skip(err)
	}
	c.storage = filepath.Dir(big)
	if err := c.CopyIn(t.Context(), "c1", big, "/x"); !errors.Is(err, disk.ErrFull) {
		t.Errorf("full disk: %v", err)
	}
	for _, unknown := range []string{"", "/nonexistent/storage"} {
		c.storage = unknown
		if err := c.CopyIn(t.Context(), "c1", big, "/x"); err != nil {
			t.Errorf("storage %q: %v", unknown, err)
		}
	}
}

func TestTail(t *testing.T) {
	if got := Clean("a\tb\r\n\x1b]0;x\x07\u202ec\u009b\xff"); got != "a\tb\n]0;xc?" {
		t.Errorf("Clean = %q", got)
	}
	if got := tail("\x1b[31mred\x07\n", 50); got != "[31mred" {
		t.Errorf("control characters kept: %q", got)
	}
	if got := tail(strings.Repeat("x", 900)+"end", 500); len(got) != 503 || !strings.HasSuffix(got, "end") {
		t.Errorf("tail = %d bytes", len(got))
	}
}

// date -Iseconds puts colons into names.
func TestMountWithColon(t *testing.T) {
	file := filepath.Join(t.TempDir(), "db-2026-12-28T16:24:51.archive")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for podman, want := range map[bool]string{true: ",relabel=private", false: ""} {
		got, err := bindArgs(map[string]string{file: "/dump"}, podman)
		if want = "--mount=type=bind,source=" + file + ",target=/dump" + want; err != nil || len(got) != 1 || got[0] != want {
			t.Errorf("%v, %v", got, err)
		}
	}
}
