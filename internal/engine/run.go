package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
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
	b    bytes.Buffer // not embedded: its ReadFrom would bypass Write
	max  int
	full error
}

func (w *capped) Write(p []byte) (int, error) {
	if w.b.Len()+len(p) > w.max {
		w.full = fmt.Errorf("output is larger than %d MiB", w.max>>20)
		return 0, w.full
	}
	return w.b.Write(p)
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
	// Ctrl-C reaches the whole foreground group. The clean-up after it must not be hit too.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// SIGTERM lets the client leave its state consistent; SIGKILL follows.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 3 * time.Second
	return cmd
}

// run returns stdout. Its errors never work with model.ExitCode: only Exec runs
// something other than the engine itself.
func (c *cli) run(ctx context.Context, extraEnv []string, stdin []byte, args ...string) (string, error) {
	out, errOut, err := c.runBoth(ctx, extraEnv, stdin, args...)
	if err != nil {
		return out, c.failure(ctx, args[0], errOut, err)
	}
	return out, nil
}

// failure describes a failed client. It names the subcommand only, since arguments
// may be private, and does not wrap exec.ExitError, whose status is the engine's.
func (c *cli) failure(ctx context.Context, sub, stderr string, err error) error {
	var exit *exec.ExitError
	if ctx.Err() != nil {
		err = ctx.Err()
	} else if errors.As(err, &exit) {
		err = errors.New(exit.String())
	}
	if t := tail(stderr, stderrTail); t != "" {
		return fmt.Errorf("%s %s: %w: %s", c.bin, sub, err, t)
	}
	return fmt.Errorf("%s %s: %w", c.bin, sub, err)
}

func (c *cli) runBoth(ctx context.Context, extraEnv []string, stdin []byte, args ...string) (string, string, error) {
	stdout := &capped{max: maxStdout}
	errOut, err := c.runTo(ctx, extraEnv, stdin, stdout, args...)
	if stdout.full != nil {
		err = stdout.full // rather than how the client died of it
	}
	return stdout.b.String(), errOut, err
}

func (c *cli) runTo(ctx context.Context, extraEnv []string, stdin []byte, stdout io.Writer, args ...string) (string, error) {
	cmd := c.command(ctx, extraEnv, args...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	stderr := &last{max: keepStderr}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	err := cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) && ctx.Err() == nil {
		err = nil // the command succeeded; a child kept the pipe open
	}
	return string(stderr.b), err
}

func (c *cli) combined(ctx context.Context, args ...string) string {
	cmd := c.command(ctx, nil, args...)
	w := &last{max: keepStderr}
	cmd.Stdout, cmd.Stderr = w, w
	if err := cmd.Run(); err != nil {
		return ""
	}
	return Clean(string(w.b))
}

// Clean drops control and text-direction characters, except newlines and tabs.
// Use it on output of a restored app before it reaches a terminal.
func Clean(s string) string {
	return strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && (unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r)) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, "?"))
}

func tail(s string, n int) string {
	s = strings.TrimSpace(Clean(s))
	if len(s) > n {
		s = "..." + strings.ToValidUTF8(s[len(s)-n:], "")
	}
	return s
}
