package source

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kinryulabs/undisaster/internal/model"
)

const password = "correct horse"

type repo struct {
	t    *testing.T
	bin  string
	path string
	data string // what gets backed up
	spec model.SourceSpec
}

// newRepo makes an empty repository with the real restic, or skips the test.
func newRepo(t *testing.T) *repo {
	t.Helper()
	bin := os.Getenv("RESTIC_BINARY")
	if bin == "" {
		bin = "restic"
	}
	bin, err := exec.LookPath(bin)
	if err != nil {
		t.Skip("no restic: set RESTIC_BINARY to run this test")
	}
	base := t.TempDir()
	r := &repo{t: t, bin: bin, path: filepath.Join(base, "repo"), data: filepath.Join(base, "data")}
	put(t, base, "pw", password+"\n", 0o600, old)
	r.spec = model.SourceSpec{Type: "restic", Repo: r.path, PasswordFile: filepath.Join(base, "pw")}
	r.restic("init")
	return r
}

func (r *repo) restic(args ...string) {
	r.t.Helper()
	cmd := exec.Command(r.bin, append([]string{"--no-cache", "--quiet", "--password-file", r.spec.PasswordFile, "--repo", r.path}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		r.t.Fatalf("restic %v: %v\n%s", args, err, out)
	}
}

func (r *repo) backup(when time.Time, args ...string) {
	r.t.Helper()
	r.restic(append([]string{"backup", r.data, "--time", when.Local().Format("2006-01-02 15:04:05")}, args...)...)
}

func (r *repo) with(change func(*model.SourceSpec)) model.Source {
	r.t.Helper()
	spec := r.spec
	change(&spec)
	return newSource(r.t, spec)
}

func TestResticDrillLeavesRepositoryAlone(t *testing.T) {
	r := newRepo(t)
	put(t, r.data, "db/app.sql", "0123456789", 0o640, old)
	put(t, r.data, "db/app[1].sql", "01234", 0o600, old)
	put(t, r.data, "files/a", "abc", 0o600, old)
	must(t, os.Symlink("a", filepath.Join(r.data, "files/link")))
	r.backup(old)
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	// None of these may win over the config.
	t.Setenv("RESTIC_REPOSITORY", "/nowhere")
	t.Setenv("RESTIC_PASSWORD_COMMAND", "false")
	t.Setenv("RESTIC_HOST", "another")
	before := fingerprint(t, r.path)

	dest := t.TempDir()
	snap, size := drill(t, newSource(t, r.spec), dest)
	if !snap.Time.Equal(old.Truncate(time.Second)) || len(snap.ID) != 64 {
		t.Errorf("snapshot %+v", snap)
	}
	if size != 18 {
		t.Errorf("size %d, want 18", size)
	}
	if got, want := fingerprint(t, filepath.Join(dest, r.data)), fingerprint(t, r.data); !reflect.DeepEqual(got, want) {
		t.Errorf("restored\n%v\nwant\n%v", got, want)
	}

	part := r.with(func(s *model.SourceSpec) { s.Include = []string{r.data + "/db/app[1].sql", r.data + "/files/"} })
	dest = t.TempDir()
	if _, size := drill(t, part, dest); size != 8 {
		t.Errorf("included size %d, want 8", size)
	}
	if got := names(t, filepath.Join(dest, r.data)); !slices.Equal(got, []string{"db", "db/app[1].sql", "files", "files/a", "files/link"}) {
		t.Errorf("restored %v", got)
	}
	wantErr(t, part.Restore(t.Context(), snap, dest), "not empty")

	starred := r.with(func(s *model.SourceSpec) { s.Include = []string{r.data + "/fil*"} })
	if err := starred.Restore(t.Context(), snap, t.TempDir()); err == nil || BackupAtFault(err) {
		t.Errorf("a star that cannot work: %v", err)
	}

	missing := r.with(func(s *model.SourceSpec) { s.Include = []string{r.data + "/files", r.data + "/gone"} })
	if err := missing.Restore(t.Context(), snap, t.TempDir()); !errors.Is(err, ErrNotInBackup) {
		t.Errorf("missing include: %v", err)
	}

	if after := fingerprint(t, r.path); !reflect.DeepEqual(after, before) {
		t.Errorf("the repository changed\nbefore %v\nafter %v", before, after)
	}
	if got := names(t, cache); len(got) > 0 {
		t.Errorf("a cache was written: %v", got)
	}
}

func TestResticPicksNewestMatch(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	put(t, r.data, "f", "x", 0o600, old)
	day := func(n int) time.Time { return time.Date(2021, 1, n, 12, 0, 0, 0, time.UTC) }
	other := filepath.Join(filepath.Dir(r.data), "other")
	must(t, os.Mkdir(other, 0o700))
	// Out of order, so that the last one made is not the newest.
	r.backup(day(9), "--host", "other", "--tag", "x")
	r.backup(day(3), "--host", "box", "--tag", "app,daily")
	r.backup(day(1), "--host", "box", "--tag", "app")
	r.backup(day(5), "--host", "box", "--tag", "daily")
	r.backup(day(7), "--host", "mixed")
	r.backup(day(8), "--host", "mixed", "--tag", "wide", other)

	type answer struct {
		snap model.Snapshot
		err  error
	}
	cases := map[string]struct {
		spec model.SourceSpec
		want int
	}{
		"any":           {model.SourceSpec{}, -1},
		"two folders":   {model.SourceSpec{Host: "mixed"}, -1},
		"one of them":   {model.SourceSpec{Host: "mixed", Path: other}, 8},
		"by its tag":    {model.SourceSpec{Tags: []string{"wide"}}, 8},
		"host":          {model.SourceSpec{Host: "box"}, 5},
		"tag":           {model.SourceSpec{Tags: []string{"app"}}, 3},
		"all tags":      {model.SourceSpec{Tags: []string{"daily", "app"}}, 3},
		"path":          {model.SourceSpec{Host: "other", Path: r.data}, 9},
		"host mismatch": {model.SourceSpec{Host: "nobody"}, 0},
		"tag mismatch":  {model.SourceSpec{Tags: []string{"app", "x"}}, 0},
		"path mismatch": {model.SourceSpec{Path: "/elsewhere"}, 0},
		"like a flag":   {model.SourceSpec{Host: "--help"}, 0},
	}
	// Opening a repository takes restic about a second by design, so ask all at once.
	answers := map[string]chan answer{}
	for name, tc := range cases {
		src := r.with(func(s *model.SourceSpec) { s.Host, s.Tags, s.Path = tc.spec.Host, tc.spec.Tags, tc.spec.Path })
		ch := make(chan answer, 1)
		answers[name] = ch
		go func() {
			snap, err := src.Latest(t.Context())
			ch <- answer{snap, err}
		}()
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := <-answers[name]
			snap, err := got.snap, got.err
			if tc.want == 0 {
				if !errors.Is(err, ErrNoSnapshot) {
					t.Fatalf("got %+v, %v", snap, err)
				}
				wantErr(t, err, "no snapshot in it matches")
				return
			}
			if tc.want < 0 {
				wantErr(t, err, "more than one kind of backup")
				if BackupAtFault(err) {
					t.Error("counted against the backup")
				}
				return
			}
			must(t, err)
			if !snap.Time.Equal(day(tc.want)) {
				t.Errorf("picked %s, want day %d", snap.Time, tc.want)
			}
		})
	}
}

