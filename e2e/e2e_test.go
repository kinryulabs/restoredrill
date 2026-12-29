//go:build e2e

// Package e2e proves the built-in recipes against the real apps: it fills an app with
// data, backs it up with restic, and runs the compiled undisaster on that backup and
// on deliberately broken ones. See README.md here for how to run it.
package e2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/kinryulabs/undisaster/internal/model"
)

// Obviously fake, and only ever used by throwaway containers.
const fakePassword = "not-a-real-password"

var binary, resticBinary string

func TestMain(m *testing.M) {
	os.Exit(func() int {
		dir, err := os.MkdirTemp("", "rde2e-bin-")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		defer os.RemoveAll(dir)
		binary = filepath.Join(dir, "undisaster")
		if out, err := exec.Command("go", "build", "-o", binary, "../cmd/undisaster").CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "build: %v\n%s", err, out)
			return 1
		}
		name := os.Getenv("RESTIC_BINARY")
		if name == "" {
			name = "restic"
		}
		if resticBinary, err = exec.LookPath(name); err != nil {
			fmt.Fprintln(os.Stderr, "restic not found: install it or set RESTIC_BINARY")
			return 1
		}
		return m.Run()
	}())
}

// lab is one app's playground: a live folder, a restic repository, and containers.
type lab struct {
	*testing.T
	dir  string // everything below is in here
	live string // what gets backed up; snapshots hold paths relative to it
	repo string
	id   string
	release
}

// release is an older version of an app that people still run. The live server and the
// drill both use it; the drills called healthy are repeated with the default version, as
// that is how one tries an upgrade.
type release struct {
	vars map[string]string // the version, and what goes with it, as set in the recipe
	only []string          // names of the drills to run
}

// version is what the live server runs: the default of the recipe, or the older release.
func (l *lab) version(recipe, name string) string {
	l.Helper()
	if v := l.vars[name]; v != "" {
		return v
	}
	return recipeDefault(l.T, recipe, name)
}

func newLab(t *testing.T) *lab {
	t.Helper()
	t.Parallel()
	dir, err := os.MkdirTemp("", "rde2e-")
	if err != nil {
		t.Fatal(err)
	}
	id := make([]byte, 4)
	_, _ = rand.Read(id)
	l := &lab{T: t, dir: dir, live: filepath.Join(dir, "live"), repo: filepath.Join(dir, "repo"), id: hex.EncodeToString(id)}
	t.Cleanup(func() {
		// Containers write as other users, whose files only the user namespace can delete.
		if out, err := exec.Command("podman", "unshare", "rm", "-rf", "--", dir).CombinedOutput(); err != nil {
			t.Errorf("remove %s: %v %s", dir, err, out)
		}
	})
	l.must(os.Mkdir(l.live, 0o755))
	l.must(os.WriteFile(filepath.Join(dir, "password"), []byte(fakePassword), 0o600))
	l.restic("init", "--quiet")
	return l
}

func (l *lab) must(err error) {
	l.Helper()
	if err != nil {
		l.Fatal(err)
	}
}

func (l *lab) writeLive(path string, data []byte) error {
	return os.WriteFile(filepath.Join(l.live, path), data, 0o644)
}

func (l *lab) sh(stdin string, argv ...string) string {
	l.Helper()
	out, err := l.try(stdin, argv...)
	if err != nil {
		l.Fatalf("%v", err)
	}
	return out
}

func (l *lab) try(stdin string, argv ...string) (string, error) {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = l.live
	cmd.Stdin = strings.NewReader(stdin)
	var errOut bytes.Buffer
	cmd.Stderr = &errOut
	out, err := cmd.Output()
	if err != nil {
		return string(out), fmt.Errorf("%s: %w\n%s%s", strings.Join(argv, " "), err, out, errOut.String())
	}
	return string(out), nil
}

// asRoot runs a shell script on the live files as the containers' root user.
func (l *lab) asRoot(script string, args ...string) {
	l.Helper()
	l.sh("", append([]string{"podman", "unshare", "sh", "-euc", script, "sh"}, args...)...)
}

