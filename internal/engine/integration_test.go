package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kinryulabs/restoredrill/internal/model"
)

const (
	alpine  = "docker.io/library/alpine:3"
	busybox = "docker.io/library/busybox:1.37"
)

var kinds = []string{"container", "volume", "network"}

// testEngine uses a label of its own, so that Cleanup("") in a test cannot
// remove a real drill or another test process's containers.
func testEngine(t *testing.T) (*cli, string) {
	t.Helper()
	t.Parallel()
	if testing.Short() {
		t.Skip("short")
	}
	c, err := open("podman", "a")
	if err != nil {
		t.Skip(err)
	}
	run := fmt.Sprintf("t%d-%d", os.Getpid(), time.Now().UnixNano()%1e9)
	c.label = "restoredrill-test-" + run
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := c.Cleanup(ctx, ""); err != nil {
			t.Errorf("cleanup: %v", err)
		}
		if n := count(t, c, ""); n != 0 {
			t.Errorf("%d items left behind", n)
		}
	})
	for _, img := range append(HelperImages(), alpine, busybox) {
		if err := c.Pull(t.Context(), img); err != nil {
			t.Skipf("no image %s: %v", img, err)
		}
	}
	return c, run
}

func count(t *testing.T, c *cli, run string) (n int) {
	t.Helper()
	for _, kind := range kinds {
		ids, err := c.list(context.Background(), kind, run)
		if err != nil {
			t.Error(err)
		}
		n += len(ids)
	}
	return n
}

func start(t *testing.T, c *cli, run string, s model.Service, binds map[string]string) string {
	t.Helper()
	id, err := c.Start(t.Context(), run, s, binds)
	if err != nil {
		t.Fatalf("start %s: %v\n%s", s.Name, err, c.Logs(t.Context(), id, 20))
	}
	return id
}

func sh(t *testing.T, c *cli, id, script string) string {
	t.Helper()
	out, err := c.Exec(t.Context(), id, []string{"sh", "-c", script}, nil)
	if err != nil {
		t.Fatalf("%s: %v", script, err)
	}
	return out
}

// listen answers on port 99.
var listen = []string{"sh", "-c", "while :; do echo yo | nc -l -p 99; done"}

const webScript = `mkdir -p /w/cgi-bin; echo hello >/w/index.html
dd if=/dev/zero of=/w/big bs=1M count=3 2>/dev/null
cat >/w/cgi-bin/r <<'EOF'
#!/bin/sh
printf 'Status: 302 Found\r\nLocation: http://web/\r\n\r\n[%s]' "$HTTP_X_TOKEN"
EOF
chmod +x /w/cgi-bin/r
httpd -p "[::]:82" -h /w
exec httpd -f -p 80 -h /w`

func TestIntegrationNetwork(t *testing.T) {
	c, run := testEngine(t)
	ctx := t.Context()
	web := start(t, c, run, model.Service{Name: "web", Image: busybox, Command: []string{"sh", "-c", webScript}}, nil)
	app := start(t, c, run, model.Service{Name: "app", Image: alpine, Command: listen}, nil)

	if got := sh(t, c, app, "for i in 1 2 3 4 5; do wget -T2 -qO- http://web/ && break; sleep 1; done"); got != "hello\n" {
		t.Errorf("app -> web: %q", got)
	}
	if got := sh(t, c, web, "nc -w2 app 99 </dev/null"); got != "yo\n" {
		t.Errorf("web -> app, which started later: %q", got)
	}

	for _, tc := range []struct {
		probe  model.HTTPProbe
		status int // 0: an error is expected
		body   string
	}{
		{model.HTTPProbe{URL: "http://web/"}, 200, "hello\n"},
		{model.HTTPProbe{URL: "http://web/cgi-bin/r", Headers: map[string]string{"X-Token": `s3"\x`}}, 302, `[s3"\x]`},
		{model.HTTPProbe{URL: "http://web/big"}, 200, strings.Repeat("\x00", maxBody)},
		{model.HTTPProbe{URL: "http://web:81/"}, 0, ""},
		{model.HTTPProbe{URL: "https://example.com/"}, 0, ""},
	} {
		st, body, err := c.HTTP(ctx, run, tc.probe)
		if st != tc.status || body != tc.body || (err == nil) != (tc.status != 0) {
			t.Errorf("%s: %d, %d bytes, %v", tc.probe.URL, st, len(body), err)
		}
	}
	// Bound to [::], as many images do, and reached over IPv4.
	if st, body, err := c.HTTP(ctx, run, model.HTTPProbe{URL: "http://web:82/"}); st != 200 || body != "hello\n" || err != nil {
		t.Errorf("a server on [::]: %d %q %v", st, body, err)
	}
	if got := sh(t, c, c.helpers[run], "cat /proc/net/if_inet6"); got != "" {
		t.Errorf("the helper has IPv6: %s", got)
	}
	if ids, err := c.list(ctx, "container", run); err != nil || len(ids) != 3 {
		t.Errorf("want one helper for all probes, have %d containers, %v", len(ids), err)
	}
}