func TestResticProblems(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	latest := func(change func(*model.SourceSpec)) error {
		_, err := r.with(change).Latest(t.Context())
		return err
	}
	err := latest(func(*model.SourceSpec) {})
	wantErr(t, err, "no snapshots in it")
	if !BackupAtFault(err) {
		t.Error("an empty repository is the backup's fault")
	}

	bad, blank := filepath.Join(t.TempDir(), "bad"), filepath.Join(t.TempDir(), "blank")
	must(t, os.WriteFile(bad, []byte("wrong"), 0o600))
	must(t, os.WriteFile(blank, []byte("\n"), 0o600))
	err = latest(func(s *model.SourceSpec) { s.PasswordFile = bad })
	wantErr(t, err, "does not open this restic repository")
	if BackupAtFault(err) {
		t.Error("a wrong password says nothing about the backup")
	}
	wantErr(t, latest(func(s *model.SourceSpec) { s.PasswordFile = blank }), "is empty")
	wantErr(t, latest(func(s *model.SourceSpec) { s.PasswordFile = "/nonexistent" }), "cannot read password_file")
	wantErr(t, latest(func(s *model.SourceSpec) { s.EnvFile = "/nonexistent" }), "cannot read env_file")
	wantErr(t, latest(func(s *model.SourceSpec) { s.Repo = t.TempDir() }), "no restic repository")

	for _, id := range []string{"", "latest", "--help"} {
		s := newSource(t, r.spec)
		if _, err := s.Size(t.Context(), model.Snapshot{ID: id}); err == nil {
			t.Errorf("Size took ID %q", id)
		}
		if err := s.Restore(t.Context(), model.Snapshot{ID: id}, t.TempDir()); err == nil {
			t.Errorf("Restore took ID %q", id)
		}
	}

	put(t, r.data, "f", "contents", 0o600, old)
	r.backup(old)
	snap, err := newSource(t, r.spec).Latest(t.Context())
	must(t, err)
	must(t, filepath.WalkDir(filepath.Join(r.path, "data"), func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			err = os.Remove(p)
		}
		return err
	}))
	if err := newSource(t, r.spec).Restore(t.Context(), snap, t.TempDir()); !errors.Is(err, ErrDamaged) {
		t.Errorf("lost data: %v", err)
	}
}

