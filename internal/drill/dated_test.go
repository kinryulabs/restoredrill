package drill

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kinryulabs/undisaster/internal/model"
)

// The dump job has died, but the folder is copied every night with new file times.
func TestOldDumpWithNewFileTime(t *testing.T) {
	for name, want := range map[string]model.Status{
		"app/shop-" + time.Now().AddDate(0, 0, -41).Format("2006-01-02") + ".sql": model.Error,
		"app/shop-" + time.Now().Format("2006-01-02") + ".sql":                    model.Pass,
	} {
		d := appDrill()
		db := d.Loaded.Services[0]
		db.Name, db.Mounts = "db", nil
		db.Load = &model.Load{Engine: "postgres", Dump: "app/shop-*.sql", Database: "x", User: "x", Newest: model.Duration(48 * time.Hour)}
		d.Loaded.Services = []model.Service{db}
		d.Loaded.Checks = []model.Check{{Type: "files", Name: "there", Path: "app", MinFiles: 1}}
		src := good()
		src.files = map[string]string{name: "-- PostgreSQL database dump\n--\n-- PostgreSQL database dump complete\n--\n"}
		res := (&Runner{WorkDir: t.TempDir(), Source: src, Engine: &fakeEngine{running: true}}).Run(context.Background(), d)
		if res.Status != want || (want == model.Error && !strings.Contains(res.Summary, "in its name")) {
			t.Errorf("%s: %s", name, res.Summary)
		}
	}
}

func TestUnpackerTroubleIsNotDamage(t *testing.T) {
	dir := t.TempDir()
	zstd, err := exec.LookPath("zstd")
	if err != nil {
		t.Skip("no zstd")
	}
	plain := filepath.Join(dir, "a.sql")
	if err := os.WriteFile(plain, []byte("-- PostgreSQL database dump\n"+strings.Repeat("-- x\n", 1<<20)+"--\n-- PostgreSQL database dump complete\n--\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	big := filepath.Join(dir, "a.sql.zst")
	// From a pipe, zstd does not know the size, and writes down the whole window.
	if out, err := exec.Command("sh", "-c", `cat "$1" | "$2" --long=31 -q > "$3"`, "sh", plain, zstd, big).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if _, err := unpack(context.Background(), big, filepath.Join(dir, "out"), 1<<30); err != nil {
		t.Errorf("made with --long: %v", err)
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "zstd"), []byte("#!/bin/sh\nkill -9 $$\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	if _, err := unpack(context.Background(), big, filepath.Join(dir, "out"), 1<<30); err == nil || !strings.Contains(err.Error(), "stopped") {
		t.Errorf("killed: %v", err)
	}
}
