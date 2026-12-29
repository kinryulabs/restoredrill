// Package check runs a recipe's checks against a restored app.
//
// Fail means the claim was tested and is false. Error means it could not be tested,
// so it says nothing about the backup.
package check

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/kinryulabs/undisaster/internal/model"
)

type verdict struct {
	status model.Status
	detail string
	again  bool // the check itself went wrong, in a way that may not happen twice
}

func pass(format string, a ...any) verdict {
	return verdict{model.Pass, fmt.Sprintf(format, a...), false}
}
func fail(format string, a ...any) verdict {
	return verdict{model.Fail, fmt.Sprintf(format, a...), false}
}
func unproven(format string, a ...any) verdict {
	return verdict{model.Error, fmt.Sprintf(format, a...), false}
}

// Run carries out one check. It never panics.
func Run(ctx context.Context, env *model.Env, c model.Check) (res model.CheckResult) {
	began := time.Now()
	res = model.CheckResult{Name: c.Name, Type: c.Type}
	if res.Name == "" {
		res.Name = defaultName(c)
	}
	defer func() {
		if p := recover(); p != nil {
			res.Status, res.Detail = model.Error, "undisaster hit a bug in this check, so nothing was tested."
			// Any other panic value could carry data from the backup.
			if e, ok := p.(runtime.Error); ok {
				res.Detail = fmt.Sprintf("undisaster hit a bug in this check, so nothing was tested (%v).", e)
			}
		}
		// A check that was cut short can look like a failed one, for example an
		// app command that was killed.
		if ctx.Err() != nil && res.Status != model.Pass {
			res.Status, res.Detail = model.Error, "The drill was stopped or ran out of time during this check."
		}
		res.Seconds = time.Since(began).Seconds()
	}()

	var v verdict
	switch {
	case ctx.Err() != nil:
		v = unproven("The drill was stopped before this check.")
	case env == nil:
		v = unproven("There is no restored app to check.")
	default:
		switch c.Type {
		case "files":
			v = files(ctx, env, c)
		case "file_types":
			v = fileTypes(ctx, env, c)
		case "sqlite":
			v = sqliteCheck(ctx, env, c)
		case "sql":
			v = retry(ctx, env, c, sqlCheck)
		case "http":
			v = httpCheck(ctx, env, c)
		case "exec":
			v = execCheck(ctx, env, c)
		case "files_match":
			v = retry(ctx, env, c, filesMatch)
		default:
			v = unproven("The recipe asks for an unknown kind of check, %q.", c.Type)
		}
	}
	res.Status, res.Detail = v.status, v.detail
	return res
}

const tries = 3

// retry asks again when the answer to a query got lost. Queries only read.
func retry(ctx context.Context, env *model.Env, c model.Check, f func(context.Context, *model.Env, model.Check) verdict) verdict {
	v := f(ctx, env, c)
	for n := 1; n < tries && v.again && ctx.Err() == nil; n++ {
		v = f(ctx, env, c)
	}
	return v
}

func defaultName(c model.Check) string {
	switch c.Type {
	case "files":
		return "The files in " + c.Path + " are there"
	case "file_types":
		return "The files in " + c.Path + " are what their names say"
	case "sqlite":
		return "The database " + filepath.Base(c.Path) + " is intact"
	case "sql":
		return "The " + c.Service + " database has its data"
	case "http":
		return "The app answers"
	case "exec":
		return "A test command in " + c.Service + " works"
	case "files_match":
		return "Every file the database lists is in the backup"
	}
	return "Unknown check"
}

// missingPath words a failed Resolve.
func missingPath(root, p string, err error) verdict {
	switch {
	case errors.Is(err, errEmptyPath):
		return unproven("The recipe does not say which path to check.")
	case errors.Is(err, ErrDangling):
		return fail("%s is a link, and what it points to is not in the backup.", show(p))
	case errors.Is(err, ErrOutside):
		return fail("%s leads outside the restored files, so it is not in the backup.", show(p))
	case notThere(err):
		return fail("The backup does not contain %s.%s", show(p), Nearby(root, p))
	case errors.Is(err, fs.ErrPermission):
		return unproven("undisaster is not allowed to read %s in the restored files.", show(p))
	}
	return unproven("%s could not be looked up in the restored files.", show(p))
}

