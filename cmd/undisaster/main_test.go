package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kinryulabs/undisaster/internal/config"
	"github.com/kinryulabs/undisaster/recipes"
)

func call(t *testing.T, args ...string) (int, string) {
	t.Helper()
	var out strings.Builder
	code, err := dispatch(context.Background(), args, &out, io.Discard)
	if err != nil {
		out.WriteString("error: " + err.Error())
	}
	return code, out.String()
}

func TestSelftest(t *testing.T) {
	if code, out := call(t, "selftest"); code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
}

func TestRun(t *testing.T) {
	config.SetBuiltins(recipes.FS)
	var pings []string
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { pings = append(pings, r.URL.Path) }))
	defer srv.Close()
	dir := t.TempDir()
	backup := filepath.Join(dir, "backup")
	write := func(name, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := filepath.Join(dir, "c.yaml")
	write("c.yaml", `
state_dir: state
drills:
  - name: docs
    max_age: 2d
    source: {type: dir, path: backup}
    recipe: files
notify:
  - ping: `+srv.URL+`/token
`)
	big := strings.Repeat("x", 2<<20)
	write("backup/a", big)
	write("backup/b", big)
	metrics := filepath.Join(dir, "m.prom")
	if code, out := call(t, "run", "-c", cfg, "--metrics", metrics); code != 0 {
		t.Fatalf("good backup: exit %d:\n%s", code, out)
	}
	if b, _ := os.ReadFile(metrics); !strings.Contains(string(b), `undisaster_proven{drill="docs"} 1`) {
		t.Errorf("metrics:\n%s", b)
	}

	if err := os.Remove(filepath.Join(backup, "a")); err != nil {
		t.Fatal(err)
	}
	write("backup/b", "x")
	if code, out := call(t, "run", "-c", cfg); code != 1 || !strings.Contains(out, "--accept-shrink") {
		t.Errorf("shrunk backup: exit %d:\n%s", code, out)
	}
	if code, out := call(t, "run", "-c", cfg, "docs", "--accept-shrink"); code != 0 {
		t.Errorf("accepted: exit %d:\n%s", code, out)
	}
	if code, out := call(t, "run", "-c", cfg, "--due"); code != 0 {
		t.Errorf("after accepting: exit %d:\n%s", code, out)
	}
	// Naming a drill is not the scheduled run that the monitor waits for.
	if got := strings.Join(pings, " "); got != "/token /token/fail /token" {
		t.Errorf("pings: %s", got)
	}
}
