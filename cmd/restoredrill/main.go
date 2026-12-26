// Command restoredrill proves that backups restore, by restoring them.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/kinryulabs/restoredrill/internal/config"
	"github.com/kinryulabs/restoredrill/internal/drill"
	"github.com/kinryulabs/restoredrill/internal/engine"
	"github.com/kinryulabs/restoredrill/internal/model"
	"github.com/kinryulabs/restoredrill/internal/notify"
	"github.com/kinryulabs/restoredrill/internal/report"
	"github.com/kinryulabs/restoredrill/internal/source"
	"github.com/kinryulabs/restoredrill/recipes"
)

var version = "dev"

const usage = `restoredrill restores your backups and checks that the app comes back.

Usage:
  restoredrill init                  write a starter restoredrill.yaml
  restoredrill recipes [name]        list the built-in recipes, or show one's settings
  restoredrill validate              check the config file
  restoredrill run [drill ...]       run all drills, or the ones named
  restoredrill status                when each backup was last proven to restore
  restoredrill clean                 remove leftovers of interrupted drills
  restoredrill version

Options:
  -c, --config FILE   config file (default restoredrill.yaml)
  --json              print JSON (run, status)
  --verbose           show progress and app output (run); it may contain private data
  --due               run only drills that are due (run)
  --html FILE         also write a status page (run, status)

Exit status: 0 all good, 1 a backup failed or is overdue, 2 could not be tested.
`

const starter = `# restoredrill: https://github.com/kinryulabs/restoredrill
# Run "restoredrill recipes" to see the apps it knows.

drills:
  - name: documents
    every: 7d          # say so if this has not been proven for a week
    max_age: 2d        # fail if the newest backup is older than this
    source:
      type: restic     # or "dir" for a plain copy, with only a path
      repo: /path/to/restic-repo
      password_file: /path/to/restic-password
    recipe: files
    vars:
      path: home/me/documents
      min_files: "100"
      newest: 14d

# notify:
#   - ntfy: https://ntfy.sh/your-long-random-topic
`

type options struct {
	config, html       string
	json, verbose, due bool
}

func main() {
	config.SetBuiltins(recipes.FS)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	code, err := dispatch(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "restoredrill:", err)
	}
	os.Exit(code)
}

func dispatch(ctx context.Context, args []string, stdout, stderr io.Writer) (int, error) {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2, nil
	}
	cmd := args[0]
	var o options
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&o.config, "config", "restoredrill.yaml", "")
	fs.StringVar(&o.config, "c", "restoredrill.yaml", "")
	fs.StringVar(&o.html, "html", "", "")
	fs.BoolVar(&o.json, "json", false, "")
	fs.BoolVar(&o.verbose, "verbose", false, "")
	fs.BoolVar(&o.due, "due", false, "")
	// The flag package stops at the first name; allow options after names too.
	var names []string
	for rest := args[1:]; len(rest) > 0; {
		if err := fs.Parse(rest); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				fmt.Fprint(stdout, usage)
				return 0, nil
			}
			return 2, err
		}
		if rest = fs.Args(); len(rest) > 0 {
			names, rest = append(names, rest[0]), rest[1:]
		}
	}

	switch cmd {
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
		return 0, nil
	case "version", "--version":
		fmt.Fprintln(stdout, version)
		return 0, nil
	case "init":
		return initConfig(o.config, stdout)
	case "recipes":
		return listRecipes(names, stdout)
	}

	if !slices.Contains([]string{"validate", "run", "status", "clean"}, cmd) {
		return 2, fmt.Errorf("unknown command %q; try restoredrill help", cmd)
	}
	cfg, err := config.Load(o.config)
	if errors.Is(err, os.ErrNotExist) {
		return 2, fmt.Errorf("no config file at %s; run `restoredrill init` to make one", o.config)
	}
	if err != nil {
		return 2, err
	}
	switch cmd {
	case "validate":
		fmt.Fprintf(stdout, "%s is valid: %d drills.\n", o.config, len(cfg.Drills))
		return 0, nil
	case "run":
		return run(ctx, cfg, o, names, stdout, stderr)
	case "clean":
		return clean(ctx, cfg, stdout)
	}
	return status(cfg, o, stdout)
}

