package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kinryulabs/undisaster/internal/config"
	"github.com/kinryulabs/undisaster/internal/model"
	"github.com/kinryulabs/undisaster/internal/source"
	"github.com/kinryulabs/undisaster/recipes"
)

type sandbox struct {
	t    *testing.T
	dir  string
	bin  string
	conf string
}

// newSandbox makes an empty repository with the real restic, or skips the test.
func newSandbox(t *testing.T) *sandbox {
	t.Helper()
	bin := os.Getenv("RESTIC_BINARY")
	if bin == "" {
		bin = "restic"
	}
	bin, err := exec.LookPath(bin)
	if err != nil {
		t.Skip("no restic: set RESTIC_BINARY to run this test")
	}
	s := folderSandbox(t)
	s.bin = bin
	s.write("pw", "correct horse")
	s.restic("init")
	return s
}

func folderSandbox(t *testing.T) *sandbox {
	t.Helper()
	config.SetBuiltins(recipes.FS)
	s := &sandbox{t: t, dir: t.TempDir()}
	s.conf = filepath.Join(s.dir, "c.yaml")
	t.Setenv("HOME", filepath.Join(s.dir, "home"))
	t.Setenv("TMPDIR", filepath.Join(s.dir, "tmp"))
	if err := os.Mkdir(filepath.Join(s.dir, "tmp"), 0o700); err != nil {
		t.Fatal(err)
	}
	return s
}

func (s *sandbox) write(name, text string) {
	s.t.Helper()
	p := filepath.Join(s.dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		s.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		s.t.Fatal(err)
	}
}

func (s *sandbox) vault(name string) {
	s.write(name+"/db.sqlite3", "x")
	s.write(name+"/rsa_key.pem", "x")
}

func (s *sandbox) restic(args ...string) {
	s.t.Helper()
	cmd := exec.Command(s.bin, append([]string{"--no-cache", "--quiet", "--password-file", filepath.Join(s.dir, "pw"), "--repo", filepath.Join(s.dir, "repo")}, args...)...)
	cmd.Dir = s.dir
	if out, err := cmd.CombinedOutput(); err != nil {
		s.t.Fatalf("restic %v: %v\n%s", args, err, out)
	}
}

func (s *sandbox) backup(age time.Duration, args ...string) {
	s.t.Helper()
	s.restic(append([]string{"backup", "--time", time.Now().Add(-age).Format("2006-01-02 15:04:05")}, args...)...)
}

func (s *sandbox) init() (int, string) {
	s.t.Helper()
	os.Remove(s.conf)
	return call(s.t, "init", "-c", s.conf, "--repo", filepath.Join(s.dir, "repo"), "--password-file", filepath.Join(s.dir, "pw"))
}

func (s *sandbox) load() map[string]model.Drill {
	s.t.Helper()
	cfg, err := config.Load(s.conf)
	if err != nil {
		s.t.Fatal(err)
	}
	out := map[string]model.Drill{}
	for _, d := range cfg.Drills {
		out[d.Name] = d
	}
	return out
}

const day = 24 * time.Hour

func TestInitStarter(t *testing.T) {
	s := folderSandbox(t)
	if code, out := call(t, "init", "-c", s.conf); code != 0 || !strings.Contains(out, "--repo") {
		t.Fatalf("exit %d: %s", code, out)
	}
	if text, _ := os.ReadFile(s.conf); string(text) != starter {
		t.Error("not the starter")
	}
	for _, args := range [][]string{nil, {"--dir", s.dir}} {
		if code, out := call(t, append([]string{"init", "-c", s.conf}, args...)...); code != 2 || !strings.Contains(out, "already exists") {
			t.Errorf("exit %d: %s", code, out)
		}
	}
}

