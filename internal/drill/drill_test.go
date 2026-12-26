package drill

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kinryulabs/restoredrill/internal/model"
	"github.com/kinryulabs/restoredrill/internal/source"
)

type fakeSource struct {
	snap               model.Snapshot
	latest, restoreErr error
	size               int64
	files              map[string]string
	onRestore          func()
}

func (f *fakeSource) Latest(context.Context) (model.Snapshot, error) { return f.snap, f.latest }
func (f *fakeSource) Size(context.Context, model.Snapshot) (int64, error) {
	return f.size, nil
}
func (f *fakeSource) Restore(_ context.Context, _ model.Snapshot, dest string) error {
	if f.onRestore != nil {
		f.onRestore()
	}
	for name, body := range f.files {
		p := filepath.Join(dest, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			return err
		}
	}
	return f.restoreErr
}

type fakeEngine struct {
	calls    []string
	running  bool
	startErr error
	execOut  string
	cleanCtx error
}

func (e *fakeEngine) log(s string) { e.calls = append(e.calls, s) }
func (e *fakeEngine) Name() string { return "fake" }
func (e *fakeEngine) Start(_ context.Context, _ string, s model.Service, b map[string]string) (string, error) {
	e.log("start " + s.Name)
	return "id-" + s.Name, e.startErr
}
func (e *fakeEngine) Running(context.Context, string) (bool, error) { return e.running, nil }
func (e *fakeEngine) Exec(_ context.Context, _ string, argv []string, _ []byte) (string, error) {
	e.log("exec " + argv[0])
	return e.execOut, nil
}
func (e *fakeEngine) CopyIn(context.Context, string, string, string) error { return nil }
func (e *fakeEngine) HTTP(context.Context, string, model.HTTPProbe) (int, string, error) {
	return 200, "ok", nil
}
func (e *fakeEngine) Logs(context.Context, string, int) string { return "SECRET app output" }
func (e *fakeEngine) Pull(_ context.Context, i string) error   { e.log("pull " + i); return nil }
func (e *fakeEngine) Cleanup(ctx context.Context, id string) error {
	e.log("cleanup")
	e.cleanCtx = ctx.Err()
	return nil
}
func (e *fakeEngine) RemoveTree(_ context.Context, d string) error { return os.RemoveAll(d) }

func filesDrill() model.Drill {
	return model.Drill{Name: "d", Loaded: &model.Recipe{Checks: []model.Check{{Type: "files", Name: "a is there", Path: "a", MinFiles: 1}}}}
}

func appDrill() model.Drill {
	d := filesDrill()
	d.Loaded.Services = []model.Service{{Name: "app", Image: "img", Mounts: []model.Mount{{From: "a", To: "/a"}},
		Ready: model.Probe{Exec: []string{"true"}, Timeout: model.Duration(time.Second)}}}
	return d
}

func good() *fakeSource {
	return &fakeSource{snap: model.Snapshot{ID: "s", Time: time.Now()}, files: map[string]string{"a": "x"}}
}

func assertEmpty(t *testing.T, work string) {
	t.Helper()
	left, err := os.ReadDir(work)
	if err != nil || len(left) != 0 {
		t.Fatalf("left behind: %v %v", left, err)
	}
}

func TestVerdicts(t *testing.T) {
	cases := []struct {
		name string
		src  func(*fakeSource)
		d    func(*model.Drill)
		want model.Status
	}{
		{"good", func(*fakeSource) {}, func(*model.Drill) {}, model.Pass},
		{"file missing", func(f *fakeSource) { f.files = map[string]string{"b": ""} }, func(*model.Drill) {}, model.Fail},
		{"no snapshots", func(f *fakeSource) { f.latest = source.ErrNoSnapshot }, func(*model.Drill) {}, model.Fail},
		{"repository unreachable", func(f *fakeSource) { f.latest = errors.New("timeout") }, func(*model.Drill) {}, model.Error},
		{"damaged", func(f *fakeSource) { f.restoreErr = source.ErrDamaged }, func(*model.Drill) {}, model.Fail},
		{"network drop", func(f *fakeSource) { f.restoreErr = errors.New("reset") }, func(*model.Drill) {}, model.Error},
		{"does not fit", func(f *fakeSource) { f.size = 1 << 60 }, func(*model.Drill) {}, model.Error},
		{"too old", func(f *fakeSource) { f.snap.Time = time.Now().Add(-72 * time.Hour) }, func(d *model.Drill) { d.MaxAge = model.Duration(24 * time.Hour) }, model.Fail},
		{"no checks", func(*fakeSource) {}, func(d *model.Drill) { d.Loaded.Checks = nil }, model.Error},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			src, d, work := good(), filesDrill(), t.TempDir()
			c.src(src)
			c.d(&d)
			res := (&Runner{WorkDir: work, Source: src}).Run(context.Background(), d)
			if res.Status != c.want {
				t.Fatalf("got %s, want %s: %+v", res.Status, c.want, res.Checks)
			}
			if res.Summary == "" {
				t.Error("no summary")
			}
			assertEmpty(t, work)
		})
	}
}

func TestCancelledDrillIsErrorAndCleansUp(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	src, eng, work := good(), &fakeEngine{running: true}, t.TempDir()
	src.onRestore, src.restoreErr = cancel, source.ErrDamaged
	res := (&Runner{WorkDir: work, Source: src, Engine: eng}).Run(ctx, appDrill())
	if res.Status != model.Error {
		t.Fatalf("a stopped drill must not blame the backup: %+v", res)
	}
	if eng.calls[len(eng.calls)-1] != "cleanup" || eng.cleanCtx != nil {
		t.Fatalf("clean-up must run with a live context: %v %v", eng.calls, eng.cleanCtx)
	}
	assertEmpty(t, work)
}

