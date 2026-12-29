package source

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"time"
)

// runTool runs a backup program in dir. stderr is cut to its first 64 KB, and has not
// been cleared of secrets.
func runTool(ctx context.Context, dir string, env []string, bin string, args ...string) (stdout []byte, stderr string, err error) {
	var out bytes.Buffer
	stderr, err = streamTool(ctx, dir, env, &out, bin, args...)
	return out.Bytes(), stderr, err
}

// streamTool is runTool for output that is too much to keep.
func streamTool(ctx context.Context, dir string, env []string, stdout io.Writer, bin string, args ...string) (stderr string, err error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir, cmd.Env = dir, env
	// It may start ssh or rclone; stopping has to reach those too.
	cmd.SysProcAttr = childAttr()
	cmd.Cancel = func() error { return stopGroup(cmd.Process.Pid) }
	cmd.WaitDelay = 5 * time.Second
	errs := &headBuffer{room: 64 << 10}
	cmd.Stdout, cmd.Stderr = stdout, errs
	// childAttr ties the program's life to this OS thread, so the thread has to last as long.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	err = cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) && ctx.Err() == nil {
		err = errLeftRunning
	}
	return errs.String(), err
}

var errLeftRunning = errors.New("it ended, but left a program running in the background that can still write. Have it wait for that program, or start that one with >/dev/null 2>&1. With ssh, the setting ControlPersist can cause this")

// stopGroup lets the program put things in order, such as removing its lock from a
// repository, and kills whatever of its group is still there after a while.
func stopGroup(pid int) error {
	err := syscall.Kill(-pid, syscall.SIGTERM)
	for end := time.Now().Add(stopGrace); err == nil && time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if syscall.Kill(-pid, 0) != nil {
			return nil
		}
	}
	return syscall.Kill(-pid, syscall.SIGKILL)
}

var stopGrace = 5 * time.Second // a variable for tests

// withEnvFile is this process's environment plus the settings in file, if there is one.
func withEnvFile(file string) ([]string, error) {
	vars := os.Environ()
	if file == "" {
		return vars, nil
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("cannot read env_file: %w", err)
	}
	more, err := parseEnv(string(data))
	if err != nil {
		return nil, fmt.Errorf("env_file %s: %w", file, err)
	}
	return append(vars, more...), nil
}

func parseEnv(s string) ([]string, error) {
	var out []string
	for i, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' {
			continue
		}
		name, value, ok := strings.Cut(strings.TrimPrefix(line, "export "), "=")
		name = strings.TrimSpace(name)
		if !ok || name == "" || strings.ContainsAny(name, " \t") {
			return nil, fmt.Errorf("line %d must look like NAME=value", i+1)
		}
		value = strings.TrimSpace(value)
		if n := len(value); n >= 2 && (value[0] == '"' || value[0] == '\'') && value[n-1] == value[0] {
			value = value[1 : n-1]
		}
		out = append(out, name+"="+value)
	}
	return out, nil
}

// headBuffer keeps the start of what is written to it and drops the rest.
type headBuffer struct {
	bytes.Buffer
	room int
}

func (h *headBuffer) Write(p []byte) (int, error) {
	n := min(len(p), h.room)
	h.room -= n
	h.Buffer.Write(p[:n])
	return len(p), nil
}
