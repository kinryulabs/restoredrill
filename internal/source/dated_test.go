package source

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kinryulabs/restoredrill/internal/model"
)

func TestDatedBy(t *testing.T) {
	dir := t.TempDir()
	old, recent := time.Now().Add(-72*time.Hour), time.Now().Add(-time.Hour)
	for name, when := range map[string]time.Time{"data": old, "run-1.log": old, "run-2.log": recent, "fresh": time.Now()} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, when, when); err != nil {
			t.Fatal(err)
		}
	}
	latest := func(pattern string) (model.Snapshot, error) {
		s, err := New(model.SourceSpec{Type: "dir", Path: dir, DatedBy: pattern})
		if err != nil {
			return model.Snapshot{}, err
		}
		return s.Latest(context.Background())
	}
	if s, err := latest("run-*.log"); err != nil || s.Time.Unix() != recent.Unix() {
		t.Fatalf("%v %v", s, err)
	}
	if _, err := latest("none"); !BackupAtFault(err) {
		t.Fatal(err)
	}
	if _, err := latest("../x"); err == nil {
		t.Fatal("left the folder")
	}
}

func TestCutAddressIsRedacted(t *testing.T) {
	env := []string{"RESTIC_REPOSITORY=rest:http://user:hunt er2#x@h/r"}
	got := redact(`Fatal: parse "http://user:hunt er2": net/url: invalid userinfo`, env)
	if strings.Contains(got, "hunt") {
		t.Fatal(got)
	}
}
