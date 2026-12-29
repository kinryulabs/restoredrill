package source

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kinryulabs/undisaster/internal/model"
)

// command leaves the restore to commands from the config, for every backup program
// that undisaster does not know itself.
type command struct {
	spec model.SourceSpec
	said string
}

// Remark is the last thing that command wrote on its error output although it ended well.
// It can be a warning about files that were left out.
func (c *command) Remark() string { return c.said }

func newCommand(spec model.SourceSpec) (*command, error) {
	if len(spec.Command) == 0 || len(spec.TimeCommand) == 0 {
		return nil, errors.New("a command source needs command and time_command")
	}
	return &command{spec: spec}, nil
}

func (c *command) run(ctx context.Context, what, dir string, argv []string, extra ...string) ([]byte, error) {
	env, err := withEnvFile(c.spec.EnvFile)
	if err != nil {
		return nil, err
	}
	env = append(env, extra...)
	bin, err := exec.LookPath(argv[0])
	if err != nil {
		return nil, fmt.Errorf("%s: the program %s is not installed, or not where it can be found. Write its full path", what, filepath.Base(argv[0]))
	}
	out, stderr, err := runTool(ctx, dir, env, bin, argv[1:]...)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	c.said = lastWords(redact(stderr, env))
	if err != nil {
		// What the exit status means is up to the program, so it is never held
		// against the backup.
		if c.said != "" {
			return nil, fmt.Errorf("%s did not work (%v): %s", what, err, c.said)
		}
		return nil, fmt.Errorf("%s did not work: %w", what, err)
	}
	return out, nil
}

// lastWords returns what shorten picks. If that is only the last line, the two before it
// come along, as they often hold the reason.
func lastWords(stderr string) string {
	lines := strings.FieldsFunc(stderr, func(r rune) bool { return r == '\n' || r == '\r' })
	// What sh -x prints are commands with all they were given, passwords included.
	lines = slices.DeleteFunc(lines, func(line string) bool { return strings.HasPrefix(line, "+") })
	short := shorten(strings.Join(lines, "\n"))
	if n := len(lines); n > 1 && strings.TrimSpace(lines[n-1]) == short {
		for i, line := range lines {
			lines[i] = strings.TrimSpace(line)
		}
		if all := strings.Join(lines[max(0, n-3):], " / "); utf8.RuneCountInString(all) <= 300 {
			return all
		}
	}
	return short
}

func (c *command) Latest(ctx context.Context) (model.Snapshot, error) {
	out, err := c.run(ctx, "time_command", "", c.spec.TimeCommand)
	if err != nil {
		return model.Snapshot{}, err
	}
	text := strings.TrimSpace(string(out))
	if text == "" {
		return model.Snapshot{}, explain(ErrNoSnapshot, "time_command found no backup: it printed nothing")
	}
	when, id, _ := strings.Cut(text, " ")
	id = strings.TrimSpace(id)
	t, ok := parseTime(when)
	if !ok || strings.ContainsAny(text, "\n\r\x00") {
		return model.Snapshot{}, errors.New("time_command must print one line: the time of the newest backup, such as 2026-01-31T04:00:00Z or seconds since 1970, and after a space its name if command needs that")
	}
	if id == "" {
		id = t.UTC().Format("20060102T150405Z")
	}
	return model.Snapshot{ID: id, Time: t}, nil
}

// parseTime reads a time without a zone as local time, which is how backup programs
// print it.
func parseTime(s string) (time.Time, bool) {
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return time.Unix(n, 0), n > 1e8 && n < 1e11 // 20260131 is a date, not seconds
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05Z0700"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	t, err := time.ParseInLocation("2006-01-02T15:04:05", s, time.Local)
	return t, err == nil
}

func (c *command) Size(context.Context, model.Snapshot) (int64, error) { return 0, nil }

func (c *command) Restore(ctx context.Context, s model.Snapshot, dest string) error {
	dest, err := filepath.Abs(dest)
	if err != nil {
		return err
	}
	if err := emptyDest(dest); err != nil {
		return err
	}
	if _, err := c.run(ctx, "command", dest, c.spec.Command, "UNDISASTER_DEST="+dest, "UNDISASTER_SNAPSHOT="+s.ID); err != nil {
		return err
	}
	entries, err := os.ReadDir(dest)
	if err == nil && len(entries) == 0 {
		return explain(ErrNotInBackup, "command ran without an error but restored nothing. If the backup is not empty: it must write into the folder it is started in, which is also in $UNDISASTER_DEST")
	}
	return err
}
