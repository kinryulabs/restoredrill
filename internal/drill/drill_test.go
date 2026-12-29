package drill

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kinryulabs/undisaster/internal/disk"
	"github.com/kinryulabs/undisaster/internal/model"
	"github.com/kinryulabs/undisaster/internal/source"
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
	calls      []string
	running    bool
	execErr    error
	startErr   error
	httpErr    error
	httpStatus int
	execWaits  bool
	oom        bool
	execOut    string
	cleanCtx   error
}

func (e *fakeEngine) log(s string)    { e.calls = append(e.calls, s) }
func (e *fakeEngine) Name() string    { return "fake" }
func (e *fakeEngine) Storage() string { return "/" }
func (e *fakeEngine) Start(_ context.Context, _ string, s model.Service, b map[string]string) (string, error) {
	e.log("start " + s.Name)
	return "id-" + s.Name, e.startErr
}
func (e *fakeEngine) Running(context.Context, string) (bool, error) {
	return e.running, nil
}
func (e *fakeEngine) OutOfMemory(context.Context, string) bool { return e.oom }
func (e *fakeEngine) Exec(ctx context.Context, _ string, argv []string, _ []byte) (string, error) {
	if e.execWaits {
		<-ctx.Done()
		return "", ctx.Err()
	}
	if e.execErr != nil {
		return "", e.execErr
	}
	e.log("exec " + argv[0])
	return e.execOut + "\nexit=0\n", nil
}
func (e *fakeEngine) ExecTo(ctx context.Context, id string, argv []string, stdin []byte, w io.Writer) error {
	out, err := e.Exec(ctx, id, argv, stdin)
	if _, end, ok := strings.Cut(string(stdin), "SELECT '"); ok { // as a real client answers
		mark, _, _ := strings.Cut(end, "'")
		out += "\x00" + mark + "\x00"
	}
	_, _ = io.WriteString(w, out)
	return err
}
func (e *fakeEngine) CopyIn(context.Context, string, string, string) error { return nil }
func (e *fakeEngine) HTTP(context.Context, string, model.HTTPProbe) (int, string, error) {
	if e.httpErr != nil {
		return 0, "", e.httpErr
	}
	if e.httpStatus != 0 {
		return e.httpStatus, "", nil
	}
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
	res := (&Runner{WorkDir: t.TempDir(), Source: good(), Engine: &fakeEngine{execErr: errors.New("it is not running")}, Log: &log}).Run(context.Background(), appDrill())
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

func TestDatabaseIsCheckedBeforeTheAppStarts(t *testing.T) {
	d := appDrill()
	db := d.Loaded.Services[0]
	db.Name, db.Mounts = "db", nil
	db.Load = &model.Load{Engine: "postgres", Dump: "a", Database: "x", User: "x"}
	d.Loaded.Services = []model.Service{db, d.Loaded.Services[0]}
	d.Loaded.Checks = []model.Check{
		{Type: "exec", Name: "app works", Service: "app", Command: []string{"app-test"}},
		{Type: "sql", Name: "rows", Service: "db", Query: "select 1"},
	}
	eng := &fakeEngine{running: true, execOut: "1"}
	src := good()
	src.files["a"] = "-- PostgreSQL database dump\n--\n-- PostgreSQL database dump complete\n--\n"
	res := (&Runner{WorkDir: t.TempDir(), Source: src, Engine: eng}).Run(context.Background(), d)
	if res.Status != model.Pass {
		t.Fatalf("%+v", res)
	}
	want := "pull img,pull img,start db,exec true,exec sh,exec sh,start app,exec true,exec app-test,cleanup"
	if got := strings.Join(eng.calls, ","); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestSummaryNamesTheCheck(t *testing.T) {
	src := good()
	src.files = map[string]string{"b": ""}
	res := (&Runner{WorkDir: t.TempDir(), Source: src}).Run(context.Background(), filesDrill())
	if !strings.Contains(res.Summary, "(Check: a is there)") {
		t.Fatal(res.Summary)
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
	work := t.TempDir()
	unlock, err := Lock(work)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Lock(work); err == nil {
		t.Fatal("second lock succeeded")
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

func pack(t *testing.T, tool, s string) string {
	t.Helper()
	cmd := exec.Command(tool, "--stdout")
	cmd.Stdin = strings.NewReader(s)
	out, err := cmd.Output()
	if err != nil {
		t.Skipf("%s: %v", tool, err)
	}
	return string(out)
}

func TestShrunk(t *testing.T) {
	size := func(files, bytes int64) *model.Result {
		return &model.Result{RestoredFiles: files, RestoredBytes: bytes}
	}
	pct := func(n int64) *int64 { return &n }
	for _, c := range []struct {
		name        string
		before, now *model.Result
		limit       *int64
		want        model.Status // "" for no check
	}{
		{"first drill", nil, size(1, 1), nil, ""},
		{"same", size(100, 5e6), size(100, 5e6), nil, model.Pass},
		{"grown", size(100, 5e6), size(900, 5e9), nil, model.Pass},
		{"a little less", size(100, 5e6), size(90, 3e6), nil, model.Pass},
		{"far fewer bytes", size(100, 5e6), size(100, 2e6), nil, model.Fail},
		{"far fewer files", size(100, 5e6), size(40, 5e6), nil, model.Fail},
		{"tiny", size(3, 5000), size(1, 10), nil, model.Pass},
		{"stricter", size(100, 5e6), size(90, 5e6), pct(5), model.Fail},
		{"switched off", size(100, 5e6), size(0, 0), pct(100), ""},
	} {
		got, ok := shrunk(model.Drill{MaxShrink: c.limit}, c.before, c.now)
		if got.Status != c.want || ok != (c.want != "") {
			t.Errorf("%s: %q %v: %s", c.name, got.Status, ok, got.Detail)
		}
	}
}

// An app that needs more memory than it gets says nothing about the backup.
func TestOutOfMemoryIsNotTheBackup(t *testing.T) {
	d := appDrill()
	for _, e := range []*fakeEngine{{oom: true, execErr: errors.New("it is not running")}, {oom: true}} {
		res := (&Runner{WorkDir: t.TempDir(), Source: good(), Engine: e}).Run(context.Background(), d)
		if res.Status != model.Error || !strings.Contains(res.Summary, "memory") {
			t.Errorf("%s: %s", res.Status, res.Summary)
		}
	}
}

func TestFullDiskStopsTheDrill(t *testing.T) {
	res := (&Runner{WorkDir: t.TempDir(), Source: good(), Engine: &fakeEngine{running: true, execWaits: true},
		guardEvery: time.Millisecond, diskFree: func(string) (int64, error) { return 1e6, nil }}).Run(context.Background(), appDrill())
	if res.Status != model.Error || !strings.Contains(res.Summary, "disk was filling up") {
		t.Errorf("%s: %s", res.Status, res.Summary)
	}
}

func TestProgressOfLongRestore(t *testing.T) {
	defer func(d time.Duration) { watchEvery = d }(watchEvery)
	watchEvery = 5 * time.Millisecond
	src := good()
	src.onRestore = func() { time.Sleep(60 * time.Millisecond) }
	var steps bytes.Buffer
	(&Runner{WorkDir: t.TempDir(), Source: src, Engine: &fakeEngine{running: true}, Steps: &steps}).Run(context.Background(), appDrill())
	if !strings.Contains(steps.String(), "still restoring") {
		t.Errorf("no progress in:\n%s", steps.String())
	}
}

func TestUnpack(t *testing.T) {
	filler := strings.Repeat("INSERT INTO t VALUES (1);\n", 5000)
	pg := "--\n-- PostgreSQL database dump\n--\n" + filler // as pg_dump writes it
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
		{"zeros in the middle", strings.Replace(whole, "VALUES (1)", "VALUES (\x00\x00", 1), 1 << 30, false, model.Fail},
		{"UTF-16", "\xff\xfe-\x00-\x00\n\x00", 1 << 30, false, model.Error},
		{"no SQL that we know", "abc\x00def", 1 << 30, false, model.Error},
		{"cut-off sql", pg, 1 << 30, false, model.Fail},
		{"cut-off gzip", gz(whole)[:200], 1 << 30, false, model.Fail},
		{"mysql whole", my + "-- Dump completed on 2026-01-01\n", 1 << 30, false, model.Pass},
		{"mysql cut off", my, 1 << 30, false, model.Fail},
		{"no known header", filler, 1 << 30, false, model.Pass},
		{"custom", "PGDMPxyz", 1 << 30, true, model.Pass},
		{"empty", "", 1 << 30, false, model.Fail},
		{"empty gzip", gz(""), 1 << 30, false, model.Fail},
		{"zstd", pack(t, "zstd", whole), 1 << 30, false, model.Pass},
		{"xz", pack(t, "xz", whole), 1 << 30, false, model.Pass},
		{"zstd of a cut-off dump", pack(t, "zstd", pg), 1 << 30, false, model.Fail},
		{"cut-off zstd", pack(t, "zstd", whole)[:40], 1 << 30, false, model.Fail},
		{"too big zstd", pack(t, "zstd", whole), 100, false, model.Error},
		{"tar", strings.Repeat("x", 257) + "ustar" + strings.Repeat("x", 500), 1 << 30, false, model.Error},
		{"too big", gz(whole), 100, false, model.Error},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			src := filepath.Join(dir, "src")
			if err := os.WriteFile(src, []byte(c.body), 0o600); err != nil {
				t.Fatal(err)
			}
			d, err := unpack(context.Background(), src, filepath.Join(dir, "dst"), c.limit)
			got := model.Pass
			var o *outcome
			if errors.As(err, &o) {
				got = o.status
			} else if err != nil {
				t.Fatal(err)
			}
			if got != c.want || d.custom != c.custom {
				t.Fatalf("got %s custom=%v (%v)", got, d.custom, err)
			}
		})
	}
}

func TestDumpEnd(t *testing.T) {
	const head, end = "--\n-- PostgreSQL database dump\n--\n", "--\n-- PostgreSQL database dump complete\n--\n"
	const my, myEnd = "-- MySQL dump 10.13\n", "-- Dump completed on 2026-01-02  3:04:05\n"
	const roles, rolesEnd = "--\n-- PostgreSQL database cluster dump\n", "--\n-- PostgreSQL database cluster dump complete\n--\n"
	long := strings.Repeat("INSERT INTO t VALUES (1);\n", 5000)
	for _, c := range []struct {
		name, body string
		whole      bool // not failed
		unmarked   bool
	}{
		{"plain", head + "x\n" + end, true, false},
		{"unrestrict after it", head + end + "\n\\unrestrict abc\n\n", true, false},
		{"windows line ends", strings.ReplaceAll(head+"x\n"+end, "\n", "\r\n"), true, false},
		{"the words in a row", head + "COPY t FROM stdin;\n1\t-- PostgreSQL database dump complete", false, false},
		{"more after it", head + end + "COPY t FROM stdin;\n1\n", false, false},
		{"mysql", my + "x\n-- Dump completed on 2026-01-02  3:04:05\n", true, false},
		{"no header", "CREATE TABLE t (x int);\n", true, true},
		{"roles, then a database", roles + long + rolesEnd + head + long + end, true, false},
		{"a database, then roles", head + long + end + roles + long + rolesEnd, true, false},
		{"a whole server, cut off after a database", roles + long + head + long + end, false, false},
		{"a database cut off, then roles", head + long + roles + long + rolesEnd, false, false},
		{"a whole server", roles + head + long + end + head + long + end + rolesEnd, true, false},
		{"a whole server, one database cut off", roles + head + long + head + long + end + rolesEnd, false, false},
		{"roles, a database cut off, and another", roles + rolesEnd + head + long + head + long + end, false, false},
		{"a database cut off, and another", head + long + head + long + end, false, false},
		{"two databases", head + long + end + head + long + end, true, false},
		{"statements around it", "SET autocommit=0;\n" + my + long + myEnd + "COMMIT;\n", true, false},
		{"a grant after it", head + long + end + "GRANT SELECT ON t TO x;", true, false},
		{"no line break at the end", my + long + "-- Dump completed", true, false},
		{"a table that holds a dump", head + "INSERT INTO t VALUES ('" + head + "x\n" + end + "');\n" + end, true, false},
		{"a psql command after it", head + long + end + "\\echo done\n", true, false},
		{"a row that ends with the start of another dump", head + "COPY t FROM stdin;\n1\tbroken: -- MySQL dump 10.13  Distrib 8.0.36, for Linux (x86_64)\n\\.\n" + end, true, false},
		{"zip", "PK\x03\x04abc" + head + end, false, true},
		{"zeros", strings.Repeat("\x00", 9000), false, false},
		{"two by mysqldump", my + long + myEnd + my + long + myEnd, true, false},
		{"two by mysqldump, the first cut off", my + long + my + long + myEnd, false, false},
	} {
		dir := t.TempDir()
		src := filepath.Join(dir, "src")
		if err := os.WriteFile(src, []byte(c.body), 0o600); err != nil {
			t.Fatal(err)
		}
		d, err := unpack(context.Background(), src, filepath.Join(dir, "dst"), 1<<30)
		if c.name == "zip" {
			if got := statusOf(t, err); got != model.Error {
				t.Errorf("zip: %s", got)
			}
			continue
		}
		if (err == nil) != c.whole || d.unmarked != c.unmarked {
			t.Errorf("%s: %+v, %v", c.name, d, err)
		}
		if c.name == "mysql" && d.made.Format("2006-01-02") != "2026-01-02" {
			t.Errorf("made %s", d.made)
		}
	}
}

// Only what a dump tries to drop may be missing.
func TestCleanDump(t *testing.T) {
	file := filepath.Join(t.TempDir(), "dump")
	body := "ALTER TABLE ONLY public.a DROP CONSTRAINT a_pkey;\nDROP TABLE public.a;\n" + strings.Repeat("x", 100_000) + "\nINSERT INTO b VALUES (1);\nSELECT pg_catalog.lo_unlink('16611');\n"
	if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	drops := func(l map[int]bool) (map[int]bool, error) { return dropLines(context.Background(), file, l) }
	const at = "psql:/tmp/x:%d: ERROR:  relation \"public.a\" does not exist\n"
	if err := judgeLoad(fmt.Sprintf(at+at+"\nexit=0\n", 1, 2), "", drops); err != nil {
		t.Errorf("drops: %v", err)
	}
	if err := judgeLoad("psql:/tmp/x:5: ERROR:  large object 16611 does not exist\n\nexit=0\n", "", drops); err != nil {
		t.Errorf("large object: %v", err)
	}
	view := filepath.Join(t.TempDir(), "view")
	if err := os.WriteFile(view, []byte("CREATE OR REPLACE VIEW app.v AS\nSELECT\n    NULL::integer AS id,\n    NULL::app.status AS status;\nALTER TABLE ONLY _timescaledb_catalog.chunk DROP CONSTRAINT x;\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{`4: ERROR:  schema "app" does not exist`, `5: ERROR:  relation "_timescaledb_catalog.chunk" does not exist`} {
		if err := judgeLoad("psql:/tmp/x:"+line+"\n\nexit=0\n", "", func(l map[int]bool) (map[int]bool, error) { return dropLines(context.Background(), view, l) }); err != nil {
			t.Errorf("%s: %v", line, err)
		}
	}
	for _, says := range []string{"cannot drop a template database", "cannot drop extension postgis because other objects depend on it",
		"operator does not exist: text public.=== text", `operator class "public.revint" does not exist for access method "btree"`} {
		if err := judgeLoad("psql:/tmp/x:2: ERROR:  "+says+"\n\nexit=0\n", "", drops); err != nil {
			t.Errorf("%s: %v", says, err)
		}
	}
	if got := statusOf(t, judgeLoad(fmt.Sprintf(at+at+"\nexit=0\n", 2, 4), "", drops)); got != model.Fail {
		t.Errorf("insert: %s", got)
	}
}

func TestJudgeLoad(t *testing.T) {
	cases := []struct {
		name, out string
		want      model.Status
		version   string
	}{
		{name: "extension missing", out: "ERROR:  extension \"vector\" is not available\nERROR:  type \"vector\" does not exist\n\nexit=0\n", want: model.Error},
		{name: "library not loaded at the start", out: "server=18.1\nERROR:  unrecognized configuration parameter \"cron.database_name\"\nERROR:  extension \"pg_cron\" does not exist\n\nexit=0\n", want: model.Error, version: "18"},
		{name: "library not loaded, and its comment", out: "server=18.1\nERROR:  pgaudit must be loaded via shared_preload_libraries\nERROR:  extension \"pgaudit\" does not exist\n\nexit=0\n", want: model.Error, version: "18"},
		{name: "schema of the image", out: "server=18.1\nERROR:  schema \"tiger\" already exists\n\nexit=0\n", want: model.Pass, version: "18"},
		{name: "a language is missing", out: "server=17.1\nERROR:  could not create locale \"de_DE.utf8\": No such file or directory\nERROR:  collation \"public.german\" does not exist\n\nexit=0\n", want: model.Error, version: "17"},
		{name: "a language is missing for an index", out: "server=17.1\nERROR:  collation \"en_US\" for encoding \"UTF8\" does not exist\n\nexit=0\n", want: model.Error, version: "17"},
		{name: "a language with a variant is missing", out: "server=17.1\nERROR:  collation \"ca_ES@valencia\" for encoding \"UTF8\" does not exist\n\nexit=0\n", want: model.Error, version: "17"},
		{name: "a language of plain letters is missing", out: "server=17.1\nERROR:  collation \"C.UTF-8\" for encoding \"UTF8\" does not exist\n\nexit=0\n", want: model.Error, version: "17"},
		{name: "an extension left out of the dump", out: "server=17.1\nERROR:  operator class \"public.gin_trgm_ops\" does not exist for access method \"gin\"\n\nexit=0\n", want: model.Fail, version: "17"},
		{name: "a sort order is lost", out: "server=17.1\nERROR:  collation \"public.german\" for encoding \"UTF8\" does not exist\n\nexit=0\n", want: model.Fail, version: "17"},
		{name: "rows of another server", out: "server=17.1\nERROR:  could not connect to server \"far\"\nDETAIL:  connection to server at \"10.0.0.9\", port 5432 failed: FATAL:  no\n\nexit=0\n", want: model.Pass, version: "17"},
		{name: "a view of another database", out: "ERROR 1146 (42S02) at line 9: Table 'other.cust' doesn't exist\nserver=11.8.9-MariaDB\nhas=shop\n\nexit=1\n", want: model.Error, version: "MariaDB 11.8"},
		{name: "a view of a lost table", out: "ERROR 1146 (42S02) at line 9: Table 'shop.cust' doesn't exist\nserver=11.8.9-MariaDB\nhas=shop\n\nexit=1\n", want: model.Fail, version: "MariaDB 11.8"},
		{name: "encrypted tables", out: "ERROR 3185 (HY000) at line 9: Can't find master key from keyring\nserver=8.4.7\n\nexit=1\n", want: model.Error, version: "MySQL 8.4"},
		{name: "a chunk of TimescaleDB is lost", out: "server=17.1\npsql:/x:9: ERROR:  relation \"_timescaledb_internal._hyper_1_9_chunk\" does not exist\n\nexit=0\n", want: model.Fail, version: "17"},
		{name: "another TimescaleDB", out: "server=17.1\npsql:/x:9: ERROR:  column \"schema_name\" of relation \"chunk\" does not exist\n\nexit=0\n", want: model.Error, version: "17"},
		{name: "older MySQL, a new rule", out: "server=8.4.7\nERROR 6125 (HY000) at line 40: Failed to add the foreign key constraint\n\nexit=1\n", want: model.Error, version: "MySQL 8.0"},
		{name: "older MySQL, no SQL", out: "server=8.4.7\nERROR 1064 (42000) at line 40: You have an error in your SQL syntax\n\nexit=1\n", want: model.Fail, version: "MySQL 8.0"},
		{name: "same MySQL", out: "server=8.4.7\nERROR 6125 (HY000) at line 40: Failed to add the foreign key constraint\n\nexit=1\n", want: model.Fail, version: "MySQL 8.4"},
		{name: "pg_dump's error is all there is", out: "server=17.12\npsql:/dump:1: ERROR:  syntax error at or near \"pg_dump\"\nLINE 1: pg_dump: error: connection to server at \"db\" failed: FATAL:  role\n        ^\n\nexit=0\n", want: model.Fail},
		{name: "older image, errors", out: "server=16.4 (Debian)\nERROR:  syntax error at or near \"NEW\"\n\nexit=0\n", want: model.Error, version: "18"},
		{name: "older image, clean", out: "server=16.4\n\nexit=0\n", want: model.Pass, version: "18"},
		{name: "same image, errors", out: "server=18.1\nERROR:  syntax error at or near \"NEW\"\n\nexit=0\n", want: model.Fail, version: "18"},
		{name: "custom from newer", out: "server=16.4\n;     Dumped from database version: 18.7\npg_restore: error: could not execute query: ERROR:  oops\n\nexit=1\n", want: model.Error},
		{name: "unknown parameter", out: "server=18.1\nERROR:  unrecognized parameter \"pg_attver\"\n\nexit=0\n", want: model.Error, version: "18"},
		{name: "unknown parameter and a real error", out: "server=18.1\nERROR:  unrecognized parameter \"pg_attver\"\nERROR:  relation \"x\" does not exist\n\nexit=0\n", want: model.Fail, version: "18"},
		{"newer MariaDB", "server=10.6.9-MariaDB\nERROR 1273 (HY000) at line 5: Unknown collation: 'x'\n\nexit=1\n", model.Error, "MariaDB 11.8"},
		{"same MariaDB", "server=11.8.9-MariaDB\nERROR 1273 (HY000) at line 5: Unknown collation: 'x'\n\nexit=1\n", model.Fail, "MariaDB 11.8"},
		{"another product", "server=8.4.1\nERROR 1273 (HY000) at line 5: Unknown collation: 'x'\n\nexit=1\n", model.Error, "MariaDB 11.8"},
		{"server unknown", "ERROR 1273 (HY000) at line 5: Unknown collation: 'x'\n\nexit=1\n", model.Error, "MariaDB 11.8"},
		{"shared memory", "psql:/tmp/x:9: ERROR:  could not resize shared memory segment \"/x\" to 9 bytes: No space left on device\n\nexit=0\n", model.Error, ""},
		{"full table", "ERROR 1114 (HY000) at line 9: The table 'x' is full\n\nexit=1\n", model.Error, ""},
		{"clean", "\nexit=0\n", model.Pass, ""},
		{"client missing", "sh: psql: not found\n\nexit=127\n", model.Error, ""},
		{"killed", "\nexit=137\n", model.Error, ""},
		{"no status", "", model.Error, ""},
		{"wrong database", "psql: error: connection to server on socket failed: FATAL:  database \"app\" does not exist\n\nexit=2\n", model.Error, ""},
		{"wrong role", "psql: error: FATAL:  role \"app\" does not exist\n\nexit=2\n", model.Error, ""},
		{"mysql wrong database", "ERROR 1049 (42000): Unknown database 'x'\n\nexit=1\n", model.Error, ""},
		{"mysql bad row", "ERROR 1062 (23000) at line 9: Duplicate entry 'secret' for key 'x'\n\nexit=1\n", model.Fail, ""},
		{"owner missing", "psql:/tmp/x:12: ERROR:  role \"app\" does not exist\n\nexit=0\n", model.Pass, ""},
		{"newer dump", "psql:/tmp/x:5: error: invalid command \\restrict\npsql:/tmp/x:9: ERROR:  unrecognized configuration parameter \"transaction_timeout\"\n\nexit=0\n", model.Pass, ""},
		{"table missing", "psql:/tmp/x:12: ERROR:  relation \"secret\" does not exist\n\nexit=0\n", model.Fail, ""},
		{"harmless text inside another error", "psql:/tmp/x:1: ERROR:  invalid input: \"role \"a\" does not exist\"\n\nexit=0\n", model.Fail, ""},
		{"pg_restore owners", "pg_restore: error: could not execute query: ERROR:  role \"app\" does not exist\nCommand was: X\npg_restore: warning: errors ignored on restore: 1\n\nexit=1\n", model.Pass, ""},
		{"pg_restore cut off", "pg_restore: error: could not read from input file: end of file\n\nexit=1\n", model.Fail, ""},
		{"unexplained status", "\nexit=3\n", model.Error, ""},
		{"image too old", "pg_restore: error: unsupported version (1.16) in file header\n\nexit=1\n", model.Error, ""},
		{"notice", "psql:/tmp/x:14: NOTICE:  table \"error\" does not exist, skipping\n\nexit=0\n", model.Pass, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := statusOf(t, judgeLoad(c.out, c.version, nil)); got != c.want {
				t.Fatalf("got %s, want %s", got, c.want)
			}
			if err := judgeLoad(c.out, c.version, nil); err != nil && strings.Contains(err.Error(), "secret") {
				t.Fatalf("row contents leaked: %v", err)
			}
		})
	}
}

func statusOf(t *testing.T, err error) model.Status {
	t.Helper()
	var o *outcome
	switch {
	case err == nil:
		return model.Pass
	case errors.As(err, &o):
		return o.status
	}
	t.Fatal(err)
	return ""
}

func TestDumpThatIsAPipeDoesNotHang(t *testing.T) {
	root := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(root, "d.sql"), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := findDump(context.Background(), root, "d.sql", filepath.Join(t.TempDir(), "x"))
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("accepted a pipe")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("hung")
	}
}

func TestNestedMountsAreRefused(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "app/db"), 0o755); err != nil {
		t.Fatal(err)
	}
	svc := func(name, from string) model.Service {
		return model.Service{Name: name, Mounts: []model.Mount{{From: from, To: "/d"}}}
	}
	for _, order := range [][2]string{{"app", "app/db"}, {"app/db", "app"}} {
		_, err := prepare(context.Background(), t.TempDir(), root, []model.Service{svc("a", order[0]), svc("b", order[1])})
		if statusOf(t, err) != model.Error {
			t.Fatalf("%v accepted", order)
		}
	}
	if _, err := prepare(context.Background(), t.TempDir(), root, []model.Service{svc("a", "app"), svc("b", "app")}); err != nil {
		t.Fatal(err)
	}
}

