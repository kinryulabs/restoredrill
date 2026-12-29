package check

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kinryulabs/undisaster/internal/disk"
	"github.com/kinryulabs/undisaster/internal/model"
)

var snapTime = time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)

type fakeEngine struct {
	model.Engine // panics on anything not faked
	exec         func(argv []string, stdin string) (string, error)
	http         func(p model.HTTPProbe) (int, string, error)
	stopped      bool
	noMark       bool
}

func (f *fakeEngine) Exec(_ context.Context, id string, argv []string, stdin []byte) (string, error) {
	return f.exec(argv, string(stdin))
}

var markText = regexp.MustCompile(`SELECT '(\w+)';\n\\q\n$`)

// ExecTo adds the end mark that a real client would return.
func (f *fakeEngine) ExecTo(_ context.Context, id string, argv []string, stdin []byte, w io.Writer) error {
	out, err := f.exec(argv, string(stdin))
	if m := markText.FindSubmatch(stdin); m != nil && err == nil && !f.noMark {
		end := "\n"
		if id == "c1" {
			end = "\x00"
		}
		if out != "" && !strings.HasSuffix(out, end) {
			out += end
		}
		out += string(m[1]) + end
	}
	if _, werr := io.WriteString(w, out); werr != nil && err == nil {
		err = werr
	}
	return err
}
func (f *fakeEngine) HTTP(_ context.Context, _ string, p model.HTTPProbe) (int, string, error) {
	return f.http(p)
}
func (f *fakeEngine) Running(context.Context, string) (bool, error) { return !f.stopped, nil }

type exitError int

func (e exitError) Error() string { return fmt.Sprintf("exit status %d", int(e)) }
func (e exitError) ExitCode() int { return int(e) }

