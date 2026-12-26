package engine

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kinryulabs/restoredrill/internal/model"
)

func fake(bin string) *cli {
	return &cli{bin: bin, rootless: true, label: labelBase, helpers: map[string]string{}}
}

// noEngine must never be reached: refusals come before any command.
var noEngine = &cli{bin: "/nonexistent", helpers: map[string]string{}}

func TestCreateArgs(t *testing.T) {
	for _, bin := range []string{"podman", "docker"} {
		a := fake(bin).createArgs("r1", "n", "db")
		for _, want := range []string{
			"--pull=never", "--network=restoredrill-r1", "--cap-drop=ALL",
			"--security-opt=no-new-privileges", "--dns=127.0.0.1",
			"--pids-limit=1024", "--memory=2g", "--memory-swap=2g",
			"--label=restoredrill=1", "--label=restoredrill.run=r1", "--hostname=db",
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
		if !slices.Contains(a, "--internal") || !slices.Contains(a, "--label=restoredrill.run=r1") || a[len(a)-1] != "restoredrill-r1" {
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
	got, err := bindArgs(map[string]string{sub: "/data/x", dir: "/data"})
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
		if a, err := bindArgs(b); err == nil {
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
	if _, err := New("lxc"); err == nil {
		t.Error("unknown engine accepted")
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
		{"\nrestoredrill-status 200 0 ", 3, 200, true},
		{"noise\nrestoredrill-status 302 0 ", 0, 302, true},
		{"\nrestoredrill-status 200 23 Failure writing", maxBody, 200, true},
		{"\nrestoredrill-status 200 23 Failure writing", 10, 0, false},
		{"\nrestoredrill-status 200 18 transfer closed", 10, 0, false},
		{"\nrestoredrill-status 000 7 Could not connect", 0, 0, false},
		{"", 0, 0, false},
	} {
		st, err := parseStatus(tc.in, tc.bodyLen)
		if st != tc.status || (err == nil) != tc.ok {
			t.Errorf("%q: %d, %v", tc.in, st, err)
		}
	}
}

func TestTail(t *testing.T) {
	if got := tail("\x1b[31mred\x07\n", 50); got != "[31mred" {
		t.Errorf("control characters kept: %q", got)
	}
	if got := tail(strings.Repeat("x", 900)+"end", 500); len(got) != 503 || !strings.HasSuffix(got, "end") {
		t.Errorf("tail = %d bytes", len(got))
	}
}
