package source

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kinryulabs/restoredrill/internal/model"
)

// TestMain doubles as a restoredrill that is about to be killed.
func TestMain(m *testing.M) {
	if pw := os.Getenv("TEST_RUN_RESTIC"); pw != "" {
		r := &restic{spec: model.SourceSpec{Repo: "/nowhere", PasswordFile: pw}}
		_, _ = r.run(context.Background(), "restore")
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestResticDiesWithRestoredrill(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	r := fakeRestic(t, `echo $$ > "$PID_FILE.part"; mv "$PID_FILE.part" "$PID_FILE"; exec sleep 20`)
	self, err := os.Executable()
	must(t, err)
	cmd := exec.Command(self)
	cmd.Env = append(os.Environ(), "TEST_RUN_RESTIC="+r.spec.PasswordFile, "PID_FILE="+pidFile)
	must(t, cmd.Start())

	var pid []byte
	for end := time.Now().Add(10 * time.Second); len(pid) == 0; time.Sleep(10 * time.Millisecond) {
		if pid, _ = os.ReadFile(pidFile); time.Now().After(end) {
			t.Fatal("restic did not start")
		}
	}
	must(t, cmd.Process.Kill())
	_ = cmd.Wait()

	stat := filepath.Join("/proc", strings.TrimSpace(string(pid)), "stat")
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		// A zombie is dead too; whoever adopted it may take its time to notice.
		if text, err := os.ReadFile(stat); err != nil || bytes.Contains(text, []byte(") Z ")) {
			return
		}
		if time.Now().After(end) {
			t.Fatal("restic lived on")
		}
	}
}