func newEnv(t *testing.T) *model.Env {
	t.Helper()
	root := filepath.Join(t.TempDir(), "data")
	must(t, os.Mkdir(root, 0o755))
	return &model.Env{
		RunID: "run", Root: root, Snapshot: model.Snapshot{ID: "s", Time: snapTime},
		Services: map[string]model.Service{
			"pg":    {Name: "pg", Load: &model.Load{Engine: "postgres", User: "app", Database: "appdb", Password: "hunter2"}},
			"my":    {Name: "my", Load: &model.Load{Engine: "mysql", User: "app", Database: "appdb", Password: "hunter2"}},
			"plain": {Name: "plain"},
		},
		Containers: map[string]string{"pg": "c1", "my": "c2", "plain": "c3"},
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func put(t *testing.T, env *model.Env, rel, body string, mod time.Time) string {
	t.Helper()
	p := filepath.Join(env.Root, rel)
	must(t, os.MkdirAll(filepath.Dir(p), 0o755))
	must(t, os.WriteFile(p, []byte(body), 0o644))
	must(t, os.Chtimes(p, mod, mod))
	return p
}

func link(t *testing.T, env *model.Env, target, rel string) {
	t.Helper()
	p := filepath.Join(env.Root, rel)
	must(t, os.MkdirAll(filepath.Dir(p), 0o755))
	must(t, os.Symlink(target, p))
}

func ptr(n int64) *int64 { return &n }

func want(t *testing.T, got model.CheckResult, status model.Status, detail string) {
	t.Helper()
	if got.Status != status || !strings.Contains(got.Detail, detail) {
		t.Fatalf("got %s %q, want %s containing %q", got.Status, got.Detail, status, detail)
	}
}

func run(env *model.Env, c model.Check) model.CheckResult {
	return Run(context.Background(), env, c)
}

func TestResolve(t *testing.T) {
	env := newEnv(t)
	old, recent := snapTime.Add(-48*time.Hour), snapTime
	put(t, env, "srv/app/x.txt", "x", old)
	put(t, env, "dumps/2026-01.sql", "x", old)
	put(t, env, "dumps/2026-02.sql", "x", recent)
	put(t, env, "dumps/.hidden.sql", "x", recent.Add(time.Hour))
	put(t, env, "ties/a.sql", "x", old)
	put(t, env, "ties/b.sql", "x", old)
	put(t, env, "odd/pic[1].jpg", "x", old)
	put(t, env, "odd/pic1.jpg", "x", old)
	put(t, env, "nested/a/db.sql", "x", recent)
	put(t, env, "nested/b/db.sql", "x", old)
	put(t, env, "nested/c/other", "x", recent)
	secret := filepath.Join(filepath.Dir(env.Root), "secret")
	must(t, os.WriteFile(secret, []byte("s"), 0o600))
	link(t, env, "/srv/app", "abs")
	link(t, env, "../srv/app/x.txt", "links/rel")
	link(t, env, "/abs/x.txt", "chain")
	link(t, env, secret, "esc-abs")
	link(t, env, "../../secret", "deep/esc-rel")
	link(t, env, "deep/esc-rel", "esc-chain")
	link(t, env, "loop2", "loop1")
	link(t, env, "loop1", "loop2")
	link(t, env, "/mnt/other-disk", "gone")
	link(t, env, "../../secret", "globs/a.sql")

	for _, tc := range []struct {
		pattern, want string
		err           error
	}{
		{"srv/app/x.txt", "srv/app/x.txt", nil},
		{"/srv/app/x.txt", "srv/app/x.txt", nil},
		{"/", "", nil},
		{".", "", nil},
		{"dumps/*.sql", "dumps/2026-02.sql", nil},
		{"dumps/.*.sql", "dumps/.hidden.sql", nil},
		{"ties/*.sql", "ties/b.sql", nil},
		{"odd/pic[1].jpg", "odd/pic[1].jpg", nil},
		{"odd/pic[0-9].jpg", "odd/pic1.jpg", nil},
		{"nested/*/db.sql", "nested/a/db.sql", nil},
		{"abs/x.txt", "srv/app/x.txt", nil},
		{"links/rel", "srv/app/x.txt", nil},
		{"chain", "srv/app/x.txt", nil},
		{"srv/../srv/app", "srv/app", nil},
		{"", "", errEmptyPath},
		{"..", "", ErrOutside},
		{"srv/../../secret", "", ErrOutside},
		{"esc-abs", "", ErrDangling},
		{"deep/esc-rel", "", ErrOutside},
		{"esc-chain", "", ErrOutside},
		{"globs/*.sql", "", ErrOutside},
		{"loop1", "", ErrDangling},
		{"gone/x", "", ErrDangling},
		{"nope", "", fs.ErrNotExist},
		{"dumps/*.gz", "", fs.ErrNotExist},
		{"srv/app/x.txt/y", "", fs.ErrNotExist},
		{strings.Repeat("n", 300), "", fs.ErrNotExist},
	} {
		got, err := Resolve(env.Root, tc.pattern)
		if !errors.Is(err, tc.err) || (tc.err == nil && err != nil) {
			t.Errorf("%q: error %v, want %v", tc.pattern, err, tc.err)
			continue
		}
		if err == nil && got != filepath.Join(env.Root, tc.want) {
			t.Errorf("%q: got %s", tc.pattern, got)
		}
		if err != nil && strings.Contains(err.Error(), env.Root) {
			t.Errorf("%q: error shows the host path: %v", tc.pattern, err)
		}
	}
	if _, err := Resolve(env.Root, "dumps/[a.sql"); err == nil {
		t.Error("bad glob accepted")
	}
}

func TestFiles(t *testing.T) {
	env := newEnv(t)
	put(t, env, "pics/a.jpg", "12345", snapTime.Add(-3*time.Hour))
	put(t, env, "pics/sub/b.jpg", "12345", snapTime.Add(-100*time.Hour))
	link(t, env, "/usr", "pics/usr")
	put(t, env, "old/a", "1", snapTime.Add(-100*time.Hour))
	put(t, env, "touched/a", "1", snapTime.Add(-100*time.Hour))
	put(t, env, "touched/log", "1", snapTime.Add(5*time.Hour))
	link(t, env, "/mnt/disk", "moved")
	must(t, os.Mkdir(filepath.Join(env.Root, "empty"), 0o755))
	must(t, os.MkdirAll(filepath.Join(env.Root, "hollow/sub"), 0o755))
	link(t, env, "/pics/a.jpg", "hollow/link")
	day := model.Duration(24 * time.Hour)

	for _, tc := range []struct {
		name   string
		c      model.Check
		status model.Status
		detail string
	}{
		{"all", model.Check{Path: "pics", MinFiles: 2, MinBytes: 10, Newest: day}, model.Pass, "Found 2 files, 10 bytes; the newest was changed 3 hours before"},
		{"single file", model.Check{Path: "pics/a.jpg", MinFiles: 1}, model.Pass, "1 file"},
		{"too few", model.Check{Path: "pics", MinFiles: 3}, model.Fail, "holds 2 files; at least 3 were"},
		{"too small", model.Check{Path: "pics", MinBytes: 11}, model.Fail, "at least 11 bytes"},
		{"too old", model.Check{Path: "old", Newest: day}, model.Fail, "4 days before the backup; the limit is 24 hours"},
		{"changed by the app", model.Check{Path: "touched", Newest: day}, model.Error, "during this drill"},
		{"empty", model.Check{Path: "empty"}, model.Fail, "There are no files in"},
		{"only folders and links", model.Check{Path: "hollow"}, model.Fail, "There are no files in"},
		{"empty with newest", model.Check{Path: "empty", Newest: day}, model.Fail, "no files"},
		{"missing", model.Check{Path: "nope"}, model.Fail, "does not contain"},
		{"link to another disk", model.Check{Path: "moved"}, model.Fail, "is a link"},
		{"outside", model.Check{Path: "../x"}, model.Fail, "outside"},
		{"no path", model.Check{}, model.Error, "which path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.c.Type = "files"
			want(t, run(env, tc.c), tc.status, tc.detail)
		})
	}

	t.Run("unreadable is not missing", func(t *testing.T) {
		if os.Getuid() == 0 {
			t.Skip("root reads everything")
		}
		dir := filepath.Dir(put(t, env, "locked/in/a", "1", snapTime))
		must(t, os.Chmod(dir, 0))
		defer os.Chmod(dir, 0o755)
		want(t, run(env, model.Check{Type: "files", Path: "locked"}), model.Error, "could not be read")
	})
	env.Snapshot.Time = time.Time{}
	want(t, run(env, model.Check{Type: "files", Path: "pics", Newest: day}), model.Error, "not known")
}

// makeDB runs statements against a new database in the restored tree and closes it.
func makeDB(t *testing.T, env *model.Env, rel string, stmts ...string) string {
	t.Helper()
	p := filepath.Join(env.Root, rel)
	must(t, os.MkdirAll(filepath.Dir(p), 0o755))
	db, err := sql.Open("sqlite", p)
	must(t, err)
	defer db.Close()
	for _, s := range stmts {
		_, err := db.Exec(s)
		must(t, err)
	}
	return p
}

func TestSQLite(t *testing.T) {
	env := newEnv(t)
	makeDB(t, env, "app.db",
		"CREATE TABLE f(id INTEGER PRIMARY KEY, at DATETIME, zat TEXT, n REAL)",
		"INSERT INTO f(at, zat, n) VALUES('2026-03-10 09:00:00', '2026-03-10T09:00:00Z', 2.5)",
		"CREATE TABLE none(x)")
	makeDB(t, env, "rule.db", "CREATE TABLE r(a INT CHECK (a > 5), b INT)", "PRAGMA ignore_check_constraints = 1", "INSERT INTO r VALUES (1, 2)")
	makeDB(t, env, "kind.db", "CREATE TABLE k(a TEXT)", "INSERT INTO k VALUES ('5')", "PRAGMA writable_schema=ON",
		"UPDATE sqlite_schema SET sql = 'CREATE TABLE k(a INT)'")
	makeDB(t, env, "bomb.db", "CREATE VIEW b AS SELECT hex(zeroblob(400000000)) AS x")
	makeDB(t, env, "blank.db", "CREATE TABLE x(y)", "DROP TABLE x")
	put(t, env, "zero.db", "", snapTime)
	put(t, env, "text.db", strings.Repeat("this is not a database ", 100), snapTime)
	must(t, os.Mkdir(filepath.Join(env.Root, "dir.db"), 0o755))
	link(t, env, "/app.db", "link.db")
	link(t, env, "../../../../../../../etc/passwd", "evil.db")

	stmts := []string{"CREATE TABLE t(a TEXT)", "CREATE INDEX i ON t(a)"}
	for i := range 300 {
		stmts = append(stmts, fmt.Sprintf("INSERT INTO t VALUES('%0200d')", i))
	}
	p := makeDB(t, env, "bad.db", stmts...)
	b, err := os.ReadFile(p)
	must(t, err)
	copy(b[len(b)/2:], strings.Repeat("\xff", 9000))
	must(t, os.WriteFile(p, b, 0o644))
	b, err = os.ReadFile(filepath.Join(env.Root, "app.db"))
	must(t, err)
	put(t, env, "cut.db", string(b[:5000]), snapTime)

	hours := func(n int) model.Duration { return model.Duration(time.Duration(n) * time.Hour) }
	for _, tc := range []struct {
		name   string
		c      model.Check
		status model.Status
		detail string
	}{
		{"intact", model.Check{Path: "app.db"}, model.Pass, "intact"},
		{"a rule that came after the row", model.Check{Path: "rule.db"}, model.Pass, "intact"},
		{"a value of another kind", model.Check{Path: "kind.db"}, model.Error, "another kind"},
		{"more than fits in memory", model.Check{Path: "bomb.db", Query: "SELECT x FROM b", Min: ptr(1)}, model.Error, ""},
		{"through a link", model.Check{Path: "link.db"}, model.Pass, "intact"},
		{"glob", model.Check{Path: "ap*.db"}, model.Pass, "intact"},
		{"count", model.Check{Path: "app.db", Query: "SELECT count(*) FROM f;  ", Min: ptr(1)}, model.Pass, "returned 1"},
		{"count too low", model.Check{Path: "app.db", Query: "SELECT count(*) FROM f", Min: ptr(1000)}, model.Fail, "returned 1; at least 1,000"},
		{"trailing comment", model.Check{Path: "app.db", Query: "SELECT count(*) FROM f -- all", Min: ptr(1)}, model.Pass, ""},
		{"decimal", model.Check{Path: "app.db", Query: "SELECT n FROM f", Min: ptr(2)}, model.Pass, "returned 2"},
		{"decimal too low", model.Check{Path: "app.db", Query: "SELECT n FROM f", Min: ptr(3)}, model.Fail, ""},
		{"pragma", model.Check{Path: "app.db", Query: "PRAGMA user_version", Min: ptr(0)}, model.Pass, ""},
		{"not a number", model.Check{Path: "app.db", Query: "SELECT zat FROM f", Min: ptr(1)}, model.Error, "number"},
		{"recent", model.Check{Path: "app.db", Query: "SELECT max(zat) FROM f", Newest: hours(4)}, model.Pass, "3 hours before the backup."},
		{"old", model.Check{Path: "app.db", Query: "SELECT max(zat) FROM f", Newest: hours(2)}, model.Fail, "3 hours before"},
		{"declared time keeps its lack of zone", model.Check{Path: "app.db", Query: "SELECT at FROM f", Newest: hours(4)}, model.Pass, "read as UTC"},
		{"old, no zone", model.Check{Path: "app.db", Query: "SELECT at FROM f", Newest: hours(2)}, model.Error, "no time zone"},
		{"null", model.Check{Path: "app.db", Query: "SELECT max(x) FROM none", Newest: hours(2)}, model.Fail, "found nothing"},
		{"no rows", model.Check{Path: "app.db", Query: "SELECT x FROM none"}, model.Fail, "found nothing"},
		{"two rows", model.Check{Path: "app.db", Query: "SELECT 1 UNION SELECT 2"}, model.Error, "more than one row"},
		{"two columns", model.Check{Path: "app.db", Query: "SELECT 1, 2"}, model.Error, "more than one column"},
		{"missing table", model.Check{Path: "app.db", Query: "SELECT 1 FROM gone"}, model.Error, "does not have"},
		{"bad query", model.Check{Path: "app.db", Query: "SELEC 1"}, model.Error, "not valid"},
		{"writing is refused", model.Check{Path: "app.db", Query: "DELETE FROM f"}, model.Error, ""},
		{"limit without query", model.Check{Path: "app.db", Min: ptr(1)}, model.Error, "no query"},
		{"zero bytes", model.Check{Path: "zero.db"}, model.Fail, "empty file"},
		{"no tables", model.Check{Path: "blank.db"}, model.Fail, "no tables"},
		{"not a database", model.Check{Path: "text.db"}, model.Fail, "damaged or encrypted"},
		{"folder", model.Check{Path: "dir.db"}, model.Fail, "not a file"},
		{"damaged", model.Check{Path: "bad.db"}, model.Fail, "damaged"},
		{"cut off", model.Check{Path: "cut.db"}, model.Fail, "damaged"},
		{"missing", model.Check{Path: "gone.db"}, model.Fail, "does not contain"},
		{"escape", model.Check{Path: "evil.db"}, model.Fail, "outside"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.c.Type = "sqlite"
			want(t, run(env, tc.c), tc.status, tc.detail)
		})
	}
	left, err := filepath.Glob(filepath.Join(filepath.Dir(env.Root), "sqlite-*"))
	must(t, err)
	if len(left) > 0 {
		t.Errorf("working copies left behind: %v", left)
	}
}