func fakeRestic(t *testing.T, script string) *restic {
	t.Helper()
	dir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(dir, "restic"), []byte("#!/bin/sh\n"+script), 0o700))
	must(t, os.WriteFile(filepath.Join(dir, "pw"), []byte(password), 0o600))
	t.Setenv("RESTIC_BINARY", filepath.Join(dir, "restic"))
	return &restic{spec: model.SourceSpec{Repo: "rest:https://me:hunter22@example.com/r", PasswordFile: filepath.Join(dir, "pw")}}
}

func TestResticAllowsOnlyReading(t *testing.T) {
	r := fakeRestic(t, "echo ran")
	for _, sub := range []string{"backup", "forget", "prune", "unlock", "init", "--help", ""} {
		out, err := r.run(t.Context(), sub)
		wantErr(t, err, "not allowed")
		if len(out) > 0 {
			t.Errorf("%q ran", sub)
		}
	}
}

func TestResticSecrets(t *testing.T) {
	r := fakeRestic(t, `echo "$*"; env`)
	r.spec.EnvFile = filepath.Join(t.TempDir(), "env")
	must(t, os.WriteFile(r.spec.EnvFile, []byte("# cloud\nexport AWS_SECRET_ACCESS_KEY='abc=123'\n\nB2_ACCOUNT_ID = id\r\nRESTIC_PASSWORD=other\n"), 0o600))
	out, err := r.run(t.Context(), "snapshots")
	must(t, err)
	argv, env, _ := strings.Cut(string(out), "\n")
	for _, s := range []string{password, "abc=123", "hunter22"} {
		if strings.Contains(argv, s) {
			t.Errorf("%q is in the arguments: %s", s, argv)
		}
	}
	if !strings.Contains(argv, "--no-lock") {
		t.Errorf("no --no-lock in %s", argv)
	}
	for _, s := range []string{"AWS_SECRET_ACCESS_KEY=abc=123\n", "B2_ACCOUNT_ID=id\n", "RESTIC_REPOSITORY=" + r.spec.Repo + "\n"} {
		if !strings.Contains(env, s) {
			t.Errorf("environment lacks %q", s)
		}
	}
	if strings.Contains(env, "RESTIC_PASSWORD=") {
		t.Error("RESTIC_PASSWORD was passed on")
	}

	spec := r.spec
	r = fakeRestic(t, `echo "Fatal: denied for abc=123 at https://me:hunter22@example.com/r, hunter22" >&2; exit 1`)
	r.spec.EnvFile = spec.EnvFile
	_, err = r.run(t.Context(), "stats")
	wantErr(t, err, "denied for *** at https://***@example.com/r, ***")

	must(t, os.WriteFile(spec.EnvFile, []byte("A=1\nabc=s3cret oops\njunk s3cret\n"), 0o600))
	_, err = r.run(t.Context(), "stats")
	wantErr(t, err, "line 3", "NAME=value")
	if strings.Contains(err.Error(), "s3cret") {
		t.Errorf("env_file contents leaked: %v", err)
	}
}

func TestResticNotInstalled(t *testing.T) {
	r := fakeRestic(t, "")
	t.Setenv("RESTIC_BINARY", "")
	t.Setenv("PATH", t.TempDir())
	_, err := r.Latest(t.Context())
	wantErr(t, err, "not installed")
}

