package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kinryulabs/undisaster/internal/config"
	"github.com/kinryulabs/undisaster/internal/report"
	"github.com/kinryulabs/undisaster/recipes"
)

func cli(t *testing.T, args ...string) (code int, out string) {
	t.Helper()
	config.SetBuiltins(recipes.FS)
	var stdout, stderr bytes.Buffer
	code, err := dispatch(context.Background(), args, &stdout, &stderr)
	if err != nil {
		fmt.Fprintln(&stderr, err)
	}
	return code, stdout.String() + stderr.String()
}

// folders makes a config with a drill per name, each on a folder with one photo.
func folders(t *testing.T, extra string, names ...string) (cfg, dir string) {
	t.Helper()
	dir = t.TempDir()
	text := "state_dir: state\n" + extra + "drills:\n"
	for _, n := range names {
		put(t, filepath.Join(dir, n, "a.jpg"), "\xff\xd8\xff\xe0")
		text += fmt.Sprintf("  - {name: %s, max_age: 1h, every: 1d, source: {type: dir, path: %s}, recipe: files}\n", n, n)
	}
	cfg = filepath.Join(dir, "undisaster.yaml")
	put(t, cfg, text)
	return cfg, dir
}

func put(t *testing.T, file, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func expect(t *testing.T, wantCode int, want string, args ...string) string {
	t.Helper()
	code, out := cli(t, args...)
	if code != wantCode || !strings.Contains(out, want) {
		t.Errorf("%v: exit %d, want %d with %q:\n%s", args, code, wantCode, want, out)
	}
	return out
}

func TestCommands(t *testing.T) {
	cfg, dir := folders(t, "", "one", "two")
	expect(t, 0, "no mistakes", "validate", "-c", cfg)
	expect(t, 2, "named with -c", "validate", cfg)
	expect(t, 0, "two", "check", "-c", cfg)
	expect(t, 1, "Not known", "status", "-c", cfg)
	expect(t, 2, `no drill called "three"`, "run", "three", "-c", cfg)
	expect(t, 2, "--jobs must be", "run", "--jobs", "-5", "-c", cfg)
	expect(t, 2, "use forms like", "run", "--for", "-5s", "-c", cfg)
	if out := expect(t, 0, "PASS", "run", "one", "one", "-c", cfg); strings.Count(out, "came back") != 1 {
		t.Errorf("a drill named twice ran twice:\n%s", out)
	}
	expect(t, 1, "two", "status", "-c", cfg) // still unproven
	expect(t, 0, "two came back", "run", "-c", cfg)
	page := filepath.Join(dir, "page.html")
	expect(t, 0, "Restore took", "status", "-c", cfg, "--html", page)
	if data, _ := os.ReadFile(page); !bytes.Contains(data, []byte("Last proven")) {
		t.Error("no status page")
	}
	expect(t, 0, "", "clean", "-c", cfg)
	os.RemoveAll(filepath.Join(dir, "two"))
	if code, out := cli(t, "check", "-c", cfg); code == 0 || !strings.Contains(out, "does not exist") {
		t.Errorf("check: %d %s", code, out)
	}
	expect(t, 0, "nextcloud", "recipes")
	expect(t, 0, "min_files", "recipes", "files")
	expect(t, 2, "", "recipes", "nonsense")
	expect(t, 2, "unknown command", "restore")

	fresh := filepath.Join(dir, "new.yaml")
	expect(t, 0, "Wrote", "init", "-c", fresh)
	expect(t, 0, "no mistakes", "validate", "-c", fresh)
	expect(t, 2, "already exists", "init", "-c", fresh)
}

func TestTimeLimitAndOrder(t *testing.T) {
	cfg, _ := folders(t, "", "a", "b", "c")
	expect(t, 0, "", "run", "a", "-c", cfg)
	expect(t, 0, "", "run", "c", "-c", cfg)
	// b was never tried, then a is the oldest.
	out := expect(t, 0, "", "run", "--jobs", "1", "-c", cfg)
	if i, j, k := strings.Index(out, "b came back"), strings.Index(out, "a came back"), strings.Index(out, "c came back"); i < 0 || j < i || k < j {
		t.Errorf("wrong order:\n%s", out)
	}
	cfg, _ = folders(t, "", "a", "b")
	expect(t, 1, "no time left for: a, b", "run", "--for", "1ns", "-c", cfg)
}

func TestStatusOfOtherMachines(t *testing.T) {
	theirs, dir := folders(t, "", "photos")
	expect(t, 0, "", "run", "-c", theirs)
	out := expect(t, 0, "", "status", "--json", "-c", theirs)
	var rows []report.Row
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(dir, "in/nas.json"), out)
	all := filepath.Join(dir, "all.yaml")
	put(t, all, "state_dir: state2\nothers: [in/*.json]\n")
	expect(t, 0, "nas: photos", "status", "-c", all)
	then := rows[0].LastPass.Add(-72 * time.Hour)
	rows[0].LastPass = &then
	data, _ := json.Marshal(rows)
	put(t, filepath.Join(dir, "in/nas.json"), string(data))
	expect(t, 1, "overdue", "status", "-c", all)
}

