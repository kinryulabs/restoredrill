package source

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kinryulabs/undisaster/internal/model"
)

func tarball(t *testing.T, headers ...tar.Header) []byte {
	t.Helper()
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	w := tar.NewWriter(z)
	for _, h := range headers {
		body := []byte(strings.Repeat("data ", 2000))
		if h.Typeflag != tar.TypeReg {
			body = nil
		}
		h.Mode, h.Size = 0o644, int64(len(body))
		must(t, w.WriteHeader(&h))
		_, err := w.Write(body)
		must(t, err)
	}
	must(t, w.Close())
	must(t, z.Close())
	return b.Bytes()
}

func TestArchive(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	good := tarball(t, tar.Header{Name: "app/data.txt", Typeflag: tar.TypeReg})
	old, now := filepath.Join(dir, "app:1.tar.gz"), filepath.Join(dir, "app:2.tar.gz")
	must(t, os.WriteFile(old, []byte("not the newest"), 0o600))
	must(t, os.Chtimes(old, time.Time{}, time.Now().Add(-48*time.Hour)))
	restore := func(body []byte) (string, error) {
		must(t, os.WriteFile(now, body, 0o600))
		must(t, os.Chtimes(now, time.Time{}, time.Now().Add(-time.Hour)))
		a := &archive{pattern: filepath.Join(dir, "app:*.tar.gz")}
		s, err := a.Latest(ctx)
		must(t, err)
		if s.ID != "app:2.tar.gz" {
			t.Fatalf("picked %s", s.ID)
		}
		dest := filepath.Join(t.TempDir(), "out")
		return dest, a.Restore(ctx, s, dest)
	}
	dest, err := restore(good)
	must(t, err)
	if b, _ := os.ReadFile(filepath.Join(dest, "app/data.txt")); len(b) != 10000 {
		t.Errorf("restored %d bytes", len(b))
	}
	bad := bytes.Clone(good)
	bad[len(bad)-6] ^= 0xff // the checksum at the end
	for name, body := range map[string][]byte{"cut off": good[:len(good)/2], "damaged": bad, "not an archive": []byte("hello, this is no archive at all")} {
		if _, err := restore(body); !BackupAtFault(err) {
			t.Errorf("%s: %v", name, err)
		}
	}
	half := len(good) / 2
	files := map[string][]byte{
		"split.tar.gz.aa": good[:half], "split.tar.gz.ab": good[half:],
		"day.tar.gz.01": good[:half], "day.tar.gz.02": good, "day.tar.gz.29": good[:half], // one a day
	}
	for name, body := range files {
		must(t, os.WriteFile(filepath.Join(dir, name), body, 0o600))
		must(t, os.Chtimes(filepath.Join(dir, name), time.Time{}, time.Now().Add(-time.Hour)))
	}
	for name := range files {
		a := &archive{pattern: filepath.Join(dir, name)}
		s, err := a.Latest(ctx)
		must(t, err)
		err = a.Restore(ctx, s, filepath.Join(t.TempDir(), "out"))
		if name == "day.tar.gz.02" {
			must(t, err)
		} else if part := strings.HasPrefix(name, "split"); err == nil || BackupAtFault(err) == part || strings.Contains(err.Error(), "was split") != part {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := (&archive{pattern: filepath.Join(dir, "none-*")}).Latest(ctx); !BackupAtFault(err) {
		t.Errorf("no archive: %v", err)
	}
	if _, err := (&archive{pattern: filepath.Join(dir, "gone/x.tar")}).Latest(ctx); err == nil || BackupAtFault(err) {
		t.Errorf("folder not mounted: %v", err)
	}
}

// A hostile archive must not write outside the folder it is unpacked into.
func TestArchiveStaysInside(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	victim := filepath.Join(dir, "victim")
	must(t, os.Mkdir(victim, 0o700))
	for name, headers := range map[string][]tar.Header{
		"dots": {{Name: "../../victim/x", Typeflag: tar.TypeReg}},
		"link": {{Name: "l", Linkname: victim, Typeflag: tar.TypeSymlink}, {Name: "l/x", Typeflag: tar.TypeReg}},
		"full": {{Name: victim + "/x", Typeflag: tar.TypeReg}},
	} {
		file := filepath.Join(dir, name+".tar.gz")
		must(t, os.WriteFile(file, tarball(t, headers...), 0o600))
		a := &archive{pattern: file}
		s, err := a.Latest(ctx)
		must(t, err)
		_ = a.Restore(ctx, s, filepath.Join(dir, "run-"+name, "data"))
		if _, err := os.Lstat(filepath.Join(victim, "x")); err == nil {
			t.Fatalf("%s: wrote outside", name)
		}
	}
}

func TestCommand(t *testing.T) {
	ctx := context.Background()
	secret := filepath.Join(t.TempDir(), "env")
	must(t, os.WriteFile(secret, []byte("MY_PASSPHRASE=hunter22\n"), 0o600))
	sh := func(when, restore string) model.SourceSpec {
		return model.SourceSpec{EnvFile: secret, TimeCommand: []string{"sh", "-c", when}, Command: []string{"sh", "-c", restore}}
	}
	c, err := newCommand(sh("echo 2026-01-31T04:00:00Z nightly 7", `echo "$UNDISASTER_SNAPSHOT $MY_PASSPHRASE" > "$UNDISASTER_DEST/a"; test "$PWD" = "$UNDISASTER_DEST"`))
	must(t, err)
	s, err := c.Latest(ctx)
	must(t, err)
	if s.ID != "nightly 7" || s.Time.Unix() != 1769832000 {
		t.Errorf("snapshot %+v", s)
	}
	dest := filepath.Join(t.TempDir(), "out")
	must(t, c.Restore(ctx, s, dest))
	if b, _ := os.ReadFile(filepath.Join(dest, "a")); string(b) != "nightly 7 hunter22\n" {
		t.Errorf("restored %q", b)
	}

	c, _ = newCommand(sh("true", "true"))
	if _, err := c.Latest(ctx); !BackupAtFault(err) {
		t.Errorf("no backup: %v", err)
	}
	if err := c.Restore(ctx, s, t.TempDir()); !BackupAtFault(err) {
		t.Errorf("restored nothing: %v", err)
	}
	c, _ = newCommand(sh("echo yesterday", `echo "bad $MY_PASSPHRASE" >&2; exit 3`))
	if _, err := c.Latest(ctx); err == nil || BackupAtFault(err) {
		t.Errorf("not a time: %v", err)
	}
	if err := c.Restore(ctx, s, t.TempDir()); err == nil || BackupAtFault(err) || strings.Contains(err.Error(), "hunter22") || !strings.Contains(err.Error(), "exit status 3") {
		t.Errorf("failed command: %v", err)
	}
}

// Without a terminal of its own, a program cannot wait for an answer that nobody gives.
func TestCommandCannotAsk(t *testing.T) {
	c, _ := newCommand(model.SourceSpec{TimeCommand: []string{"sh", "-c", `if read x < /dev/tty; then echo asked; fi; echo "The reason" >&2; echo "Gave up" >&2; exit 2`}, Command: []string{"true"}})
	if _, err := c.Latest(context.Background()); err == nil || !strings.Contains(err.Error(), "The reason / Gave up") {
		t.Errorf("got %v", err)
	}
}

func TestCommandMessages(t *testing.T) {
	for script, want := range map[string]string{
		"sleep 8 & exit 0": "left a program running",
		"set -x; true --password=hunter22; echo 'no route to https://bob:hunter22@example.com/x' >&2; exit 2": "https://***@example.com/x",
	} {
		c, _ := newCommand(model.SourceSpec{TimeCommand: []string{"sh", "-c", script}, Command: []string{"true"}})
		if _, err := c.Latest(context.Background()); err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "hunter22") {
			t.Errorf("%s: %v", script, err)
		}
	}
}

// A program that is stopped gets the chance to remove its lock.
func TestStopIsGentle(t *testing.T) {
	mark := filepath.Join(t.TempDir(), "unlocked")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	began := time.Now()
	_, _, err := runTool(ctx, "", os.Environ(), "sh", "-c", `trap 'touch "$0"; exit' TERM; while :; do sleep 0.05; done`, mark)
	if _, stat := os.Stat(mark); err == nil || stat != nil || time.Since(began) > 4*time.Second {
		t.Errorf("err %v, mark %v, after %s", err, stat, time.Since(began))
	}
}