func TestIntegrationNoEgress(t *testing.T) {
	c, run := testEngine(t)
	app := start(t, c, run, model.Service{Name: "app", Image: alpine, Command: listen}, nil)

	hosts := sh(t, c, app, "cat /etc/hosts")
	if strings.Contains(hosts, "host.containers.internal") || strings.Count(hosts, "\n") != 2 {
		t.Errorf("host entries leaked into the container:\n%s", hosts)
	}
	if got := sh(t, c, app, "(ip route; ip -6 route) | grep -E 'default|via' || true"); got != "" {
		t.Errorf("there is a default route: %q", got)
	}
	if got := sh(t, c, app, "nslookup -timeout=2 example.com >/dev/null 2>&1 || echo refused"); got != "refused\n" {
		t.Errorf("DNS answered: %q", got)
	}

	// A listener on all of the host's addresses is what a leak would reach.
	l, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	_, port, _ := net.SplitHostPort(l.Addr().String())

	targets := []string{"1.1.1.1 443"}
	for _, h := range []string{"169.254.1.1", "169.254.1.2", "host.containers.internal", "10.0.2.2"} {
		targets = append(targets, h+" "+port)
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && !n.IP.IsLoopback() && !n.IP.IsLinkLocalUnicast() {
			targets = append(targets, n.IP.String()+" "+port)
		}
	}
	// Where a gateway on the drill's own subnet would be.
	prefix := strings.TrimSpace(sh(t, c, app, "ip -4 -o addr show eth0 | awk '{print $4}' | cut -d. -f1-3"))
	for _, n := range []string{"1", "2", "3", "254"} {
		targets = append(targets, prefix+"."+n+" "+port)
	}
	script := ""
	for _, x := range targets {
		script += fmt.Sprintf("(nc -w2 %s </dev/null >/dev/null 2>&1 && echo 'reached %s') &\n", x, x)
	}
	// The container's own port shows that the probe can succeed at all.
	script += "(nc -w2 app 99 </dev/null >/dev/null 2>&1 && echo control) &\n"
	if got := sh(t, c, app, script+"wait; true"); got != "control\n" {
		t.Errorf("want only the control connection, got:\n%s", got)
	}
	_ = l.(*net.TCPListener).SetDeadline(time.Now().Add(100 * time.Millisecond))
	if conn, err := l.Accept(); err == nil {
		t.Errorf("the host was reached from %s", conn.RemoteAddr())
		conn.Close()
	}
	t.Logf("tried %d targets", len(targets))
}

// The bridge's link-local address belongs to the host under a rootful engine. The
// test listens on it, inside rootless podman's network namespace.
func TestIntegrationNoLinkLocal(t *testing.T) {
	c, run := testEngine(t)
	ctx := t.Context()
	app := start(t, c, run, model.Service{Name: "app", Image: alpine, Command: []string{"sleep", "600"}}, nil)
	// The same network without our settings, to show that the probe can succeed.
	args := append([]string{"run", "--detach", "--pull=never", "--network=" + c.netName(run)}, c.labels(run)...)
	out, err := c.run(ctx, nil, nil, append(args, alpine, "sleep", "600")...)
	if err != nil {
		t.Fatal(err)
	}
	control := strings.TrimSpace(out)
	bridge, err := c.run(ctx, nil, nil, "network", "inspect", "--format={{.NetworkInterface}}", c.netName(run))
	if err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(ctx, "podman", "unshare", "--rootless-netns", os.Args[0], "-test.run=^TestLinkLocalListener$")
	cmd.Env = append(os.Environ(), "RESTOREDRILL_TEST_BRIDGE="+strings.TrimSpace(bridge))
	stdin, err := cmd.StdinPipe() // closing it ends the listener
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { stdin.Close(); cmd.Wait() }()
	var ip, port string
	if _, err := fmt.Fscan(stdout, &ip, &port); err != nil {
		t.Fatalf("listener: %v", err)
	}
	for id, want := range map[string]string{control: "yo\n", app: ""} {
		got := ""
		for range 3 { // a new IPv6 address takes a moment to become usable
			if got = sh(t, c, id, "nc -w2 "+ip+"%eth0 "+port+" </dev/null 2>/dev/null || true"); got != "" {
				break
			}
			time.Sleep(time.Second)
		}
		if got != want {
			t.Errorf("bridge address %s from %.12s: got %q, want %q", ip, id, got, want)
		}
	}
	if got := sh(t, c, app, "cat /proc/net/if_inet6"); got != "" {
		t.Errorf("the container has IPv6: %s", got)
	}
}

