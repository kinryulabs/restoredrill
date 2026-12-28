package drill

import (
	"bytes"
	"context"
	"io"
	"os/exec"
	"testing"
	"time"
)

// A disk that is slow for a moment must not make a good dump look cut off.
func TestUnpackerWaitsForItsReader(t *testing.T) {
	want := bytes.Repeat([]byte("INSERT INTO t VALUES (1);\n"), 3500) // more than a pipe holds
	for _, tool := range []string{"zstd", "xz"} {
		bin, err := exec.LookPath(tool)
		if err != nil {
			continue
		}
		cmd := exec.Command(bin, "--stdout", "--quiet")
		cmd.Stdin = bytes.NewReader(want)
		packed, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		u := startUnpacker(context.Background(), tool, bytes.NewReader(packed))
		u.cmd.WaitDelay = 20 * time.Millisecond
		first := make([]byte, 100)
		if _, err := io.ReadFull(u, first); err != nil {
			t.Fatal(err)
		}
		time.Sleep(400 * time.Millisecond)
		rest, err := io.ReadAll(u)
		if err != nil || !bytes.Equal(append(first, rest...), want) {
			t.Errorf("%s: %d of %d bytes, %v", tool, 100+len(rest), len(want), err)
		}
		u.Close()

		u = startUnpacker(context.Background(), tool, bytes.NewReader(packed[:len(packed)-9]))
		if _, err := io.ReadAll(u); err == nil {
			t.Errorf("%s: a cut-off file goes unnoticed", tool)
		}
		u.Close()
		u = startUnpacker(context.Background(), tool, bytes.NewReader(packed))
		if err := u.Close(); err != nil { // must not hang
			t.Error(err)
		}
	}
}