// restic runs as the containers' root, as a system backup job would, so that it can
// read every file and records the real owners.
func (l *lab) restic(args ...string) {
	l.Helper()
	l.sh("", append([]string{"podman", "unshare", resticBinary, "--no-cache", "--repo=" + l.repo,
		"--password-file=" + filepath.Join(l.dir, "password")}, args...)...)
}

// backup saves the live folder under tag. extra holds more restic flags.
func (l *lab) backup(tag string, extra ...string) {
	l.Helper()
	l.restic(append([]string{"backup", "--quiet", "--host=e2e", "--tag=" + tag, "."}, extra...)...)
}

// start runs a container that is removed when the test ends.
func (l *lab) start(name string, args ...string) string {
	l.Helper()
	full := "rde2e-" + l.id + "-" + name
	l.Cleanup(func() { l.remove(full) })
	l.sh("", append([]string{"podman", "run", "--detach", "--quiet", "--name=" + full}, args...)...)
	return full
}

func (l *lab) stop(container string) { l.Helper(); l.sh("", "podman", "stop", "--time=60", container) }

func (l *lab) remove(container string) {
	if out, err := exec.Command("podman", "rm", "--force", "--volumes", "--ignore", "--time=1", container).CombinedOutput(); err != nil {
		l.Errorf("remove %s: %v %s", container, err, out)
	}
}

// address returns the local address of a container's published port.
func (l *lab) address(container, port string) string {
	l.Helper()
	return "http://" + strings.TrimSpace(l.sh("", "podman", "port", container, port))
}

func (l *lab) wait(what string, ok func() error) {
	l.Helper()
	deadline := time.Now().Add(5 * time.Minute)
	for {
		err := ok()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			l.Fatalf("%s: %v", what, err)
		}
		time.Sleep(time.Second)
	}
}

func (l *lab) request(method, url string, headers map[string]string, body io.Reader) string {
	l.Helper()
	out, err := request(method, url, headers, body)
	if err != nil {
		l.Fatal(err)
	}
	return out
}

func request(method, url string, headers map[string]string, body io.Reader) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return "", err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err == nil && res.StatusCode >= 300 {
		err = fmt.Errorf("%s %s: %s\n%.500s", method, url, res.Status, data)
	}
	return string(data), err
}

// drill is one run of undisaster, and what it must say.
type drill struct {
	name   string
	tag    string // snapshot to use; the drill's name when empty
	recipe string
	vars   map[string]string
	want   model.Status
	also   model.Status // is right too, where it depends on what the live server was just doing
	// says must all appear in one check that has the status in want.
	says []string
	// repo replaces the lab's repository.
	repo string
	// source replaces the restic source altogether.
	source map[string]any
	// sample restores only a part, which must not change the verdict.
	sample string
}

var exitCodes = map[model.Status]int{model.Pass: 0, model.Fail: 1, model.Error: 2}

// drill runs the compiled program and checks its verdict, its exit status, that it
// left nothing behind, and that it did not touch the repository.
func (l *lab) drill(d drill) {
	if l.vars != nil {
		if !slices.Contains(l.only, d.name) {
			return
		}
		if d.tag == "" {
			d.tag = d.name
		}
		if d.name == "healthy" {
			newer := d
			newer.name = "healthy-upgraded"
			defer l.verdict(newer)
		}
		all := maps.Clone(l.vars)
		maps.Copy(all, d.vars)
		d.vars = all
	}
	l.verdict(d)
}