func initConfig(path string, out io.Writer) (int, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, os.ErrExist) {
		return 2, fmt.Errorf("%s already exists; not changing it", path)
	}
	if err != nil {
		return 2, err
	}
	defer f.Close()
	if _, err := f.WriteString(starter); err != nil {
		return 2, err
	}
	fmt.Fprintf(out, "Wrote %s. Edit it, then try: restoredrill run --verbose\n", path)
	return 0, nil
}

func listRecipes(names []string, out io.Writer) (int, error) {
	all, err := config.Builtins()
	if err != nil {
		return 2, err
	}
	if len(names) == 0 {
		for _, r := range all {
			fmt.Fprintf(out, "%-14s %s\n", r.Name, r.Description)
		}
		return 0, nil
	}
	for _, r := range all {
		if r.Name != names[0] {
			continue
		}
		fmt.Fprintf(out, "%s: %s\n\nSettings, given under vars:\n", r.Name, r.Description)
		keys := make([]string, 0, len(r.Vars))
		for k := range r.Vars {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			v := r.Vars[k]
			note := "default " + v.Default
			if v.Default == "" {
				note = "optional"
			}
			if v.Required {
				note = "required"
			}
			fmt.Fprintf(out, "  %-16s %s (%s)\n", k, v.Help, note)
		}
		fmt.Fprintln(out, "\nIt checks that:")
		for _, c := range r.Checks {
			fmt.Fprintf(out, "  - %s\n", c.Name)
		}
		return 0, nil
	}
	return 2, fmt.Errorf("no built-in recipe called %q", names[0])
}

func needsEngine(drills []model.Drill) bool {
	return slices.ContainsFunc(drills, func(d model.Drill) bool { return len(d.Loaded.Services) > 0 })
}

func run(ctx context.Context, cfg *model.Config, o options, names []string, stdout, stderr io.Writer) (int, error) {
	drills := cfg.Drills
	if len(names) > 0 {
		drills = nil
		for _, n := range names {
			i := slices.IndexFunc(cfg.Drills, func(d model.Drill) bool { return d.Name == n })
			if i < 0 {
				return 2, fmt.Errorf("no drill called %q in the config", n)
			}
			drills = append(drills, cfg.Drills[i])
		}
	}
	if o.due {
		states, err := report.Status(cfg, time.Now())
		if err != nil {
			return 2, err
		}
		drills = slices.DeleteFunc(slices.Clone(drills), func(d model.Drill) bool {
			i := slices.IndexFunc(states, func(s report.State) bool { return s.Drill.Name == d.Name })
			return i >= 0 && !isDue(states[i], time.Now())
		})
	}

	unlock, err := drill.Lock(cfg.WorkDir)
	if err != nil {
		return 2, err
	}
	defer unlock()
	var eng model.Engine
	if needsEngine(cfg.Drills) {
		if eng, err = engine.New(cfg.Engine, drill.Scope(cfg.WorkDir)); err != nil {
			fmt.Fprintln(stderr, "restoredrill:", err)
			eng = nil
		}
	}
	if err := drill.Clean(ctx, cfg.WorkDir, eng); err != nil {
		fmt.Fprintln(stderr, "restoredrill: could not clear an earlier run:", err)
	}

	var progress io.Writer
	if o.verbose {
		progress = stderr
	}
	code := 0
	results := []model.Result{}
	for _, d := range drills {
		if ctx.Err() != nil {
			code = max(code, 2)
			break
		}
		var res model.Result
		if src, err := source.New(d.Source); err != nil {
			res = model.Result{Drill: d.Name, Fingerprint: d.Fingerprint, Started: time.Now(), Status: model.Error, Summary: d.Name + " could not be tested: " + err.Error()}
		} else {
			r := &drill.Runner{WorkDir: cfg.WorkDir, Source: src, Log: progress}
			if eng != nil {
				r.Engine, r.Helpers = eng, engine.HelperImages()
			}
			res = r.Run(ctx, d)
		}
		results = append(results, res)
		if err := report.Append(cfg.StateDir, res); err != nil {
			fmt.Fprintln(stderr, "restoredrill: could not save the result:", err)
			code = 2
		}
		if err := notify.Send(context.WithoutCancel(ctx), cfg.Notify, res); err != nil {
			fmt.Fprintln(stderr, "restoredrill: could not send a notification:", err)
		}
		if !o.json {
			report.Text(stdout, res, isTerminal(stdout))
		}
		code = worstCode(code, res.Status)
	}
	if o.json {
		if err := writeJSON(stdout, results); err != nil {
			return 2, err
		}
	}
	if o.html != "" {
		states, err := report.Status(cfg, time.Now())
		if err != nil {
			return 2, err
		}
		if err := writeHTML(o.html, states); err != nil {
			return 2, err
		}
	}
	return code, nil
}

