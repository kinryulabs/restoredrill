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