func TestSQLiteReadsLogAndLeavesTreeAlone(t *testing.T) {
	env := newEnv(t)
	live := filepath.Join(t.TempDir(), "live.db")
	db, err := sql.Open("sqlite", live)
	must(t, err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	for _, s := range []string{"PRAGMA journal_mode=WAL", "PRAGMA wal_autocheckpoint=0", "CREATE TABLE t(x)", "PRAGMA wal_checkpoint(TRUNCATE)", "INSERT INTO t VALUES(1),(2),(3)"} {
		_, err := db.Exec(s)
		must(t, err)
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		b, err := os.ReadFile(live + suffix)
		must(t, err)
		put(t, env, "live.db"+suffix, string(b), snapTime)
	}
	state := func() string {
		var s string
		must(t, filepath.WalkDir(filepath.Dir(env.Root), func(p string, d fs.DirEntry, err error) error {
			must(t, err)
			i, err := d.Info()
			must(t, err)
			if !d.IsDir() {
				b, _ := os.ReadFile(p)
				s += fmt.Sprintln(p, i.ModTime(), i.Mode(), string(b))
			}
			return nil
		}))
		return s
	}
	before := state()
	c := model.Check{Type: "sqlite", Path: "live.db", Query: "SELECT count(*) FROM t", Min: ptr(3)}
	want(t, run(env, c), model.Pass, "returned 3")
	if state() != before {
		t.Error("the restored tree was changed")
	}
	// The same check must notice a backup that left the log out.
	must(t, os.Remove(filepath.Join(env.Root, "live.db-wal")))
	want(t, run(env, c), model.Fail, "returned 0")

	link(t, env, "/live.db", "live.db-wal")
	want(t, run(env, c), model.Error, "could not be copied")
}

func TestSQL(t *testing.T) {
	const day = model.Duration(24 * time.Hour)
	for _, tc := range []struct {
		name, service, out string
		err                error
		c                  model.Check
		status             model.Status
		detail             string
	}{
		{"pg count", "pg", "1204\x00", nil, model.Check{Min: ptr(1)}, model.Pass, "1,204"},
		{"pg low", "pg", "0\x00", nil, model.Check{Min: ptr(1)}, model.Fail, "returned 0"},
		{"pg time", "pg", "2026-03-10 13:30:00.5+02\x00", nil, model.Check{Newest: day}, model.Pass, "29 minutes"},
		{"pg null", "pg", "\x00", nil, model.Check{Newest: day}, model.Fail, "found nothing"},
		{"pg no rows", "pg", "", nil, model.Check{}, model.Fail, "found nothing"},
		{"pg two rows", "pg", "1\x002\x00", nil, model.Check{}, model.Error, "more than one row"},
		{"pg two columns", "pg", "1\x1f2\x00", nil, model.Check{}, model.Error, "more than one column"},
		{"my count", "my", "7\n", nil, model.Check{Min: ptr(7)}, model.Pass, "returned 7"},
		{"my null", "my", "NULL\n", nil, model.Check{Newest: day}, model.Fail, "found nothing"},
		{"my two columns", "my", "1\t2\n", nil, model.Check{}, model.Error, "more than one column"},
		{"pg missing table", "pg", "", fmt.Errorf(`%w: ERROR: relation "password" does not exist`, exitError(3)), model.Check{}, model.Error, "does not have"},
		{"my missing table", "my", "", fmt.Errorf("%w: ERROR 1146: Table 'a.b' doesn't exist", exitError(1)), model.Check{}, model.Error, "does not have"},
		{"login", "my", "", fmt.Errorf("%w: Access denied for user", exitError(1)), model.Check{}, model.Error, "refused the login"},
		{"secret in error", "pg", "", fmt.Errorf("%w: odd: hunter2 row data", exitError(1)), model.Check{}, model.Error, "reported an error"},
		{"engine trouble is not the query's fault", "pg", "", fmt.Errorf("%w: syntax error in container config", exitError(125)), model.Check{}, model.Error, "client could not be run"},
		{"engine trouble without a status", "pg", "", errors.New("connection to the engine: password"), model.Check{}, model.Error, "client could not be run"},
		{"no client", "pg", "", exitError(127), model.Check{}, model.Error, "client was not found"},
		{"no load", "plain", "", nil, model.Check{}, model.Error, "does not set up a database"},
		{"unknown service", "nope", "", nil, model.Check{}, model.Error, "does not set up a database"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newEnv(t)
			env.Engine = &fakeEngine{exec: func(argv []string, stdin string) (string, error) {
				if strings.Contains(strings.Join(argv, " "), "hunter2") {
					t.Error("password in argv")
				}
				if !strings.HasPrefix(stdin, "hunter2\nSELECT 1\n;\n") || !markText.MatchString(stdin) {
					t.Errorf("stdin %q", stdin)
				}
				return tc.out, tc.err
			}}
			tc.c.Type, tc.c.Service, tc.c.Query = "sql", tc.service, " SELECT 1 ;\n"
			tc.c.Query = strings.TrimLeft(tc.c.Query, " ")
			got := run(env, tc.c)
			want(t, got, tc.status, tc.detail)
			if strings.Contains(got.Detail, "hunter2") {
				t.Error("secret in detail")
			}
		})
	}
	env := newEnv(t)
	env.Engine = &fakeEngine{stopped: true, exec: func([]string, string) (string, error) { return "", errors.New("gone") }}
	want(t, run(env, model.Check{Type: "sql", Service: "pg", Query: "SELECT 1"}), model.Error, "stopped running")
	want(t, run(env, model.Check{Type: "sql", Service: "pg"}), model.Error, "query")
}