// isDue leaves a little slack, so a daily timer does not skip every other day.
func isDue(s report.State, now time.Time) bool {
	if s.LastPass == nil || s.Last == nil || s.Last.Status != model.Pass {
		return true
	}
	every := s.Drill.Every.D()
	return now.Sub(s.LastPass.Started) >= every-every/10
}

// worstCode keeps 1 (a bad backup) over 2 (could not test), as model.Worst does.
func worstCode(code int, s model.Status) int {
	switch {
	case code == 1 || s == model.Fail:
		return 1
	case code == 2 || s == model.Error:
		return 2
	}
	return 0
}

func status(cfg *model.Config, o options, stdout io.Writer) (int, error) {
	now := time.Now()
	states, err := report.Status(cfg, now)
	if err != nil {
		return 2, err
	}
	if o.html != "" {
		if err := writeHTML(o.html, states); err != nil {
			return 2, err
		}
	}
	if o.json {
		type row struct {
			Drill    string        `json:"drill"`
			Overdue  bool          `json:"overdue"`
			Last     *model.Result `json:"last"`
			LastPass *time.Time    `json:"last_pass"`
		}
		rows := []row{}
		for _, s := range states {
			r := row{Drill: s.Drill.Name, Overdue: s.Overdue, Last: s.Last}
			if s.LastPass != nil {
				r.LastPass = &s.LastPass.Started
			}
			rows = append(rows, r)
		}
		if err := writeJSON(stdout, rows); err != nil {
			return 2, err
		}
	} else {
		report.StatusText(stdout, states, now)
	}
	code := 0
	for _, s := range states {
		if s.Overdue {
			code = 1
		}
		if s.Last != nil {
			code = worstCode(code, s.Last.Status)
		}
	}
	return code, nil
}

func clean(ctx context.Context, cfg *model.Config, stdout io.Writer) (int, error) {
	unlock, err := drill.Lock(cfg.WorkDir)
	if err != nil {
		return 2, err
	}
	defer unlock()
	eng, err := engine.New(cfg.Engine, drill.Scope(cfg.WorkDir))
	if err != nil {
		if needsEngine(cfg.Drills) {
			return 2, err
		}
		eng = nil
	}
	if err := drill.Clean(ctx, cfg.WorkDir, eng); err != nil {
		return 2, err
	}
	fmt.Fprintln(stdout, "Nothing is left over from earlier drills.")
	return 0, nil
}

func writeJSON(w io.Writer, v any) error {
	e := json.NewEncoder(w)
	e.SetIndent("", "  ")
	return e.Encode(v)
}

func writeHTML(path string, states []report.State) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".restoredrill-*.html")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	// Private by default, since it can name files. A page made readable stays readable.
	if old, err := os.Stat(path); err == nil && old.Mode().IsRegular() {
		_ = f.Chmod(old.Mode().Perm())
	}
	if err := errors.Join(report.HTML(f, states, time.Now()), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok || os.Getenv("NO_COLOR") != "" || strings.EqualFold(os.Getenv("TERM"), "dumb") {
		return false
	}
	i, err := f.Stat()
	return err == nil && i.Mode()&os.ModeCharDevice != 0
}