// TestLinkLocalListener is not a test: TestIntegrationNoLinkLocal runs it as a
// separate process.
func TestLinkLocalListener(t *testing.T) {
	name := os.Getenv("RESTOREDRILL_TEST_BRIDGE")
	if name == "" {
		t.Skip("only for TestIntegrationNoLinkLocal")
	}
	ifc, err := net.InterfaceByName(name)
	if err != nil {
		t.Fatal(err)
	}
	addrs, err := ifc.Addrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range addrs {
		n, ok := a.(*net.IPNet)
		if !ok || !n.IP.IsLinkLocalUnicast() || n.IP.To4() != nil {
			continue
		}
		l, err := net.Listen("tcp6", "[::]:0")
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			for {
				conn, err := l.Accept()
				if err != nil {
					return
				}
				fmt.Fprintln(conn, "yo")
				conn.Close()
			}
		}()
		fmt.Println(n.IP, l.Addr().(*net.TCPAddr).Port)
		_, _ = io.Copy(io.Discard, os.Stdin)
		return
	}
	t.Fatal("no link-local address")
}

func TestIntegrationHTTPDeadline(t *testing.T) {
	c, run := testEngine(t)
	start(t, c, run, model.Service{Name: "web", Image: busybox, Command: []string{"sh", "-c",
		"echo ok >/tmp/index.html; nc -lk -p 81 -e sleep 600 & exec httpd -f -p 80 -h /tmp"}}, nil)
	probe := func(port string, limit time.Duration) (string, error) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), limit)
		defer cancel()
		began := time.Now()
		_, body, err := c.HTTP(ctx, run, model.HTTPProbe{URL: "http://web:" + port + "/"})
		if late := time.Since(began) - limit; late > 6*time.Second { // room for a busy machine
			t.Errorf("limit %s: returned %s late", limit, late)
		}
		return body, err
	}
	// Too short to start the helper: whatever is half made must not be in the way.
	for _, ms := range []time.Duration{150, 400, 700} {
		if _, err := probe("81", ms*time.Millisecond); err == nil {
			t.Error("a silent server gave no error")
		}
	}
	for range 2 {
		if body, err := probe("80", 20*time.Second); err != nil || body != "ok\n" {
			t.Errorf("after a timeout: %q %v", body, err)
		}
		if _, err := probe("81", 4*time.Second); err == nil {
			t.Error("a silent server gave no error")
		}
	}
	time.Sleep(time.Second)
	if got := sh(t, c, c.helpers[run], "ps | grep -c '[c]url -q' || true"); got != "0\n" {
		t.Errorf("curl still running in the helper: %s", got)
	}
}

func TestIntegrationExecErrors(t *testing.T) {
	c, run := testEngine(t)
	ctx := t.Context()
	svc := model.Service{Name: "app", Image: alpine, Command: []string{"sleep", "600"}}
	id := start(t, c, run, svc, nil)
	for script, want := range map[string]int{"exit 3": 3, "exit 255": 255, "kill -9 $$": 137} {
		_, err := c.Exec(ctx, id, []string{"sh", "-c", script}, nil)
		if code, ok := model.ExitCode(err); !ok || code != want {
			t.Errorf("%s: %d %v %v", script, code, ok, err)
		}
	}
	if _, err := c.Exec(ctx, id, []string{"/no/such"}, nil); err == nil {
		t.Error("missing command: no error")
	} else if code, ok := model.ExitCode(err); ok {
		t.Errorf("missing command: %d %v", code, err)
	}
	// The container dies under a running command, then stays stopped, then is gone.
	time.AfterFunc(time.Second, func() { c.run(ctx, nil, nil, "kill", id) })
	for _, state := range []string{"dying", "stopped", "gone"} {
		if state == "gone" {
			if err := c.Cleanup(ctx, run); err != nil {
				t.Fatal(err)
			}
		}
		_, err := c.Exec(ctx, id, []string{"sleep", "30"}, nil)
		if code, ok := model.ExitCode(err); err == nil || ok {
			t.Errorf("%s: %d %v", state, code, err)
		}
	}
}