// The scripts run for real here, with a stand-in client that reports what it was given.
func TestClientScripts(t *testing.T) {
	bin := t.TempDir()
	stub := `#!/bin/sh
for a; do printf '[%s]' "$a"; done
printf ' %s%s ' "$PGPASSWORD" "$MYSQL_PWD"
/bin/cat
`
	for _, name := range []string{"psql", "mysql"} {
		must(t, os.WriteFile(filepath.Join(bin, name), []byte(stub), 0o755))
	}
	for service, wanted := range map[string]string{
		"pg": "[-X][-q][-w][-A][-t][-0][-F][\x1f][-v][ON_ERROR_STOP=1][-U][app][-d][appdb][-f][-] p w\\n$x SELECT 1\n;\n",
		"my": "[--batch][--skip-column-names][--default-character-set=utf8mb4][--user=app][--database=appdb] p w\\n$x SELECT 1\n;\n",
	} {
		env := newEnv(t)
		env.Services[service].Load.Password = `p w\n$x`
		var got string
		env.Engine = &fakeEngine{exec: func(argv []string, stdin string) (string, error) {
			cmd := exec.Command("/bin/sh", argv[1:]...)
			cmd.Env = []string{"PATH=" + bin}
			cmd.Stdin = strings.NewReader(stdin)
			out, err := cmd.Output()
			got = markText.ReplaceAllString(string(out), "")
			return "1\x00", err
		}}
		run(env, model.Check{Type: "sql", Service: service, Query: "SELECT 1;"})
		if got != wanted {
			t.Errorf("%s:\n got %q\nwant %q", service, got, wanted)
		}
	}
}