func TestResticCancelStopsChildren(t *testing.T) {
	mark := filepath.Join(t.TempDir(), "mark")
	started := mark + ".started"
	t.Setenv("MARK", mark)
	r := fakeRestic(t, `(sleep 1; touch "$MARK") & touch "$MARK.started"; wait`)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		for ctx.Err() == nil {
			if _, err := os.Stat(started); err == nil {
				cancel()
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	begun := time.Now()
	if _, err := r.run(ctx, "restore"); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
	if took := time.Since(begun); took > 900*time.Millisecond {
		t.Errorf("stopping took %s", took)
	}
	time.Sleep(1200 * time.Millisecond)
	if _, err := os.Stat(mark); err == nil {
		t.Error("a child process lived on")
	}
}

func TestShorten(t *testing.T) {
	for in, want := range map[string]string{
		"":                          "",
		"\n  \n":                    "",
		"warning\nFatal: no luck\n": "no luck",
		"a\nb\n":                    "b",
		"Data integrity error: x\nPlatform: y\nSSH: None\n":                            "Data integrity error: x",
		"ignoring error for /x: bad blob\nFatal: There were 1 errors\n":                "/x: bad blob",
		`{"message_type":"exit_error","code":1,"message":"Fatal: unable\nmore of it"}`: "unable",

		strings.Repeat("é", 400): strings.Repeat("é", 300) + "…",
	} {
		if got := shorten(in); got != want {
			t.Errorf("shorten(%q) = %q, want %q", in, got, want)
		}
	}
}

// The texts are what restic prints for failures that are slow or fiddly to stage.
func TestDamageNeedsClearEvidence(t *testing.T) {
	for _, tc := range []struct {
		text            string
		remote, settled bool // counts as damage
	}{
		{"ignoring error for /d: decrypting blob <tree/65f880bf> from pack be90 failed: ciphertext verification failed", true, true},
		{"Load(<data/be90c08135>, 252, 334) failed: open /r/data/be/be90: no such file or directory", false, true},
		{"ignoring error for /d/f: ReadFull(<data/9fb549ff17>): file is too short", false, true},
		{"ignoring error for /: id 3618 not found in repository", false, true},
		{"ignoring error for /d/f: ReadFull(<data/9fb549ff17>): unexpected EOF", false, true},
		{"Fatal: failed to find snapshot: no matching ID found for prefix \"3618\"", false, false},
		{"Fatal: unable to open repository: dial tcp: connection refused", false, false},
		{"Load(<data/9fb549ff17>, 300050, 0) failed: write /w/f: no space left on device", false, false},
	} {
		for settled, want := range map[bool]bool{false: tc.remote, true: tc.settled} {
			if got := errors.Is(explainRestic(errors.New("exit status 1"), tc.text, settled), ErrDamaged); got != want {
				t.Errorf("%q, settled %v: damaged = %v", tc.text, settled, got)
			}
		}
	}
}

func TestResticPruneAlongsideIsNotDamage(t *testing.T) {
	r := fakeRestic(t, `rm -f "$RESTIC_REPOSITORY"/index/$GONE
echo 'ignoring error for /f: ReadFull(<data/9fb549ff17>): open x: no such file or directory' >&2; exit 1`)
	r.spec.Repo = t.TempDir()
	put(t, r.spec.Repo, "index/aa", "", 0o600, old)
	put(t, r.spec.Repo, "index/bb", "", 0o600, old)
	if _, err := r.run(t.Context(), "restore"); !errors.Is(err, ErrDamaged) {
		t.Errorf("nothing else going on: %v", err)
	}
	t.Setenv("GONE", "aa")
	_, err := r.run(t.Context(), "restore")
	wantErr(t, err, "restic prune", "restic check")
	if BackupAtFault(err) {
		t.Error("a prune during the run was taken for damage")
	}
	r.spec.Repo = "rest:https://example.com/"
	if _, err := r.run(t.Context(), "restore"); BackupAtFault(err) {
		t.Errorf("remote: %v", err)
	}
}

func TestRedactAddress(t *testing.T) {
	for _, tc := range []struct{ repo, stderr string }{
		{"rest:https://me:hunter22@h/r", "https://me:hunter22@h/r and hunter22"},
		{"rest:https://me:hun%zzter@h/r", `parse "https://me:hun%zzter@h/r": invalid URL escape "%zz"`},
		{"rest:https://me:hun/ter@h/r", `parse "https://me:hun/ter@h/r": invalid port ":hun" after host`},
		{"rest:https://me:12/hunter@h/r", "https://me:12/hunter@h/r"},
		{"rest:https://me:hun@ter@h/r", "https://me:hun@ter@h/r then https://me:hun%40ter@h/r"},
		{"rest:https://me:hun%21ter@h/r", "https://me:hun%21ter@h/r or hun!ter"},
		{`rest:https://me:hun"ter@h/r`, `parse "https://me:hun\"ter@h/r"`},
		{"s3:https://hunkey:hunter22@h/r", "at https://hunkey:hunter22@h"},
		{"rest:https://me:hun@h/r", "https://me:hun@h/r"},
	} {
		got := redact(tc.stderr, []string{"RESTIC_REPOSITORY=" + tc.repo})
		if strings.Contains(got, "hun") || strings.Contains(got, "ter@") || strings.Contains(got, "%zz") {
			t.Errorf("%s: leaked in %q", tc.repo, got)
		}
	}
	if got := redact("open https://h/r@x failed", []string{"RESTIC_REPOSITORY=rest:https://h"}); got != "open https://h/r@x failed" {
		t.Errorf("harmless text changed: %q", got)
	}
}

func TestResticDeviceFiles(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can restore device files")
	}
	t.Parallel()
	r := newRepo(t)
	r.data = os.DevNull
	r.backup(old)
	s := newSource(t, r.spec)
	snap, err := s.Latest(t.Context())
	must(t, err)
	err = s.Restore(t.Context(), snap, t.TempDir())
	wantErr(t, err, "device files", "include: [/srv/app]")
	if BackupAtFault(err) {
		t.Error("counted against the backup")
	}
}

func TestResticSeveralJobs(t *testing.T) {
	at := func(n int) time.Time { return time.Date(2021, 1, n, 0, 0, 0, 0, time.UTC) }
	snap := func(host string, day int, paths ...string) listed {
		return listed{model.Snapshot{ID: "x", Time: at(day)}, host, paths}
	}
	for name, tc := range map[string]struct {
		all  []listed
		want []string
	}{
		"none":        {nil, nil},
		"one job":     {[]listed{snap("a", 1, "/x", "/y"), snap("a", 2, "/y", "/x")}, nil},
		"two hosts":   {[]listed{snap("a", 1, "/x"), snap("a", 3, "/x"), snap("b", 2, "/x")}, []string{"host a with /x (newest 2021-01-03); host b with /x (newest 2021-01-02)", "Set host"}},
		"other paths": {[]listed{snap("a", 1, "/x"), snap("a", 2, "/x", "/y")}, []string{"host a with /x, /y", "Set path", "one_job: true"}},
		"many":        {[]listed{snap("a", 1), snap("b", 1), snap("c", 1), snap("d", 1), snap("e", 1), snap("f", 1), snap("g", 1)}, []string{"2 more"}},
	} {
		t.Run(name, func(t *testing.T) {
			err := oneJob(tc.all, false)
			if tc.want == nil {
				must(t, err)
				return
			}
			wantErr(t, err, tc.want...)
			if BackupAtFault(err) {
				t.Error("counted against the backup")
			}
		})
	}
}

// A storage that never lets restic in must not use up the whole drill in silence.
func TestResticNoAnswer(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "restic")
	must(t, os.WriteFile(bin, []byte("#!/bin/sh\necho 'Stat(<config/>) returned error, retrying after 1.5s: Access Denied.' >&2; echo 'Fatal: unable to open config file: context canceled' >&2\nexec sleep 60\n"), 0o700))
	t.Setenv("RESTIC_BINARY", bin)
	pw := filepath.Join(t.TempDir(), "pw")
	must(t, os.WriteFile(pw, []byte("x"), 0o600))
	was := answerWithin
	answerWithin = time.Second
	defer func() { answerWithin = was }()
	_, err := newSource(t, model.SourceSpec{Type: "restic", Repo: "s3:http://127.0.0.1:1/x", PasswordFile: pw}).Latest(context.Background())
	if err == nil || BackupAtFault(err) || !strings.Contains(err.Error(), "no answer within 1s. restic said: Access") || !strings.HasSuffix(err.Error(), "Access Denied.") {
		t.Error(err)
	}
}