func TestAppThatDiesFailsWithoutLeakingItsOutput(t *testing.T) {
	var log bytes.Buffer
	res := (&Runner{WorkDir: t.TempDir(), Source: good(), Engine: &fakeEngine{}, Log: &log}).Run(context.Background(), appDrill())
	if res.Status != model.Fail {
		t.Fatalf("%+v", res)
	}
	for _, c := range res.Checks {
		if strings.Contains(c.Detail, "SECRET") {
			t.Fatal("app output reached the stored result")
		}
	}
	if !strings.Contains(log.String(), "SECRET") {
		t.Fatal("verbose log lacks the app output")
	}
}

func TestImagesArePulledBeforeAnythingStarts(t *testing.T) {
	eng := &fakeEngine{running: true}
	res := (&Runner{WorkDir: t.TempDir(), Source: good(), Engine: eng, Helpers: []string{"h"}}).Run(context.Background(), appDrill())
	if res.Status != model.Pass {
		t.Fatalf("%+v", res)
	}
	if got := strings.Join(eng.calls[:3], ","); got != "pull h,pull img,start app" {
		t.Fatal(got)
	}
}

func TestNoEngineIsError(t *testing.T) {
	if res := (&Runner{WorkDir: t.TempDir(), Source: good()}).Run(context.Background(), appDrill()); res.Status != model.Error {
		t.Fatalf("%+v", res)
	}
}

func TestCleanLeavesForeignFoldersAlone(t *testing.T) {
	work := t.TempDir()
	for _, d := range []string{"ours", "theirs"} {
		if err := os.Mkdir(filepath.Join(work, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(work, "ours", marker), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Clean(context.Background(), work, nil); err != nil {
		t.Fatal(err)
	}
	left, _ := os.ReadDir(work)
	if len(left) != 1 || left[0].Name() != "theirs" {
		t.Fatalf("%v", left)
	}
}

func TestLockIsExclusive(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	work := t.TempDir()
	unlock, err := Lock(work)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Lock(work); err == nil {
		t.Fatal("second lock succeeded")
	}
	if _, err := Lock(t.TempDir()); err == nil {
		t.Fatal("another work folder must not bypass the lock")
	}
	unlock()
	again, err := Lock(work)
	if err != nil {
		t.Fatal(err)
	}
	again()
}

func gz(s string) string {
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	_, _ = w.Write([]byte(s))
	w.Close()
	return b.String()
}

func TestUnpack(t *testing.T) {
	filler := strings.Repeat("INSERT INTO t VALUES (1);\n", 5000)
	pg := "--\n-- PostgreSQL database dump\n--\n" + filler
	whole := pg + "--\n-- PostgreSQL database dump complete\n--\n"
	my := "-- MariaDB dump 10.19\n" + filler
	cases := []struct {
		name, body string
		limit      int64
		custom     bool
		want       model.Status
	}{
		{"whole", whole, 1 << 30, false, model.Pass},
		{"whole gzip", gz(whole), 1 << 30, false, model.Pass},
		{"cut-off sql", pg, 1 << 30, false, model.Fail},
		{"cut-off gzip", gz(whole)[:200], 1 << 30, false, model.Fail},
		{"mysql whole", my + "-- Dump completed on 2026-01-01\n", 1 << 30, false, model.Pass},
		{"mysql cut off", my, 1 << 30, false, model.Fail},
		{"no known header", filler, 1 << 30, false, model.Pass},
		{"custom", "PGDMPxyz", 1 << 30, true, model.Pass},
		{"empty", "", 1 << 30, false, model.Fail},
		{"empty gzip", gz(""), 1 << 30, false, model.Fail},
		{"zstd", "\x28\xb5\x2f\xfdxxxx", 1 << 30, false, model.Error},
		{"too big", gz(whole), 100, false, model.Error},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			src := filepath.Join(dir, "src")
			if err := os.WriteFile(src, []byte(c.body), 0o600); err != nil {
				t.Fatal(err)
			}
			custom, err := unpack(src, filepath.Join(dir, "dst"), c.limit)
			got := model.Pass
			var o *outcome
			if errors.As(err, &o) {
				got = o.status
			} else if err != nil {
				t.Fatal(err)
			}
			if got != c.want || custom != c.custom {
				t.Fatalf("got %s custom=%v (%v)", got, custom, err)
			}
		})
	}
}

func TestLoadErrors(t *testing.T) {
	n, first := loadErrors(strings.Join([]string{
		`psql:/tmp/x:12: ERROR:  role "app" does not exist`,
		`psql:/tmp/x:13: ERROR:  current user cannot be dropped`,
		`psql:/tmp/x:14: NOTICE:  table "error" does not exist, skipping`,
		`psql:/tmp/x:15: ERROR:  duplicate key value: Key (email)=(someone@example.com) already exists.`,
		`ERROR 1062 (23000) at line 9: Duplicate entry 'someone@example.com' for key 'x'`,
		`pg_restore: error: could not read from input file: end of file`,
	}, "\n"))
	if n != 3 {
		t.Fatalf("counted %d", n)
	}
	if strings.Contains(first, "someone") {
		t.Fatalf("row contents leaked: %s", first)
	}
	if n, _ := loadErrors("SET\n\n"); n != 0 {
		t.Fatal(n)
	}
}