func TestParseTime(t *testing.T) {
	at := time.Date(2026, 3, 10, 9, 30, 15, 0, time.UTC)
	for _, tc := range []struct {
		in    string
		want  time.Time
		slack time.Duration
	}{
		{"2026-03-10T09:30:15Z", at, 0},
		{"2026-03-10T11:30:15.000+02:00", at, 0},
		{"2026-03-10 11:30:15+02", at, 0},
		{"2026-03-10 15:00:15.000000+05:30", at, 0},
		{"2026-03-10 11:30:15 +0200", at, 0},
		{"2026-03-10 09:30:15 UTC", at, 0},
		{"2026-03-10 09:30:15 +0000 UTC", at, 0},
		{"2026-03-10 11:30:15 +0200 CEST m=+0.1", at, 0},
		{"2026-03-10 09:30:15", at, zoneSlack},
		{"2026-03-10T09:30:15.000", at, zoneSlack},
		{"2026-03-10 09:30", at.Truncate(time.Minute), zoneSlack},
		{"2026-03-10", at.Truncate(24 * time.Hour), zoneSlack + 24*time.Hour},
		{"20260310093015", at, zoneSlack},
		{fmt.Sprint(at.Unix()), at, 0},
		{fmt.Sprint(at.UnixMilli()), at, 0},
		{fmt.Sprint(at.UnixMicro()), at, 0},
		{fmt.Sprint(at.Unix()) + ".000", at, 0},
		{"0", time.Unix(0, 0), 0},
	} {
		got, slack, ok := parseTime(tc.in)
		if !ok || !got.Equal(tc.want) || slack != tc.slack {
			t.Errorf("%q: got %v %v %v", tc.in, got.UTC(), slack, ok)
		}
	}
	for _, in := range []string{"", "x", "2026", "42", "-5", "NaN", "Inf", "20261399999999x", "10/03/2026"} {
		if got, _, ok := parseTime(in); ok {
			t.Errorf("%q accepted as %v", in, got)
		}
	}
}