func TestAppThatStopsLaterFails(t *testing.T) {
	eng := &fakeEngine{} // answers once, and is gone after that
	res := (&Runner{WorkDir: t.TempDir(), Source: good(), Engine: eng}).Run(context.Background(), appDrill())
	if res.Status != model.Fail {
		t.Fatalf("%+v", res)
	}
}

func TestReadinessTroubleIsNotBlamedOnTheBackup(t *testing.T) {
	http := appDrill()
	http.Loaded.Services[0].Ready = model.Probe{HTTP: &model.HTTPProbe{URL: "http://app/"}, Timeout: model.Duration(time.Millisecond)}
	for _, c := range []struct {
		name string
		d    model.Drill
		eng  *fakeEngine
		want model.Status
	}{
		{"helper broken", http, &fakeEngine{running: true, httpErr: fmt.Errorf("x: %w", model.ErrEngine)}, model.Error},
		{"app silent", http, &fakeEngine{running: true, httpErr: errors.New("refused")}, model.Error},
		{"app answers wrongly", http, &fakeEngine{running: true, httpStatus: 500}, model.Fail},
		{"slow command", appDrill(), &fakeEngine{running: true, execWaits: true}, model.Error},
	} {
		if res := (&Runner{WorkDir: t.TempDir(), Source: good(), Engine: c.eng}).Run(context.Background(), c.d); res.Status != c.want {
			t.Errorf("%s: %+v", c.name, res)
		}
	}
}