func TestNotifyTestAndPing(t *testing.T) {
	var mu sync.Mutex
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, r.URL.Path)
		if r.URL.Path == "/gone" {
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	cfg, dir := folders(t, fmt.Sprintf("notify: [{webhook: %q}, {ping: %q}]\n", srv.URL+"/hook", srv.URL+"/ping"), "one")
	expect(t, 0, "Everything was sent", "notify-test", "-c", cfg)
	expect(t, 0, "", "run", "-c", cfg)
	expect(t, 0, "", "run", "one", "-c", cfg) // by hand: no ping
	os.RemoveAll(filepath.Join(dir, "one"))
	expect(t, 2, "", "run", "-c", cfg)
	pings := 0
	for _, p := range got {
		if strings.HasPrefix(p, "/ping") {
			pings++
		}
	}
	if got[0] != "/hook" || pings != 3 {
		t.Errorf("%q", got)
	}
	cfg, _ = folders(t, fmt.Sprintf("notify: [{webhook: %q}]\n", srv.URL+"/gone"), "one")
	expect(t, 2, "", "notify-test", "-c", cfg)
}

func TestDrillThatNeverPassesDoesNotStarveOthers(t *testing.T) {
	cfg, dir := folders(t, "", "bad", "good")
	os.RemoveAll(filepath.Join(dir, "bad", "a.jpg"))
	expect(t, 1, "", "run", "bad", "-c", cfg)
	out := expect(t, 1, "good came back", "run", "--jobs", "1", "-c", cfg)
	if strings.Index(out, "good came back") > strings.Index(out, "bad would not") {
		t.Errorf("the drill that cannot pass went first again:\n%s", out)
	}
}

// What another machine sent must not hide a failure here.
func TestBadFileFromOthers(t *testing.T) {
	cfg, dir := folders(t, "others: [in/*.json]\n", "one")
	put(t, filepath.Join(dir, "in/nas.json"), "[{")
	os.RemoveAll(filepath.Join(dir, "one", "a.jpg"))
	page := filepath.Join(dir, "page.html")
	expect(t, 1, "would not", "run", "-c", cfg, "--html", page)
	expect(t, 1, "one: ", "status", "-c", cfg)
	if data, _ := os.ReadFile(page); !bytes.Contains(data, []byte("nas")) || !bytes.Contains(data, []byte("cannot be used")) {
		t.Error("the page does not name the machine")
	}
	only := filepath.Join(dir, "only.yaml")
	put(t, only, "state_dir: state2\nothers: [in/*.json]\n")
	expect(t, 2, "no drills to run", "run", "-c", only)
}

func TestCheckWithSample(t *testing.T) {
	cfg, dir := folders(t, "", "one")
	f, err := os.Create(filepath.Join(dir, "one/huge"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Truncate(1 << 43); err != nil {
		t.Skip("no such large files here")
	}
	expect(t, 2, "does not fit", "check", "-c", cfg)
	data, _ := os.ReadFile(cfg)
	put(t, cfg, strings.Replace(string(data), "max_age: 1h", "max_age: 1h, sample: 1m", 1))
	expect(t, 0, "ok", "check", "-c", cfg)
}

// Without time for a drill, what is known about its backup still counts.
func TestNoTimeLeftHidesNoFailure(t *testing.T) {
	cfg, dir := folders(t, "", "bad", "good")
	expect(t, 0, "", "run", "-c", cfg)
	os.RemoveAll(filepath.Join(dir, "bad", "a.jpg"))
	expect(t, 1, "", "run", "bad", "-c", cfg)
	expect(t, 1, "no time left for", "run", "--due", "--for", "1ns", "-c", cfg)

	cfg, dir = folders(t, "", "old", "good")
	expect(t, 0, "", "run", "-c", cfg)
	past := time.Now().Add(-90 * time.Minute)
	if err := os.Chtimes(filepath.Join(dir, "old", "a.jpg"), past, past); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(dir, "old"), past, past); err != nil {
		t.Fatal(err)
	}
	expect(t, 1, "too old", "run", "--due", "--for", "1ns", "-c", cfg)
	expect(t, 2, "7d", "run", "--for", "soon", "-c", cfg)
}

// A pattern in a path is fine for a full restore, and a sample says what it needs.
func TestPatternInSampledFolder(t *testing.T) {
	dir := t.TempDir()
	put(t, filepath.Join(dir, "b/photos-2026/a.txt"), "hello")
	text := "state_dir: state\nwork_dir: work\ndrills:\n  - {name: x, max_age: 1h, source: {type: dir, path: b}, recipe: files, vars: {path: photos-*}}\n"
	cfg := filepath.Join(dir, "c.yaml")
	put(t, cfg, text)
	expect(t, 0, "x came back", "run", "-c", cfg)
	put(t, cfg, strings.Replace(text, "max_age: 1h", "max_age: 1h, sample: 1g", 1))
	expect(t, 2, "plain paths", "validate", "-c", cfg)
}

// What cannot be looked up is not proven to be bad, with and without time for the drill.
func TestUnreachableIsNotAFailure(t *testing.T) {
	cfg, dir := folders(t, "", "gone", "good")
	expect(t, 0, "", "run", "-c", cfg)
	if err := os.RemoveAll(filepath.Join(dir, "gone")); err != nil {
		t.Fatal(err)
	}
	expect(t, 2, "cannot be looked up", "run", "--due", "--for", "1ns", "-c", cfg)
}

// When a result cannot be saved, the page must not go on showing the one before.
func TestPageOfUnsavedResult(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can write anywhere")
	}
	cfg, dir := folders(t, "", "one")
	expect(t, 0, "", "run", "-c", cfg)
	os.RemoveAll(filepath.Join(dir, "one", "a.jpg"))
	files, _ := filepath.Glob(filepath.Join(dir, "state/history/*.jsonl"))
	for _, f := range files {
		if err := os.Chmod(f, 0o400); err != nil {
			t.Fatal(err)
		}
	}
	page := filepath.Join(dir, "page.html")
	out := expect(t, 1, "could not save", "run", "-c", cfg, "--html", page)
	if data, _ := os.ReadFile(page); !bytes.Contains(data, []byte("would not")) {
		t.Errorf("%s", out)
	}
}