func TestJudgeNewestLimits(t *testing.T) {
	for in, status := range map[string]model.Status{
		"2026-03-09T12:00:00Z": model.Pass, // exactly at the limit
		"2026-03-09T11:59:59Z": model.Fail,
		"2026-03-09 11:59:59":  model.Error, // may be local time
		"2026-03-08 23:59:59":  model.Fail,  // too old in any zone
		"2026-03-10T12:09:00Z": model.Pass,  // clocks differ a little
		"2026-03-10T12:11:00Z": model.Pass,  // written during a long backup
		"1773144660":           model.Pass,  // the same moment
		"2026-03-11T00:20:00Z": model.Error, // longer than any backup should take
		"2026-03-10 20:00:00":  model.Pass,  // may be a zone ahead of UTC
		"2026-03-11 12:00:01":  model.Error,
		"2099-01-01T00:00:00Z": model.Error, // proves nothing
		"0":                    model.Fail,
	} {
		if v := judgeNewest(in, snapTime, 24*time.Hour); v.status != status {
			t.Errorf("%s: %s %s, want %s", in, v.status, v.detail, status)
		}
	}
}

func TestHTTP(t *testing.T) {
	for _, tc := range []struct {
		name    string
		probe   *model.HTTPProbe
		status  int
		body    string
		err     error
		stopped bool
		want    model.Status
		detail  string
	}{
		{"ok", &model.HTTPProbe{URL: "http://pg/"}, 200, "", nil, false, model.Pass, "200"},
		{"text", &model.HTTPProbe{Contains: "Log in"}, 200, "<b>Log in</b>", nil, false, model.Pass, "expected text"},
		{"other status", &model.HTTPProbe{Status: 401}, 401, "", nil, false, model.Pass, "401"},
		{"wrong status", &model.HTTPProbe{}, 500, "", nil, false, model.Fail, "500 instead of 200"},
		{"wrong text", &model.HTTPProbe{Contains: "tok3n"}, 200, "setup", nil, false, model.Fail, "does not contain"},
		{"text further down", &model.HTTPProbe{Contains: "tok3n"}, 200, strings.Repeat("x", 1<<20), nil, false, model.Error, "first megabyte"},
		{"no answer", &model.HTTPProbe{URL: "http://pg:80/?k=tok3n"}, 0, "", errors.New("x tok3n"), false, model.Error, "No answer"},
		{"app died", &model.HTTPProbe{URL: "http://pg:80/"}, 0, "", errors.New("x"), true, model.Fail, "stopped running"},
		{"nothing to do", nil, 0, "", nil, false, model.Error, "address"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newEnv(t)
			env.Engine = &fakeEngine{stopped: tc.stopped, http: func(model.HTTPProbe) (int, string, error) { return tc.status, tc.body, tc.err }}
			got := run(env, model.Check{Type: "http", HTTP: tc.probe})
			want(t, got, tc.want, tc.detail)
			if strings.Contains(got.Detail, "tok3n") {
				t.Error("detail leaks the URL, the text or the error")
			}
		})
	}
}

func TestExec(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		stopped bool
		want    model.Status
	}{
		{"ok", nil, false, model.Pass},
		{"command says no", fmt.Errorf("podman: %w", exitError(1)), false, model.Fail},
		{"engine failure", exitError(125), false, model.Error},
		{"not executable", exitError(126), false, model.Error},
		{"killed", exitError(137), false, model.Error},
		{"no such command", exitError(127), false, model.Error},
		{"client killed", exitError(-1), false, model.Error},
		{"unknown error", errors.New("socket gone"), false, model.Error},
		{"container stopped", exitError(1), true, model.Error},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newEnv(t)
			env.Engine = &fakeEngine{stopped: tc.stopped, exec: func([]string, string) (string, error) { return "", tc.err }}
			want(t, run(env, model.Check{Type: "exec", Service: "plain", Command: []string{"x"}}), tc.want, "")
		})
	}
	env := newEnv(t)
	env.Engine = &fakeEngine{}
	want(t, run(env, model.Check{Type: "exec", Service: "nope", Command: []string{"x"}}), model.Error, "not running")
	want(t, run(env, model.Check{Type: "exec", Service: "plain"}), model.Error, "which command")
}

func TestRunGuards(t *testing.T) {
	env := newEnv(t)
	env.Engine = &fakeEngine{exec: func([]string, string) (string, error) { panic("row contents") }}
	c := model.Check{Type: "exec", Service: "plain", Command: []string{"x"}}
	got := run(env, c)
	want(t, got, model.Error, "hit a bug")
	if strings.Contains(got.Detail, "row contents") || got.Name == "" || got.Type != "exec" {
		t.Errorf("%+v", got)
	}
	want(t, run(nil, c), model.Error, "")
	want(t, run(env, model.Check{Type: "magic"}), model.Error, "unknown kind")

	ctx, cancel := context.WithCancel(context.Background())
	env.Engine = &fakeEngine{exec: func([]string, string) (string, error) { cancel(); return "", exitError(137) }}
	want(t, Run(ctx, env, c), model.Error, "stopped")
	want(t, Run(ctx, env, c), model.Error, "stopped")
}

