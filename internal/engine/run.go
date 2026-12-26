package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
	"unicode"
)

const (
	maxStdout  = 64 << 20
	keepStderr = 64 << 10
	stderrTail = 500
)

// capped keeps the first max bytes and fails after that.
type capped struct {
	bytes.Buffer
	max int
}

func (w *capped) Write(p []byte) (int, error) {
	if w.Len()+len(p) > w.max {
		return 0, fmt.Errorf("output is larger than %d MiB", w.max>>20)
	}
	return w.Buffer.Write(p)
}

// last keeps the last bytes written.
type last struct {
	b   []byte
	max int
}

func (w *last) Write(p []byte) (int, error) {
	w.b = append(w.b, p...)
	if n := len(w.b) - w.max; n > 0 {
		w.b = append(w.b[:0], w.b[n:]...)
	}
	return len(p), nil
}

func (c *cli) command(ctx context.Context, extraEnv []string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, c.bin, args...)
	cmd.Env = append(os.Environ(), extraEnv...)
	// SIGTERM lets the client leave its state consistent; SIGKILL follows.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 3 * time.Second
	return cmd
}

// run returns stdout. Errors name the subcommand only: arguments may be private.
func (c *cli) run(ctx context.Context, extraEnv []string, stdin []byte, args ...string) (string, error) {
	out, errOut, err := c.runBoth(ctx, extraEnv, stdin, args...)
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		msg := c.bin + " " + args[0]
		if t := tail(errOut, stderrTail); t != "" {
			return out, fmt.Errorf("%s: %w: %s", msg, err, t)
		}
		return out, fmt.Errorf("%s: %w", msg, err)
	}
	return out, nil
}

func (c *cli) runBoth(ctx context.Context, extraEnv []string, stdin []byte, args ...string) (string, string, error) {
	cmd := c.command(ctx, extraEnv, args...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	stdout, stderr := &capped{max: maxStdout}, &last{max: keepStderr}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	err := cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) && ctx.Err() == nil {
		err = nil // the command succeeded; a child kept the pipe open
	}
	return stdout.String(), string(stderr.b), err
}

func (c *cli) combined(ctx context.Context, args ...string) string {
	cmd := c.command(ctx, nil, args...)
	w := &last{max: keepStderr}
	cmd.Stdout, cmd.Stderr = w, w
	if err := cmd.Run(); err != nil {
		return ""
	}
	return clean(string(w.b))
}

// clean drops control characters: this text comes from untrusted programs and
// ends up on a terminal.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, "?"))
}

func tail(s string, n int) string {
	s = strings.TrimSpace(clean(s))
	if len(s) > n {
		s = "..." + strings.ToValidUTF8(s[len(s)-n:], "")
	}
	return s
}