func httpCheck(ctx context.Context, env *model.Env, c model.Check) verdict {
	if c.HTTP == nil || env.Engine == nil {
		return unproven("The recipe does not give an address to check.")
	}
	want := c.HTTP.Status
	if want == 0 {
		want = 200
	}
	status, body, err := env.Engine.HTTP(ctx, env.RunID, *c.HTTP)
	if err != nil {
		if name := stoppedService(ctx, env, urlHost(c.HTTP.URL)); name != "" {
			return fail("%s stopped running, so it no longer answers.", show(name))
		}
		return unproven("No answer could be fetched from the app.")
	}
	if status != want {
		return fail("The app answered with HTTP status %d instead of %d.", status, want)
	}
	if !strings.Contains(body, c.HTTP.Contains) {
		if len(body) >= 1<<20 {
			return unproven("The text the recipe expects is not in the first megabyte of the page, and no more is read.")
		}
		return fail("The app answered, but the page does not contain the text the recipe expects.")
	}
	if c.HTTP.Contains != "" {
		return pass("The app answered with HTTP status %d and the expected text.", status)
	}
	return pass("The app answered with HTTP status %d.", status)
}

func execCheck(ctx context.Context, env *model.Env, c model.Check) verdict {
	id := env.Containers[c.Service]
	if id == "" || env.Engine == nil {
		return unproven("The service %s is not running, so the command could not be run.", show(c.Service))
	}
	if len(c.Command) == 0 {
		return unproven("The recipe does not say which command to run.")
	}
	out, err := env.Engine.Exec(ctx, id, c.Command, nil)
	if err == nil {
		return pass("The test command worked.")
	}
	if stoppedService(ctx, env, c.Service) != "" {
		return unproven("%s stopped running, so the test command could not be run.", show(c.Service))
	}
	code, ok := model.ExitCode(err)
	said := ""
	if c.Show {
		said = firstLines(out, 3)
	}
	switch {
	case code == 137:
		return unproven("The test command was killed, perhaps for lack of memory.")
	case !ok && code == 126 && said != "":
		return unproven("This could not be tested: %s.", said)
	case !ok && (code == 126 || code == 127):
		return unproven("The test command does not exist in the %s container, or cannot be run there.", show(c.Service))
	case !ok:
		return unproven("The test command could not be run.")
	}
	if said != "" {
		return fail("The test command reported a problem: %s.", said)
	}
	return fail("The test command reported a problem (exit status %d).", code)
}

// firstLines quotes the first lines of a command's output. Names in it come from the
// backup, so they are shown as untrusted text.
func firstLines(out string, most int) string {
	var said []string
	n := 0
	for _, line := range strings.Split(out, "\n") {
		if line = strings.TrimSpace(line); line == "" {
			continue
		}
		if n++; n <= most {
			said = append(said, show(line))
		}
	}
	if n > most {
		said = append(said, fmt.Sprintf("and %s more", count(int64(n-most))))
	}
	return strings.Join(said, ", ")
}

// stoppedService returns name when it is a service of this run known to have exited.
func stoppedService(ctx context.Context, env *model.Env, name string) string {
	id := env.Containers[name]
	if id == "" {
		return ""
	}
	if up, err := env.Engine.Running(ctx, id); err != nil || up {
		return ""
	}
	return name
}

// show makes a name safe and short enough for a sentence.
func show(s string) string {
	if r := []rune(s); len(r) > 120 {
		s = string(r[:60]) + "…" + string(r[len(r)-59:])
	}
	return strconv.Quote(s)
}

func count(n int64) string {
	s := strconv.FormatInt(n, 10)
	start := 0
	if n < 0 {
		start = 1
	}
	for i := len(s) - 3; i > start; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

func plural(n int64, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return count(n) + " " + many
}

func size(n int64) string {
	if n < 1000 {
		return plural(n, "byte", "bytes")
	}
	v, unit := float64(n), ""
	for _, u := range []string{"KB", "MB", "GB", "TB"} {
		if v < 1000 {
			break
		}
		v, unit = v/1000, u
	}
	return fmt.Sprintf("%.1f %s", v, unit)
}

func span(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "less than a minute"
	case d < time.Hour:
		return plural(int64(d/time.Minute), "minute", "minutes")
	case d < 48*time.Hour:
		return plural(int64(d/time.Hour), "hour", "hours")
	}
	return plural(int64(d/(24*time.Hour)), "day", "days")
}