func TestInitRestic(t *testing.T) {
	s := newSandbox(t)
	if code, out := s.init(); code != 2 || !strings.Contains(out, "no snapshots in it") {
		t.Errorf("empty repository: exit %d: %s", code, out)
	}

	s.vault("web/srv/vault")
	s.write("web/srv/dumps/shop-2026-01-01.sql", "-- PostgreSQL database dump\n-- Dumped from database version 16.4\nCREATE TABLE public.orders (\n")
	s.write("db/music/a.flac", "x")
	s.write("gone/a", "x")
	made := time.Now().Add(-9 * day) // before the backups that hold it
	if err := os.Chtimes(filepath.Join(s.dir, "db/music/a.flac"), made, made); err != nil {
		t.Fatal(err)
	}
	s.backup(200*day, "--host", "web", "gone")
	for _, d := range []time.Duration{3 * day, 2 * day, day, time.Hour} {
		s.backup(d, "--host", "web", "web/srv")
	}
	s.backup(8*day, "--host", "nas", "db/music")
	s.backup(day, "--host", "nas", "db/music")
	before := s.tree("repo")

	code, out := s.init()
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	if !slices.Equal(before, s.tree("repo")) {
		t.Error("the repository changed")
	}
	if left := s.tree("tmp"); len(left) > 0 {
		t.Errorf("left behind: %v", left)
	}
	if info, err := os.Stat(s.conf); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("%v, %v", info.Mode(), err)
	}
	for _, part := range []string{"given up: host web, ", "shop ", "(to be filled in)", "undisaster check -c " + s.conf, "undisaster run -c " + s.conf + " vaultwarden"} {
		if !strings.Contains(out, part) {
			t.Errorf("no %q in %s", part, out)
		}
	}
	got := s.load()
	if len(got) != 3 {
		t.Fatalf("%d drills: %s", len(got), out)
	}
	vault := got["vaultwarden"]
	// Snapshots given up long ago still make the host alone ambiguous.
	if vault.Source.Host != "web" || !strings.HasSuffix(vault.Source.Path, "/web/srv") || vault.MaxAge.D() != 2*day {
		t.Errorf("%+v", vault)
	}
	if music := got["music"]; music.Source.Host != "nas" || music.Source.Path != "" || music.MaxAge.D() != 9*day || music.Recipe != "files" {
		t.Errorf("%+v", music)
	}
	if shop := got["shop"]; shop.Vars["image"] != "docker.io/library/postgres:16" {
		t.Errorf("%+v", shop)
	}

	if code, out := call(t, "validate", "-c", s.conf); code != 0 || !strings.Contains(out, "shop is not ready") {
		t.Errorf("validate: exit %d: %s", code, out)
	}
	if code, out := call(t, "check", "-c", s.conf, "vaultwarden", "music"); code != 0 {
		t.Errorf("check: exit %d: %s", code, out)
	}
	if code, out := call(t, "run", "-c", s.conf, "music"); code != 0 {
		t.Errorf("run: exit %d: %s", code, out)
	}
	// What was left open is not the backup's fault.
	if code, out := call(t, "run", "-c", s.conf, "shop"); code != 2 || !strings.Contains(out, "FILL-IN at query") {
		t.Errorf("run shop: exit %d: %s", code, out)
	}

	s.write("pw", "wrong")
	if code, out := s.init(); code != 2 || !strings.Contains(out, "does not open") {
		t.Errorf("wrong password: exit %d: %s", code, out)
	}
	if _, err := os.Stat(s.conf); err == nil {
		t.Error("a config was written all the same")
	}
}

func (s *sandbox) tree(name string) (out []string) {
	root := filepath.Join(s.dir, name)
	filepath.WalkDir(root, func(p string, _ os.DirEntry, _ error) error {
		if p != root {
			out = append(out, p)
		}
		return nil
	})
	return out
}

func readOnly(t *testing.T, dir string) {
	t.Helper()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
}

const smallDump = "-- PostgreSQL database dump\n-- Dumped from database version 16.4\nCREATE TABLE public.orders (\n"

func TestInitDeletesReadOnlyCopy(t *testing.T) {
	s := newSandbox(t)
	s.write("srv/dumps/shop.sql", smallDump)
	readOnly(t, filepath.Join(s.dir, "srv/dumps"))
	s.backup(time.Hour, "srv")
	if code, out := s.init(); code != 0 || !strings.Contains(out, "shop") {
		t.Fatalf("exit %d: %s", code, out)
	}
	if got := s.load()["shop"].Vars["image"]; got != "docker.io/library/postgres:16" { // so it was restored
		t.Errorf("image %q", got)
	}
	if left := s.tree("tmp"); len(left) > 0 {
		t.Errorf("left behind: %v", left)
	}
}