func (l *lab) verdict(d drill) {
	l.Run(d.name, func(t *testing.T) {
		if d.tag == "" {
			d.tag = d.name
		}
		if d.repo == "" {
			d.repo = l.repo
		}
		dir, err := os.MkdirTemp(l.dir, "drill-")
		if err != nil {
			t.Fatal(err)
		}
		work, state := filepath.Join(dir, "work"), filepath.Join(dir, "state")
		if d.source == nil {
			d.source = map[string]any{"type": "restic", "repo": d.repo, "tags": []string{d.tag},
				"password_file": filepath.Join(l.dir, "password")}
		}
		// JSON is YAML too.
		config, err := json.Marshal(map[string]any{
			"work_dir": work, "state_dir": state, "engine": "podman",
			"drills": []any{map[string]any{
				"name": "e2e", "recipe": d.recipe, "sample": d.sample, "vars": d.vars, "timeout": "20m", "max_age": "2d",
				"source": d.source,
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(dir, "undisaster.yaml")
		if err := os.WriteFile(file, config, 0o600); err != nil {
			t.Fatal(err)
		}
		before := hashTree(t, l.repo)
		text, verbose, code := runBinary(t, file)
		t.Logf("exit %d\n%s", code, text)

		res := lastResult(t, state)
		if d.also != "" && res.Status == d.also {
			d.want, d.says = d.also, nil
		}
		if res.Status != d.want || code != exitCodes[d.want] {
			t.Errorf("got %s and exit status %d, want %s and %d\n%s", res.Status, code, d.want, exitCodes[d.want], verbose)
		}
		if d.sample != "" && res.Status == model.Pass && res.UnopenedFiles == 0 {
			t.Error("everything was opened, so the sample proves nothing")
		}
		if len(d.says) > 0 && !says(res, d) {
			t.Errorf("no %s check says %q\n%s", d.want, d.says, verbose)
		}

		if after := hashTree(t, l.repo); after != before {
			t.Error("the restic repository changed")
		}
		for _, kind := range []string{"container", "network", "volume"} {
			args := []string{kind, "ls", "--quiet", "--filter=label=undisaster.run=" + res.RunID}
			if kind == "container" {
				args = append(args, "--all")
			}
			out, err := exec.Command("podman", args...).CombinedOutput()
			if err != nil || len(bytes.TrimSpace(out)) > 0 {
				t.Errorf("%s left behind: %s %v", kind, out, err)
			}
		}
		left, err := os.ReadDir(work)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Error(err)
		}
		for _, e := range left {
			if e.Name() != ".lock" {
				t.Errorf("left in the work folder: %s", e.Name())
			}
		}
	})
}

// runBinary waits for its turn: undisaster refuses to run twice at once.
func runBinary(t *testing.T, config string) (text, verbose string, code int) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Minute)
	for {
		cmd := exec.Command(binary, "run", "--verbose", "--config", config)
		cmd.Env = append(os.Environ(), "RESTIC_BINARY="+resticBinary)
		var out, errOut bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errOut
		err := cmd.Run()
		var exit *exec.ExitError
		if err != nil && !errors.As(err, &exit) {
			t.Fatal(err)
		}
		if !strings.Contains(errOut.String(), "another undisaster is already running") {
			return out.String(), errOut.String(), cmd.ProcessState.ExitCode()
		}
		if time.Now().After(deadline) {
			t.Fatal("another undisaster kept running")
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func lastResult(t *testing.T, state string) model.Result {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(state, "history", "e2e.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var res model.Result
	if err := json.Unmarshal(bytes.TrimSpace(data), &res); err != nil {
		t.Fatal(err)
	}
	return res
}

func says(res model.Result, d drill) bool {
	for _, c := range res.Checks {
		ok := c.Status == d.want
		for _, s := range d.says {
			ok = ok && strings.Contains(c.Name+"\n"+c.Detail, s)
		}
		if ok {
			return true
		}
	}
	return false
}

func hashTree(t *testing.T, dir string) string {
	t.Helper()
	h := sha256.New()
	err := filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		fmt.Fprintf(h, "%s %s\n", p, info.Mode())
		if !e.Type().IsRegular() {
			return nil
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(h, f)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// recipeDefault reads a var's default, so that the live app runs the version the
// recipe claims to work with.
// older is the version of an app that a test uses besides the recipe's default, or the
// one in E2E_OLDER.
func older(version string) string {
	if v := os.Getenv("E2E_OLDER"); v != "" {
		return v
	}
	return version
}

func recipeDefault(t *testing.T, recipe, name string) string {
	t.Helper()
	data, err := os.ReadFile("../recipes/" + recipe + ".yaml")
	if err != nil {
		t.Fatal(err)
	}
	var r struct{ Vars map[string]model.Var }
	if err := yaml.Unmarshal(data, &r); err != nil {
		t.Fatal(err)
	}
	v, ok := r.Vars[name]
	if !ok || v.Default == "" {
		t.Fatalf("%s has no default for %s", recipe, name)
	}
	return v.Default
}