func TestFutureSnapshotIsNotProof(t *testing.T) {
	src, d := good(), filesDrill()
	src.snap.Time, d.MaxAge = time.Now().Add(48*time.Hour), model.Duration(time.Hour)
	if res := (&Runner{WorkDir: t.TempDir(), Source: src}).Run(context.Background(), d); res.Status != model.Error {
		t.Fatalf("%+v", res)
	}
}

func TestMain(m *testing.M) {
	settle = 10 * time.Millisecond
	os.Exit(m.Run())
}

func TestDrillsDoNotCountOnTheSameSpace(t *testing.T) {
	dir := t.TempDir()
	free, err := disk.Free(dir)
	if err != nil || free < 3*disk.Margin {
		t.Skip("too little space on this machine to tell")
	}
	most := (free - disk.Margin) * 2 / 3
	b := &Budget{}
	if err := b.claim("a", dir, most); err != nil {
		t.Fatal(err)
	}
	if err := b.claim("b", dir, most); !errors.Is(err, disk.ErrFull) {
		t.Errorf("a second drill was promised the same space: %v", err)
	}
	b.free("a")
	if err := b.claim("b", dir, most); err != nil {
		t.Errorf("the space was not given back: %v", err)
	}
}

// A dump that grows in the backup folder is not broken, only not finished.
func TestDumpStillWritten(t *testing.T) {
	for _, tc := range []struct {
		name string
		age  time.Duration // of the dump when it was copied
		grew bool
		want model.Status
	}{
		{"old", time.Hour, false, model.Fail},
		{"old, and has grown since", time.Hour, true, model.Error},
		{"changed a moment before", time.Minute, false, model.Error},
	} {
		src, copied := t.TempDir(), t.TempDir()
		began := time.Now()
		then := began.Add(-tc.age)
		for _, dir := range []string{src, copied} {
			file := filepath.Join(dir, "a.sql")
			if err := errors.Join(os.WriteFile(file, []byte("x"), 0o600), os.Chtimes(file, then, then)); err != nil {
				t.Fatal(err)
			}
		}
		if tc.grew {
			if err := os.WriteFile(filepath.Join(src, "a.sql"), []byte("xy"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		d := model.Drill{Source: model.SourceSpec{Type: "dir", Path: src}}
		services := []model.Service{{Load: &model.Load{Dump: "*.sql"}}}
		if got := statusOf(t, stillWritten(d, &tree{root: copied, began: began}, services, failed("c", "cut off"))); got != tc.want {
			t.Errorf("%s: %s", tc.name, got)
		}
	}
}

// Wherever the first of two dumps stops, the file must not count as complete.
func TestTwoDumpsCutAnywhere(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	for _, name := range []string{"two-tables.pg.sql", "two-tables.mysql.sql"} {
		dump := read(name)
		first := strings.Index(dump, "CREATE TABLE")
		last := strings.LastIndex(dump, "omplete")
		for at := first; at < last; at++ {
			m := &markLines{}
			_, _ = io.WriteString(m, dump[:at]+dump)
			m.end()
			if m.ended() && !m.open() {
				t.Errorf("%s: cut at %d, after %q", name, at, dump[max(0, at-60):at])
			}
		}
		m := &markLines{}
		_, _ = io.WriteString(m, dump+dump)
		m.end()
		if !m.ended() || m.open() {
			t.Errorf("%s twice: %+v", name, m)
		}
	}
}
