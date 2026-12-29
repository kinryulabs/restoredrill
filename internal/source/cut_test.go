package source

import (
	"archive/tar"
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kinryulabs/undisaster/internal/model"
)

// GNU tar unpacks an archive that stops between two files without a word.
func TestArchiveCutBetweenFiles(t *testing.T) {
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	for _, name := range []string{"a", "b"} {
		must(t, w.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: 512}))
		_, err := w.Write(bytes.Repeat([]byte("x"), 512))
		must(t, err)
	}
	must(t, w.Close())
	for _, tc := range []struct {
		name    string
		size    int
		age     time.Duration
		ok, bad bool // restores; the backup is at fault
	}{
		{"whole", b.Len(), time.Hour, true, false},
		{"one end block", 2048 + 512, time.Hour, true, false},
		{"cut", 1024, time.Hour, false, true},
		{"cut, and changed just now", 1024, time.Second, false, false},
	} {
		file := filepath.Join(t.TempDir(), "x.tar")
		must(t, os.WriteFile(file, b.Bytes()[:tc.size], 0o600))
		then := time.Now().Add(-tc.age)
		must(t, os.Chtimes(file, then, then))
		src := newSource(t, model.SourceSpec{Type: "archive", Path: file})
		snap, err := src.Latest(t.Context())
		must(t, err)
		err = src.Restore(t.Context(), snap, filepath.Join(t.TempDir(), "out"))
		if (err == nil) != tc.ok || errors.Is(err, ErrDamaged) != tc.bad {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

func TestTimeIsNoDateInDigits(t *testing.T) {
	for text, want := range map[string]bool{"1798531200": true, "20261229": false, "202612290430": false, "1798531200000": false} {
		if _, ok := parseTime(text); ok != want {
			t.Errorf("%s: %v", text, ok)
		}
	}
}

// What restic 0.18 writes, while it exits with 0.
func TestSkippedSnapshots(t *testing.T) {
	const id = "22d5fc5a6d53ebee144de5cc594cf2ee0f9775fcb7be493c08df35921decb4e8"
	line := `Ignoring "` + id + `": failed to load snapshot 22d5fc5a: `
	for _, tc := range []struct {
		stderr string
		ok     bool
		bad    bool
	}{
		{"", true, false},
		{line + "LoadRaw(<snapshot/22d5fc5a6d>): invalid data returned\n", false, true},
		{"could not load snapshot 22d5fc5a: load <snapshot/22d5fc5a6d>: invalid data returned\n", false, true}, // 0.14
		{`Ignoring "` + id + `": load(<snapshot/22d5fc5a6d>): invalid data returned` + "\n", false, true},      // 0.15
		{"could not load snapshots: open /srv/repo/snapshots: permission denied\n", false, false},              // 0.18
		{"Load(<snapshot/22d5fc5a6d>, 0, 0) returned error, retrying after 1s: invalid data returned\n", true, false},
		{line + "open /srv/repo/snapshots/" + id + ": permission denied\n", false, false},
		{line + "open /srv/repo/snapshots/" + id + ": no such file or directory\n", true, false}, // forgotten meanwhile
	} {
		err := skipped(tc.stderr)
		if (err == nil) != tc.ok || errors.Is(err, ErrDamaged) != tc.bad {
			t.Errorf("%q: %v", tc.stderr, err)
		}
		if tc.bad && !strings.Contains(err.Error(), "22d5fc5a") {
			t.Error(err)
		}
	}
}

// tar stops reading at the first empty blocks, whatever follows.
func TestArchiveBehindItsEnd(t *testing.T) {
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	must(t, w.WriteHeader(&tar.Header{Name: "a", Mode: 0o600, Size: 512}))
	_, err := w.Write(bytes.Repeat([]byte("x"), 512))
	must(t, err)
	must(t, w.Close())
	big := make([]byte, 3<<20)
	for _, tc := range []struct {
		name    string
		behind  []byte
		ok, bad bool
	}{
		{"padding", big[:9<<10], true, false},
		{"a small file was", big[:200<<10], false, true},
		{"padding of a large record", big[:1<<20-b.Len()], false, false},
		{"zeros where files were", big, false, true},
		{"a second archive", append(b.Bytes()[:b.Len():b.Len()], bytes.Repeat([]byte("x"), 3<<20)...), false, false},
	} {
		file := filepath.Join(t.TempDir(), "x.tar")
		must(t, os.WriteFile(file, append(b.Bytes()[:b.Len():b.Len()], tc.behind...), 0o600))
		must(t, os.Chtimes(file, time.Now(), time.Now().Add(-time.Hour)))
		src := newSource(t, model.SourceSpec{Type: "archive", Path: file})
		snap, err := src.Latest(t.Context())
		must(t, err)
		err = src.Restore(t.Context(), snap, filepath.Join(t.TempDir(), "out"))
		if (err == nil) != tc.ok || errors.Is(err, ErrDamaged) != tc.bad {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

func TestOldRestic(t *testing.T) {
	for version, ok := range map[string]bool{"0.11.0": false, "0.9.6": false, "0.12.1": true, "0.18.0": true, "1.0.0": true} {
		bin := filepath.Join(t.TempDir(), "restic")
		must(t, os.WriteFile(bin, []byte("#!/bin/sh\necho 'restic "+version+" compiled with go1.16.6 on linux/amd64'\n"), 0o700))
		t.Setenv("RESTIC_BINARY", bin)
		if err := tooOld(t.Context()); (err == nil) != ok {
			t.Errorf("%s: %v", version, err)
		}
	}
}

func TestCommandRemark(t *testing.T) {
	src := newSource(t, model.SourceSpec{Type: "command", TimeCommand: []string{"date", "+%s"}, Command: []string{"sh", "-c", "echo x > a; echo 'b was left out' >&2"}})
	snap, err := src.Latest(t.Context())
	must(t, err)
	must(t, src.Restore(t.Context(), snap, filepath.Join(t.TempDir(), "out")))
	if said := src.(*command).Remark(); said != "b was left out" {
		t.Errorf("%q", said)
	}
}

// What is no archive, and does not claim to be one, says nothing about the backup.
func TestNoArchive(t *testing.T) {
	for name, damaged := range map[string]bool{"app.tar.gz": true, "app-2026-12-29.tar.gz.1": true, "app.tgz": true,
		"app.tar.gz.gpg": false, "app.zip": false, "app.tar.gz.sha256": false, "app.tar.age": false} {
		file := filepath.Join(t.TempDir(), name)
		must(t, os.WriteFile(file, bytes.Repeat([]byte("\x8c\x0d\x04 some other text"), 100), 0o600))
		then := time.Now().Add(-time.Hour)
		must(t, os.Chtimes(file, then, then))
		src := newSource(t, model.SourceSpec{Type: "archive", Path: file})
		snap, err := src.Latest(t.Context())
		must(t, err)
		if err := src.Restore(t.Context(), snap, filepath.Join(t.TempDir(), "out")); err == nil || errors.Is(err, ErrDamaged) != damaged {
			t.Errorf("%s: %v", name, err)
		}
	}
}