func TestFilesMatch(t *testing.T) {
	env := newEnv(t)
	odd := []string{"a b.jpg", "new\nline.jpg", "tab\there.jpg", `back\slash.jpg`, "日本 é.jpg", "bad\xffutf8.jpg", " lead", "trail ", "pic[1].jpg"}
	for _, n := range odd {
		put(t, env, "srv/files/u1/"+n, "x", snapTime)
	}
	put(t, env, "srv/other/big.mov", "x", snapTime)
	put(t, env, "srv/private", "x", snapTime)
	link(t, env, "/srv/other", "srv/files/moved")
	link(t, env, "../../../../etc/passwd", "srv/files/evil")
	link(t, env, "/mnt/gone", "srv/files/dangling")

	var good []string
	for _, n := range odd {
		good = append(good, "/data/u1/"+n)
	}
	good = append(good, "/data/moved/big.mov")
	bad := []string{"/data/../private", "/data/evil", "/data/dangling", "/data/u1/nope.jpg", "/data/", "", "/data/" + strings.Repeat("x", 400), "/data/u1/a b.jpg/x"}

	cases := []struct {
		name   string
		rows   []string
		edit   func(*model.Check)
		status model.Status
		detail string
	}{
		{"all there", good, nil, model.Pass, "All 10 files the database lists are in the backup."},
		{"missing", append(good[:len(good):len(good)], "/data/x1", "/data/x\n2", "/data/x3", "/data/x4"), nil, model.Fail, `4 of 14 files the database lists are missing, such as "/data/x1", "/data/x\n2", "/data/x3".`},
		{"none of these count as there", bad, func(c *model.Check) { c.MaxMissing = len(bad) - 1 }, model.Fail, "8 of 8 files"},
		{"allowed", append(good[:len(good):len(good)], "/data/x"), func(c *model.Check) { c.MaxMissing = 1 }, model.Pass, "1 of 11 files the database lists is missing, within the 1"},
		{"nothing left, though allowed", []string{"/data/x", "/data/y"}, func(c *model.Check) { c.MaxMissing = 2 }, model.Error, "proves nothing"},
		{"the only one is allowed to miss", []string{"/data/x"}, func(c *model.Check) { c.MaxMissing = 2 }, model.Pass, "within the 2"},
		{"folder missing, though allowed", []string{"/data/x"}, func(c *model.Check) { c.MaxMissing, c.Root = 2, "srv/gone" }, model.Fail, "is not in the backup"},
		{"folders", []string{"/data/u1/", "/data/moved/"}, nil, model.Error, "only folders"},
		{"no rows", nil, nil, model.Fail, "no files at all"},
		{"no rows, allowed", nil, func(c *model.Check) { c.Min = ptr(0) }, model.Pass, "allows"},
		{"too few rows", good[:1], func(c *model.Check) { c.Min = ptr(5) }, model.Fail, "lists 1 file; at least 5 were"},
		{"folder missing", good, func(c *model.Check) { c.Root = "srv/gone" }, model.Fail, `folder "srv/gone" is not in the backup`},
		{"no query", good, func(c *model.Check) { c.Query = "" }, model.Error, "query"},
	}
	for i, tc := range cases {
		stmts := []string{"CREATE TABLE f(p)"}
		for _, r := range tc.rows {
			stmts = append(stmts, fmt.Sprintf("INSERT INTO f VALUES(CAST(x'%x' AS TEXT))", r))
		}
		file := fmt.Sprintf("db%d.sqlite", i)
		makeDB(t, env, file, stmts...)
		var pg, my strings.Builder
		esc := strings.NewReplacer(`\`, `\\`, "\n", `\n`, "\t", `\t`)
		for _, r := range tc.rows {
			pg.WriteString(r + "\x00")
			my.WriteString(esc.Replace(r) + "\n")
		}
		for via, c := range map[string]model.Check{"sqlite": {Path: file}, "pg": {Service: "pg"}, "my": {Service: "my"}} {
			t.Run(tc.name+" via "+via, func(t *testing.T) {
				env := *env
				env.Engine = &fakeEngine{exec: func([]string, string) (string, error) {
					if via == "pg" {
						return pg.String(), nil
					}
					return my.String(), nil
				}}
				c.Type, c.Query, c.Root, c.StripPrefix = "files_match", "SELECT p FROM f", "srv/files", "/data/"
				if tc.edit != nil {
					tc.edit(&c)
				}
				want(t, run(&env, c), tc.status, tc.detail)
			})
		}
	}

	c := model.Check{Type: "files_match", Service: "pg", Query: "SELECT p", Root: "srv/files", StripPrefix: "/data/"}
	env.Engine = &fakeEngine{exec: func([]string, string) (string, error) { return "", fmt.Errorf("%w: syntax error", exitError(3)) }}
	want(t, run(env, c), model.Error, "not valid")
	want(t, run(env, model.Check{Type: "files_match", Query: "SELECT p", Path: "gone.db"}), model.Fail, "does not contain")

	t.Run("sizes", func(t *testing.T) {
		put(t, env, "srv/files/s/whole", "12345", snapTime)
		put(t, env, "srv/files/s/cut", "123", snapTime)
		put(t, env, "srv/files/s/dir/x", "", snapTime)
		makeDB(t, env, "sizes.db", "CREATE TABLE f(p, n)",
			"INSERT INTO f VALUES ('s/whole', 5), ('s/cut', 5), ('s/dir', 4096), ('s/cut', NULL)")
		for _, tc := range []struct {
			where, pg, my string
			status        model.Status
			detail        string
		}{
			{"p = 's/whole' OR n IS NULL", "s/whole\x1f5\x00s/cut\x1f\x00", "s/whole\t5\ns/cut\tNULL\n", model.Pass, "All 2 files"},
			{"n = 5", "s/whole\x1f5\x00s/cut\x1f5\x00", "s/whole\t5\ns/cut\t5\n", model.Fail, `1 of 2 files the database lists has the wrong size, so the content may be cut off: "s/cut".`},
			{"n = 4096", "s/dir\x1f4096\x00", "s/dir\t4096\n", model.Fail, "wrong size"},
		} {
			c := model.Check{Type: "files_match", Path: "sizes.db", Query: "SELECT p, n FROM f WHERE " + tc.where, Root: "srv/files"}
			want(t, run(env, c), tc.status, tc.detail)
			for service, out := range map[string]string{"pg": tc.pg, "my": tc.my} {
				c.Service, c.Path = service, ""
				env.Engine = &fakeEngine{exec: func([]string, string) (string, error) { return out, nil }}
				want(t, run(env, c), tc.status, tc.detail)
			}
		}
		c := model.Check{Type: "files_match", Path: "sizes.db", Query: "SELECT p, 'big' FROM f", Root: "srv/files"}
		want(t, run(env, c), model.Error, "size in bytes")
		c.Query = "SELECT p, n, n FROM f"
		want(t, run(env, c), model.Error, "more than one column")
	})

	t.Run("unreadable is not missing", func(t *testing.T) {
		if os.Getuid() == 0 {
			t.Skip("root reads everything")
		}
		dir := filepath.Dir(put(t, env, "srv/files/locked/a", "x", snapTime))
		must(t, os.Chmod(dir, 0))
		defer os.Chmod(dir, 0o755)
		env.Engine = &fakeEngine{exec: func([]string, string) (string, error) { return "/data/locked/a\x00", nil }}
		want(t, run(env, c), model.Error, "could not be looked up")
	})
}

func TestFilesMatchManyRows(t *testing.T) {
	env := newEnv(t)
	for d := range 10 {
		put(t, env, fmt.Sprintf("files/%d/x", d), "x", snapTime)
	}
	n := 100_000
	if s := os.Getenv("UNDISASTER_TEST_ROWS"); s != "" {
		var err error
		n, err = strconv.Atoi(s)
		must(t, err)
	}
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "%d/x\x00", i%10)
	}
	env.Engine = &fakeEngine{exec: func([]string, string) (string, error) { return b.String(), nil }}
	got := run(env, model.Check{Type: "files_match", Service: "pg", Query: "SELECT p", Root: "files"})
	want(t, got, model.Pass, count(int64(n)))
	t.Logf("%d rows in %.1fs", n, got.Seconds)
}

func TestSQLiteNeedsRoom(t *testing.T) {
	env := newEnv(t)
	p := makeDB(t, env, "app.db", "CREATE TABLE t(x)")
	put(t, env, "app.db-wal", strings.Repeat("x", 1000), snapTime)
	info, err := os.Stat(p)
	must(t, err)
	defer func(f func(string, int64) error) { room = f }(room)
	full := true
	room = func(dir string, need int64) error {
		if filepath.Dir(dir) != filepath.Dir(env.Root) || need != info.Size()+1000 {
			t.Errorf("asked for %d bytes in %s", need, dir)
		}
		if left, _ := os.ReadDir(dir); len(left) > 0 {
			t.Error("copied before asking")
		}
		if full {
			return fmt.Errorf("%w: 3 GB are needed", disk.ErrFull)
		}
		return nil
	}
	c := model.Check{Type: "sqlite", Path: "app.db"}
	want(t, run(env, c), model.Error, "does not fit on the disk")
	full = false
	want(t, run(env, c), model.Fail, "log of recent changes") // the x are no log
}

func TestOpenRefusesSwappedFiles(t *testing.T) {
	env := newEnv(t)
	put(t, env, "real", "content", snapTime)
	link(t, env, "real", "link")
	must(t, os.Mkdir(filepath.Join(env.Root, "dir"), 0o755))
	must(t, syscall.Mkfifo(filepath.Join(env.Root, "pipe"), 0o600))
	root, err := os.OpenRoot(env.Root)
	must(t, err)
	defer root.Close()

	done := make(chan struct{})
	go func() {
		defer close(done)
		for name, ok := range map[string]bool{"real": true, "link": false, "dir": false, "pipe": false, "gone": false} {
			for how, open := range map[string]func() (*os.File, error){
				"OpenFile": func() (*os.File, error) { return OpenFile(filepath.Join(env.Root, name)) },
				"openIn":   func() (*os.File, error) { return openIn(root, name) },
			} {
				f, err := open()
				if (err == nil) != ok {
					t.Errorf("%s %s: %v", how, name, err)
				}
				if err != nil {
					continue
				}
				if b, err := io.ReadAll(f); err != nil || string(b) != "content" {
					t.Errorf("%s: read %q, %v", how, b, err)
				}
				f.Close()
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("opening a named pipe blocks")
	}
}

func TestFilesMatchEmptyFiles(t *testing.T) {
	env := newEnv(t)
	put(t, env, "f/a", "", snapTime)
	put(t, env, "f/b", "", snapTime)
	for _, name := range []string{"c", "d"} {
		put(t, env, "f/"+name, "x", snapTime)
	}
	makeDB(t, env, "e.db", "CREATE TABLE f(p)", "INSERT INTO f VALUES ('a'), ('b'), ('c'), ('d')")
	for query, w := range map[string]struct {
		status model.Status
		detail string
	}{
		"SELECT p FROM f":                  {model.Pass, "2 are empty"},
		"SELECT p FROM f WHERE p <> 'c'":   {model.Error, "2 of 3 files"},
		"SELECT p FROM f WHERE p < 'c'":    {model.Fail, "all of them are empty"},
		"SELECT p, 0 FROM f WHERE p < 'c'": {model.Pass, "All 2 files"},
	} {
		want(t, run(env, model.Check{Type: "files_match", Path: "e.db", Query: query, Root: "f"}), w.status, w.detail)
	}
}