func TestIntegrationScope(t *testing.T) {
	a, run := testEngine(t)
	b := &cli{bin: a.bin, rootless: a.rootless, label: a.label, scope: "b", helpers: map[string]string{}}
	ctx := t.Context()
	id := start(t, a, run, model.Service{Name: "app", Image: alpine, Command: []string{"sleep", "600"}}, nil)
	for _, r := range []string{"", run} {
		if err := b.Cleanup(ctx, r); err != nil {
			t.Fatal(err)
		}
		if up, err := a.Running(ctx, id); !up || err != nil {
			t.Fatalf("Cleanup(%q) in another scope removed the container: %v", r, err)
		}
		if n := count(t, a, run); n != 2 {
			t.Errorf("Cleanup(%q) in another scope left %d items, want 2", r, n)
		}
	}
	if _, err := b.Start(ctx, run, model.Service{Name: "x", Image: alpine}, nil); err == nil {
		t.Error("joined another scope's network")
	}
	if err := a.Cleanup(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if n := count(t, a, ""); n != 0 {
		t.Errorf("%d items left", n)
	}
}

func TestIntegrationServiceSettings(t *testing.T) {
	c, run := testEngine(t)
	ctx := t.Context()
	const secret = "s3cret-value-9f1"
	env := map[string]string{"TOKEN": secret + ` "q" $HOME #x\n`, "PEM": secret + "\nline2\n", "EMPTY": ""}

	// Watch every command line on the host while the container is being created.
	stop, seen := make(chan struct{}), make(chan string, 1)
	go func() {
		defer close(seen)
		for {
			procs, _ := filepath.Glob("/proc/[0-9]*/cmdline")
			for _, p := range procs {
				if b, err := os.ReadFile(p); err == nil && strings.Contains(string(b), secret) {
					seen <- p
					return
				}
			}
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
	}()
	id := start(t, c, run, model.Service{Name: "app", Image: alpine, Env: env,
		Command: []string{"sh", "-c", "echo out; echo err >&2; exec sleep 600"}}, nil)
	close(stop)
	if p, found := <-seen; found {
		t.Errorf("a secret was visible in %s", p)
	}
	for k, v := range env {
		if got, err := c.Exec(ctx, id, []string{"printenv", k}, nil); err != nil || got != v+"\n" {
			t.Errorf("%s = %q, %v", k, got, err)
		}
	}

	limits := strings.Fields(sh(t, c, id, "grep -hE 'NoNewPrivs|CapBnd' /proc/self/status; cat /sys/fs/cgroup/pids.max /sys/fs/cgroup/memory.max"))
	if got := strings.Join(limits, " "); got != "CapBnd: 00000000000004fb NoNewPrivs: 1 1024 2147483648" {
		t.Errorf("limits: %s", got)
	}
	if out := c.Logs(ctx, id, 10); !strings.Contains(out, "out") || !strings.Contains(out, "err") {
		t.Errorf("logs: %q", out)
	}
	if out, err := c.Exec(ctx, id, []string{"cat"}, []byte("in\x00put")); err != nil || out != "in\x00put" {
		t.Errorf("stdin: %q %v", out, err)
	}
	if _, err := c.Exec(ctx, id, []string{"sh", "-c", "echo why >&2; exit 3"}, nil); err == nil || !strings.Contains(err.Error(), "why") {
		t.Errorf("stderr missing: %v", err)
	}

	src := filepath.Join(t.TempDir(), "dump:1.sql")
	write(t, src)
	if err := c.CopyIn(ctx, id, src, "/tmp/d.sql"); err != nil {
		t.Error(err)
	} else if got := sh(t, c, id, "cat /tmp/d.sql"); got != "x" {
		t.Errorf("copied %q", got)
	}

	short, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	began := time.Now()
	if _, err := c.Exec(short, id, []string{"sleep", "60"}, nil); !errors.Is(err, context.DeadlineExceeded) || time.Since(began) > 8*time.Second {
		t.Errorf("timeout: %v after %s", err, time.Since(began))
	}
	if up, err := c.Running(ctx, id); !up || err != nil {
		t.Errorf("running: %v %v", up, err)
	}
	if _, err := c.Start(ctx, run, model.Service{Name: "none", Image: "localhost/restoredrill-no-such-image:1"}, nil); !errors.Is(err, errNoImage) {
		t.Errorf("missing image: %v", err)
	}
	if id, err := c.Start(ctx, run, model.Service{Name: "bad", Image: alpine, Command: []string{"/no/such"}}, nil); err == nil || id == "" {
		t.Errorf("bad command: %q %v", id, err)
	}
}

func TestIntegrationRemoveTree(t *testing.T) {
	c, run := testEngine(t)
	outside := t.TempDir()
	write(t, filepath.Join(outside, "keep"))
	dir := filepath.Join(t.TempDir(), "run $(x) *'")
	tree := filepath.Join(dir, "tree")
	if err := os.MkdirAll(tree, 0o755); err != nil {
		t.Fatal(err)
	}
	mark(t, dir)
	symlink(t, outside, filepath.Join(tree, "out"))
	id := start(t, c, run, model.Service{Name: "app", Image: alpine, Command: []string{"sleep", "600"}}, map[string]string{tree: "/data"})
	sh(t, c, id, "mkdir -p /data/d/e; touch /data/d/e/f; ln -s /data/out /data/d/out; chown -R 70:70 /data/d; chmod 700 /data/d")
	fi, err := os.Stat(filepath.Join(tree, "d"))
	if err != nil {
		t.Fatal(err)
	}
	if uid := fi.Sys().(*syscall.Stat_t).Uid; int(uid) == os.Geteuid() {
		t.Fatal("test is void: the files belong to the user")
	}
	if _, err := os.ReadDir(filepath.Join(tree, "d")); err == nil {
		t.Fatal("test is void: the user can read the folder")
	}
	if err := c.Cleanup(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	if err := c.RemoveTree(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Errorf("still there: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "keep")); err != nil {
		t.Errorf("a symlink was followed: %v", err)
	}
}

func TestIntegrationCleanup(t *testing.T) {
	c, run := testEngine(t)
	fresh := t.Context()

	// Created here, without our label: Cleanup must leave it alone.
	other := "restoredrill-foreign-" + run
	if _, err := c.run(fresh, nil, nil, "run", "--detach", "--pull=never", "--network=none", "--name="+other,
		"--label=foreign=1", alpine, "sleep", "600"); err != nil {
		t.Fatal(err)
	}
	defer c.run(context.Background(), nil, nil, "rm", "--force", "--time=0", other)

	// An image with a VOLUME, made without a build.
	img := "localhost/restoredrill-test-" + run
	if _, err := c.run(fresh, nil, nil, "commit", "--quiet", "--change=VOLUME /vol", other, img); err != nil {
		t.Fatal(err)
	}
	defer c.run(context.Background(), nil, nil, "rmi", img)
	svc := model.Service{Name: "app", Image: img, Command: []string{"sleep", "600"}}

	ctx, cancel := context.WithCancel(fresh)
	defer cancel()
	for _, r := range []string{run, run + "b"} {
		start(t, c, r, svc, nil)
		if n := count(t, c, r); n != 3 {
			t.Fatalf("run %s has %d items, want a container, a volume and a network", r, n)
		}
	}
	time.AfterFunc(200*time.Millisecond, cancel)
	svc.Name = "late"
	if _, err := c.Start(ctx, run, svc, nil); err == nil {
		t.Log("start finished before the cancel")
	}

	for range 2 {
		if err := c.Cleanup(fresh, run); err != nil {
			t.Fatal(err)
		}
	}
	if n := count(t, c, run); n != 0 {
		t.Errorf("%d items left", n)
	}
	if n := count(t, c, run+"b"); n != 3 {
		t.Errorf("the other run has %d items, want 3", n)
	}
	if err := c.Cleanup(fresh, ""); err != nil {
		t.Fatal(err)
	}
	if n := count(t, c, ""); n != 0 {
		t.Errorf("%d items left", n)
	}
	if up, err := c.Running(fresh, other); !up || err != nil {
		t.Errorf("a container without our label was touched: %v %v", up, err)
	}
}
