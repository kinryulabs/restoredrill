package check

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kinryulabs/undisaster/internal/model"
)

// flaky is an engine that goes wrong in ways of its own on the first calls.
type flaky struct {
	model.Engine
	calls int
	do    func(ctx context.Context, call int, mark string, w io.Writer) error
}

func (f *flaky) Running(context.Context, string) (bool, error) { return true, nil }
func (f *flaky) ExecTo(ctx context.Context, _ string, _ []string, stdin []byte, w io.Writer) error {
	f.calls++
	return f.do(ctx, f.calls, string(markText.FindSubmatch(stdin)[1]), w)
}

func TestLostAnswers(t *testing.T) {
	list := model.Check{Type: "files_match", Service: "pg", Query: "SELECT path", Root: "."}
	none := int64(0)
	mayBeEmpty := list
	mayBeEmpty.Min = &none
	count := model.Check{Type: "sql", Service: "pg", Query: "SELECT count(*)", Min: &none}
	good := func(mark string, w io.Writer) error {
		_, err := io.WriteString(w, "a\x00b\x00"+mark+"\x00")
		return err
	}
	hang := func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }
	for _, tc := range []struct {
		name   string
		c      model.Check
		do     func(ctx context.Context, call int, mark string, w io.Writer) error
		status model.Status
		detail string
		calls  int
	}{
		{"nothing arrives", mayBeEmpty, func(context.Context, int, string, io.Writer) error { return nil }, model.Error, "no complete answer", 3},
		{"no number arrives", count, func(context.Context, int, string, io.Writer) error { return nil }, model.Error, "no complete answer", 3},
		{"cut off between rows", list, func(_ context.Context, _ int, _ string, w io.Writer) error {
			_, err := io.WriteString(w, "a\x00")
			return err
		}, model.Error, "no complete answer", 3},
		{"cut off once", list, func(_ context.Context, n int, mark string, w io.Writer) error {
			if n > 1 {
				return good(mark, w)
			}
			_, err := io.WriteString(w, "a\x00missing\x00b")
			return err
		}, model.Pass, "All 2 files", 2},
		{"hangs once", list, func(ctx context.Context, n int, mark string, w io.Writer) error {
			if n > 1 {
				return good(mark, w)
			}
			return hang(ctx)
		}, model.Pass, "All 2 files", 2},
		{"connection breaks once", list, func(_ context.Context, n int, mark string, w io.Writer) error {
			if n > 1 {
				return good(mark, w)
			}
			return fmt.Errorf("%w: ERROR 2026 (HY000): TLS/SSL error: Broken pipe (32)", exitError(1))
		}, model.Pass, "All 2 files", 2},
		{"hangs always", list, func(ctx context.Context, _ int, _ string, _ io.Writer) error { return hang(ctx) }, model.Error, "no complete answer", 3},
		{"complete, and then an odd end", list, func(_ context.Context, _ int, mark string, w io.Writer) error {
			return errors.Join(good(mark, w), errors.New("connection lost"))
		}, model.Pass, "All 2 files", 1},
		{"a slow but steady answer", list, func(_ context.Context, _ int, mark string, w io.Writer) error {
			for range 8 {
				time.Sleep(100 * time.Millisecond)
				fmt.Fprint(w, "a\x00")
			}
			return good(mark, w)
		}, model.Pass, "All 10 files", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newEnv(t)
			put(t, env, "a", "x", snapTime)
			put(t, env, "b", "x", snapTime)
			e := &flaky{do: tc.do}
			env.Engine = e
			ctx, stop := context.WithTimeout(context.Background(), 1500*time.Millisecond)
			defer stop()
			want(t, Run(ctx, env, tc.c), tc.status, tc.detail)
			if e.calls != tc.calls {
				t.Errorf("%d calls, want %d", e.calls, tc.calls)
			}
		})
	}
}

// The engine that never notices the client's end is not waited for long.
func TestCompleteAnswerFromHangingEngine(t *testing.T) {
	env := newEnv(t)
	put(t, env, "a", "x", snapTime)
	env.Engine = &flaky{do: func(ctx context.Context, _ int, mark string, w io.Writer) error {
		io.WriteString(w, "a\x00"+mark+"\x00")
		<-ctx.Done()
		return ctx.Err()
	}}
	began := time.Now()
	want(t, Run(context.Background(), env, model.Check{Type: "files_match", Service: "pg", Query: "SELECT path", Root: "."}), model.Pass, "")
	if time.Since(began) > 20*time.Second {
		t.Error("waited for too long")
	}
}

// Millions of files are listed without keeping them in memory.
func TestLongAnswer(t *testing.T) {
	env := newEnv(t)
	put(t, env, "a", "x", snapTime)
	block := strings.Repeat("photos/"+strings.Repeat("x", 100)+"\x00", 1000)
	env.Engine = &flaky{do: func(_ context.Context, _ int, mark string, w io.Writer) error {
		for range 1000 {
			if _, err := io.WriteString(w, block); err != nil {
				return err
			}
		}
		_, err := io.WriteString(w, mark+"\x00")
		return err
	}}
	want(t, Run(context.Background(), env, model.Check{Type: "files_match", Service: "pg", Query: "SELECT path", Root: "."}), model.Fail, "1,000,000 of 1,000,000 files")
}

// A real process that has ended does not wait for rows to be looked at one by one.
func TestSlowLookups(t *testing.T) {
	env := newEnv(t)
	env.Engine = &flaky{do: func(ctx context.Context, _ int, mark string, w io.Writer) error {
		cmd := exec.CommandContext(ctx, "sh", "-c", `i=0; while [ $i -lt 3000 ]; do echo "photos/$i.jpg"; i=$((i+1)); done; echo "$1"`, "sh", mark)
		cmd.Stdout = w
		cmd.WaitDelay = 50 * time.Millisecond
		return cmd.Run()
	}}
	n := 0
	err := queryService(context.Background(), env, "my", "SELECT path", false, func(value) bool {
		time.Sleep(200 * time.Microsecond)
		n++
		return true
	})
	if err != nil || n != 3000 {
		t.Errorf("%d rows, %v", n, err)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(env.Root), "answer-*")); len(left) > 0 {
		t.Errorf("left behind: %v", left)
	}
}