func TestInitStoppedHalfway(t *testing.T) {
	s := newSandbox(t)
	s.write("srv/dumps/shop.sql", smallDump)
	s.backup(time.Hour, "srv")
	// A restore that has written something and goes on for long.
	s.write("slow", `#!/bin/sh
if [ "$1" != restore ]; then exec "$REAL_RESTIC" "$@"; fi
for a; do case "$a" in --target=*) target=${a#--target=};; esac; done
mkdir -p "$target/srv/dumps"; echo secret > "$target/srv/dumps/shop.sql"; chmod 500 "$target/srv/dumps"
touch "$STARTED"; sleep 60
`)
	if err := os.Chmod(filepath.Join(s.dir, "slow"), 0o700); err != nil {
		t.Fatal(err)
	}
	started := filepath.Join(s.dir, "started")
	t.Setenv("REAL_RESTIC", s.bin)
	t.Setenv("STARTED", started)
	t.Setenv("RESTIC_BINARY", filepath.Join(s.dir, "slow"))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() { // what main does on Ctrl-C
		for ctx.Err() == nil {
			if _, err := os.Stat(started); err == nil {
				cancel()
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	code, err := dispatch(ctx, []string{"init", "-c", s.conf, "--repo", filepath.Join(s.dir, "repo"), "--password-file", filepath.Join(s.dir, "pw")}, io.Discard, io.Discard)
	if code != 2 || !errors.Is(err, context.Canceled) {
		t.Errorf("exit %d, %v", code, err)
	}
	if _, err := os.Stat(started); err != nil {
		t.Error("the restore never started")
	}
	if left := s.tree("tmp"); len(left) > 0 {
		t.Errorf("left behind: %v", left)
	}
	if _, err := os.Stat(s.conf); err == nil {
		t.Error("a config was written all the same")
	}
}

func TestRemoveCopyDoesNotFollowLinks(t *testing.T) {
	dir := t.TempDir()
	outside, tmp := filepath.Join(dir, "outside"), filepath.Join(dir, "copy")
	for _, d := range []string{outside, filepath.Join(tmp, "a")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(tmp, "a/link")); err != nil {
		t.Fatal(err)
	}
	readOnly(t, outside)
	if err := os.Chmod(filepath.Join(tmp, "a"), 0o500); err != nil {
		t.Fatal(err)
	}
	if err := removeCopy(tmp); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(tmp); err == nil {
		t.Error("still there")
	}
	if info, err := os.Stat(outside); err != nil || info.Mode().Perm() != 0o500 {
		t.Errorf("a link was followed: %v, %v", info, err)
	}
}

func TestInitFolder(t *testing.T) {
	s := folderSandbox(t)
	s.vault("copies/2026-01-01/v")
	s.vault("copies/2026-01-02/v")
	if code, out := call(t, "init", "-c", s.conf, "--dir", filepath.Join(s.dir, "copies")); code != 2 || !strings.Contains(out, "2 copies") {
		t.Errorf("dated copies: exit %d: %s", code, out)
	}
	if err := os.Symlink("2026-01-02", filepath.Join(s.dir, "copies/latest")); err != nil {
		t.Fatal(err)
	}
	if code, out := call(t, "init", "-c", s.conf, "--dir", filepath.Join(s.dir, "copies")); code != 2 || !strings.Contains(out, "copies/latest") {
		t.Errorf("dated copies: exit %d: %s", code, out)
	}
	if code, out := call(t, "init", "-c", s.conf, "--dir", filepath.Join(s.dir, "copies/latest")); code != 0 {
		t.Errorf("exit %d: %s", code, out)
	}
	if d := s.load()["vaultwarden"]; d.Vars["data"] != "v" || !strings.HasSuffix(d.Source.Path, "/latest") {
		t.Errorf("%+v", d)
	}
}

func TestInitRefuses(t *testing.T) {
	s := folderSandbox(t)
	s.write("pw", "x")
	pw := filepath.Join(s.dir, "pw")
	for want, args := range map[string][]string{
		"as an option":        {"/mnt/backup"},
		"none of the options": {"--dir", s.dir, "--repo", "x"},
		"--repo is missing":   {"--password-file", pw},
		"needs the password":  {"--repo", "x"},
		"has a password":      {"--repo", "rest:https://me:hunter22@h/r", "--password-file", pw},
		"without a type":      {"--repo", "https://h/r", "--password-file", pw},
		"is not a file":       {"--repo", "x", "--password-file", s.dir},
		"does not exist":      {"--dir", filepath.Join(s.dir, "nope")},
	} {
		code, out := call(t, append([]string{"init", "-c", s.conf}, args...)...)
		if code != 2 || !strings.Contains(out, want) || strings.Contains(out, "hunter22") {
			t.Errorf("%v: exit %d: %s", args, code, out)
		}
	}
	if _, err := os.Stat(s.conf); err == nil {
		t.Error("a config was written all the same")
	}
}

func TestPickJob(t *testing.T) {
	job := func(host string, tags []string, paths ...string) source.Job {
		return source.Job{Host: host, Paths: paths, Tags: tags, AnyTags: tags}
	}
	jobs := []source.Job{
		job("a", nil, "/x", "/y"), job("a", []string{"t"}, "/x"), job("b", nil, "/x"), job("c", nil, "/x"), job("c", nil, "/x", "/z"),
	}
	for i, want := range []string{"a/y[]", "a[t]", "b[]", "c[FILL-IN]", "c/z[]"} {
		spec, _, ok := pickJob(model.SourceSpec{}, jobs, i)
		if got := spec.Host + spec.Path + "[" + strings.Join(spec.Tags, ",") + "]"; got != want || ok == strings.Contains(want, "FILL-IN") {
			t.Errorf("%d: %s, want %s", i, got, want)
		}
	}
	if spec, _, _ := pickJob(model.SourceSpec{}, jobs[:1], 0); spec.Host != "" || spec.Path != "" {
		t.Errorf("only one job: %+v", spec)
	}
}
