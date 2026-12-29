// Command undisaster proves that backups restore, by restoring them.
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/kinryulabs/undisaster/internal/config"
	"github.com/kinryulabs/undisaster/internal/disk"
	"github.com/kinryulabs/undisaster/internal/drill"
	"github.com/kinryulabs/undisaster/internal/engine"
	"github.com/kinryulabs/undisaster/internal/model"
	"github.com/kinryulabs/undisaster/internal/notify"
	"github.com/kinryulabs/undisaster/internal/report"
	"github.com/kinryulabs/undisaster/internal/source"
	"github.com/kinryulabs/undisaster/recipes"
)

var version = "" // set by the release build

const usage = `undisaster restores your backups and checks that the app comes back.

Usage:
  undisaster init                  write a starter undisaster.yaml
  undisaster init --repo REPO --password-file FILE [--env-file FILE]
  undisaster init --dir FOLDER     write one that fits a restic or a plain backup
  undisaster recipes [name]        list the built-in recipes, or show one's settings
  undisaster validate              check the config file for mistakes
  undisaster check [drill ...]     and that every backup opens, without restoring
  undisaster notify-test           send every notification a made-up failure
  undisaster run [drill ...]       run all drills, or the ones named
  undisaster status                when each backup was last proven to restore
  undisaster clean                 remove leftovers of interrupted drills
  undisaster selftest              prove that undisaster notices broken backups
  undisaster completion SHELL      print completion for bash, zsh or fish
  undisaster version

Options:
  -c, --config FILE   config file (default undisaster.yaml)
  --json              print JSON (run, status)
  --verbose           show every step and app output (run); it may contain private data
  --due               run only drills that are due (run)
  --jobs N            drills at the same time; decided by memory and processors if left out (run)
  --for 3h            start no more drills after this long; the rest go first next time (run)
  --accept-shrink     let the backup be much smaller than last time, once (run)
  --html FILE         also write a status page (run, status)
  --metrics FILE      also write metrics for Prometheus (run, status)

Exit status: 0 all good, 1 a backup failed or is overdue, 2 could not be tested.
`

type options struct {
	config, html, metrics      string
	json, verbose, due, shrink bool
	jobs                       int
	max                        time.Duration
	backup                     model.SourceSpec // init
	dir                        string
}

func main() {
	config.SetBuiltins(recipes.FS)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	// Otherwise a closed output, as by "| head", would end the program without clean-up.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	code, err := dispatch(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "undisaster:", engine.Clean(err.Error()))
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
	fs.StringVar(&o.config, "config", "undisaster.yaml", "")
	fs.StringVar(&o.config, "c", "undisaster.yaml", "")
	fs.StringVar(&o.html, "html", "", "")
	fs.StringVar(&o.metrics, "metrics", "", "")
	fs.BoolVar(&o.shrink, "accept-shrink", false, "")
	fs.BoolVar(&o.json, "json", false, "")
	fs.BoolVar(&o.verbose, "verbose", false, "")
	fs.BoolVar(&o.due, "due", false, "")
	fs.IntVar(&o.jobs, "jobs", 0, "")
	fs.Func("for", "", func(s string) error {
		var d model.Duration
		if err := d.UnmarshalText([]byte(s)); err != nil {
			return err
		}
		o.max = d.D()
		return nil
	})
	fs.StringVar(&o.backup.Repo, "repo", "", "")
	fs.StringVar(&o.backup.PasswordFile, "password-file", "", "")
	fs.StringVar(&o.backup.PasswordCommand, "password-command", "", "")
	fs.StringVar(&o.backup.EnvFile, "env-file", "", "")
	fs.StringVar(&o.dir, "dir", "", "")
	// The flag package stops at the first name; allow options after names too.
	var names []string
	for rest := args[1:]; len(rest) > 0; {
		if err := fs.Parse(rest); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				fmt.Fprint(stdout, usage)
				return 0, nil
			}
			return 2, fmt.Errorf("%w; try undisaster help", err)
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
		v := version
		if info, ok := debug.ReadBuildInfo(); ok && v == "" {
			v = info.Main.Version
		}
		fmt.Fprintln(stdout, v)
		return 0, nil
	case "selftest":
		return selftest(ctx, stdout)
	case "init":
		return initConfig(ctx, o, names, stdout, stderr)
	case "recipes":
		return listRecipes(names, stdout)
	case "completion":
		return completion(names, o.config, stdout)
	}

	if !slices.Contains([]string{"validate", "check", "notify-test", "run", "status", "clean"}, cmd) {
		return 2, fmt.Errorf("unknown command %q; try undisaster help", cmd)
	}
	if len(names) > 0 && cmd != "check" && cmd != "run" {
		return 2, fmt.Errorf("%s takes no names, but got %q. A config file is named with -c", cmd, names[0])
	}
	cfg, err := config.Load(o.config)
	if err != nil {
		if bad := (*config.Invalid)(nil); cmd == "run" && errors.As(err, &bad) {
			tellNoRun(ctx, bad.Notify, err, stderr)
		}
		return 2, err
	}
	switch cmd {
	case "validate":
		fmt.Fprintf(stdout, "%s has no mistakes that show without opening a backup. For that, run: undisaster check\n", o.config)
		for _, d := range cfg.Drills {
			if err := unfilled(d); err != nil {
				fmt.Fprintf(stdout, "%s is not ready: %v\n", d.Name, err)
			}
		}
		return 0, nil
	case "check":
		return preflight(ctx, cfg, names, stdout)
	case "notify-test":
		return notifyTest(ctx, cfg, stdout)
	case "run":
		code, err := run(ctx, cfg, o, names, stdout, stderr)
		if err != nil && !errors.Is(err, drill.ErrRunning) {
			tellNoRun(ctx, cfg.Notify, err, stderr)
		}
		// Without a ping the monitor raises the alarm by itself. That is right when
		// another run is still going, and for a drill started by hand.
		if len(names) == 0 && !errors.Is(err, drill.ErrRunning) {
			if err := notify.Ping(context.WithoutCancel(ctx), cfg.Notify, code == 0 && err == nil); err != nil {
				fmt.Fprintln(stderr, "undisaster: could not send a notification:", err)
			}
		}
		return code, err
	case "clean":
		return clean(ctx, cfg, stdout)
	}
	return status(cfg, o, stdout)
}

func listRecipes(names []string, out io.Writer) (int, error) {
	all, err := config.Builtins()
	if err != nil {
		return 2, err
	}
	if len(names) == 0 {
		for _, r := range all {
			fmt.Fprintf(out, "%-15s %s\n", r.Name, r.Description)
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

func pick(cfg *model.Config, names []string) ([]model.Drill, error) {
	if len(names) == 0 {
		return cfg.Drills, nil
	}
	var drills []model.Drill
	for k, n := range names {
		if slices.Contains(names[:k], n) {
			continue
		}
		i := slices.IndexFunc(cfg.Drills, func(d model.Drill) bool { return d.Name == n })
		if i < 0 {
			return nil, fmt.Errorf("no drill called %q in the config", n)
		}
		drills = append(drills, cfg.Drills[i])
	}
	return drills, nil
}

// preflight opens every backup and says what a drill would work with.
func preflight(ctx context.Context, cfg *model.Config, names []string, out io.Writer) (int, error) {
	drills, err := pick(cfg, names)
	if err != nil {
		return 2, err
	}
	code := 0
	var noEngine error
	if needsEngine(drills) {
		_, noEngine = engine.New(cfg.Engine, drill.Scope(cfg.WorkDir))
	}
	for _, d := range drills {
		text, err := func() (string, error) {
			if err := unfilled(d); err != nil {
				return "", err
			}
			src, err := source.New(d.Source)
			if err != nil {
				return "", err
			}
			ctx, cancel := context.WithTimeout(ctx, lookTime(d))
			defer cancel()
			late := func(err error) error {
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					return fmt.Errorf("the backup gave no answer within %s", lookTime(d))
				}
				return err
			}
			snap, err := src.Latest(ctx)
			if err != nil {
				return "", late(err)
			}
			if age := time.Since(snap.Time); age > d.MaxAge.D() {
				return "", fmt.Errorf("the newest backup is from %s, which is older than max_age allows", snap.Time.Local().Format("2 Jan 2006, 15:04"))
			}
			size, err := src.Size(ctx, snap)
			if err != nil {
				return "", late(err)
			}
			if size == 0 && len(d.Source.Include) > 0 {
				return "", errors.New("the newest backup holds nothing of what include asks for, or only empty files")
			}
			if err := os.MkdirAll(cfg.WorkDir, 0o700); err != nil {
				return "", err
			}
			if d.SampleBytes > 0 { // what else is restored is only known after listing everything
				size = min(size, d.SampleBytes)
			}
			if err := disk.Room(cfg.WorkDir, size); err != nil {
				return "", fmt.Errorf("the restore does not fit into work_dir: %w", err)
			}
			if len(d.Loaded.Services) > 0 && noEngine != nil {
				return "", noEngine
			}
			text := "newest backup from " + snap.Time.Local().Format("2 Jan 2006, 15:04")
			if size > 0 {
				text += ", " + disk.Text(size) + " to restore"
			}
			return text, nil
		}()
		if ctx.Err() != nil {
			return 2, ctx.Err()
		}
		mark := "ok  "
		if err != nil {
			mark, text, code = "BAD ", err.Error(), 2
		}
		fmt.Fprintln(out, engine.Clean(mark+"  "+d.Name+": "+text))
	}
	if code == 0 {
		fmt.Fprintln(out, "\nThis proves only that the backups open. To see whether the apps come back: undisaster run")
	}
	return code, nil
}

func notifyTest(ctx context.Context, cfg *model.Config, out io.Writer) (int, error) {
	if len(cfg.Notify) == 0 {
		return 2, errors.New("the config has no notify section")
	}
	r := model.Result{Drill: "test", Status: model.Fail, Started: time.Now(), Summary: "This is a test by undisaster notify-test. No backup was looked at."}
	if err := errors.Join(notify.Send(ctx, cfg.Notify, r), notify.Ping(ctx, cfg.Notify, true)); err != nil {
		return 2, err
	}
	fmt.Fprintln(out, "Everything was sent. A ping was sent as a success, so that it raises no alarm.")
	return 0, nil
}

// tellNoRun reports a run that ended before its drills could: a mistake in the config,
// or a disk that cannot be written to. Someone at a terminal sees it there.
func tellNoRun(ctx context.Context, to []model.Notify, why error, stderr io.Writer) {
	if isTerminal(stderr) {
		return
	}
	res := model.Result{Drill: "undisaster", Status: model.Error, Started: time.Now(), Summary: "The run ended early, so drills may be missing: " + engine.Clean(why.Error())}
	if err := notify.Send(context.WithoutCancel(ctx), to, res); err != nil {
		fmt.Fprintln(stderr, "undisaster: could not send a notification:", err)
	}
}

// lookTime is how long a source can take to say what its newest backup is. A server that
// stopped answering must not keep the other drills waiting for ever.
func lookTime(d model.Drill) time.Duration {
	return min(d.Timeout.Or(time.Hour), 10*time.Minute)
}

// newestBackup looks at the newest backup of a drill that is not due. A backup job
// that stops right after a pass would otherwise go unnoticed until the next drill.
// Pass means that it is recent, and Error that it could not be looked up.
func newestBackup(ctx context.Context, d model.Drill) model.Status {
	ctx, cancel := context.WithTimeout(ctx, lookTime(d))
	defer cancel()
	src, err := source.New(d.Source)
	if err != nil {
		return model.Error
	}
	snap, err := src.Latest(ctx)
	switch {
	case errors.Is(err, source.ErrNoSnapshot):
		return model.Fail
	case err != nil:
		return model.Error
	case snap.OldByName(d.MaxAge.D()):
		return model.Error
	case time.Since(snap.Time) > d.MaxAge.D():
		return model.Fail
	}
	return model.Pass
}

func run(ctx context.Context, cfg *model.Config, o options, names []string, stdout, stderr io.Writer) (int, error) {
	drills, err := pick(cfg, names)
	if err != nil {
		return 2, err
	}
	if len(drills) == 0 {
		return 2, errors.New("the config has no drills to run")
	}
	for _, f := range []string{o.html, o.metrics} { // better now than after hours of drills
		if f == "" {
			continue
		}
		if info, err := os.Stat(filepath.Dir(f)); err != nil || !info.IsDir() {
			return 2, fmt.Errorf("cannot write %s, because its folder does not exist", f)
		}
	}
	states, err := report.Status(cfg, time.Now())
	if err != nil {
		return 2, err
	}
	stateOf := func(d model.Drill) report.State {
		return states[slices.IndexFunc(states, func(s report.State) bool { return s.Drill.Name == d.Name })]
	}
	newest := map[string]model.Status{}
	if o.due {
		drills = slices.DeleteFunc(slices.Clone(drills), func(d model.Drill) bool {
			if isDue(stateOf(d), time.Now()) {
				return false
			}
			newest[d.Name] = newestBackup(ctx, d)
			return newest[d.Name] == model.Pass
		})
	}

	// Those not tried for longest go first, so that none is always the one there is no
	// time for. Sorting by the last pass would let one that never passes go first for ever.
	if len(names) == 0 {
		drills = slices.Clone(drills)
		slices.SortStableFunc(drills, func(a, b model.Drill) int { return triedAt(stateOf(a)).Compare(triedAt(stateOf(b))) })
	}

	unlock, err := drill.Lock(cfg.WorkDir)
	if err != nil {
		return 2, err
	}
	defer unlock()
	var eng model.Engine
	noEngine := ""
	if needsEngine(cfg.Drills) || drill.Leftovers(cfg.WorkDir) {
		if eng, err = engine.New(cfg.Engine, drill.Scope(cfg.WorkDir)); err != nil {
			eng, noEngine = nil, err.Error()
			if errors.Is(err, engine.ErrNotInstalled) {
				noEngine += ". Install podman, for example with: apt install podman"
			}
		}
	}
	if err := errors.Join(drill.Clean(ctx, cfg.WorkDir, eng), cleanMoved(ctx, cfg)); err != nil {
		fmt.Fprintln(stderr, "undisaster: could not clear an earlier run:", engine.Clean(err.Error()))
	}

	var steps, output io.Writer
	if o.verbose {
		steps, output = stderr, stderr
	} else if isTerminal(stderr) {
		steps = stderr
	}
	if o.jobs < 0 || o.jobs > config.MaxJobs {
		return 2, fmt.Errorf("--jobs must be from 1 to %d, or left out", config.MaxJobs)
	}
	jobs := cmp.Or(o.jobs, cfg.Jobs)
	if jobs == 0 {
		jobs = defaultJobs()
	}
	if o.verbose { // or the output of several apps would mix
		jobs = 1
	}
	if steps != nil {
		steps = &lines{w: steps}
	}
	code := 0
	results := make([]*model.Result, len(drills))
	budget, shared := &drill.Budget{}, drill.NewShared(drills)
	one := func(i int) model.Result {
		d := drills[i]
		src, err := source.New(d.Source)
		if err := cmp.Or(unfilled(d), err); err != nil {
			return model.Result{Drill: d.Name, Fingerprint: d.Fingerprint, Backup: d.Backup, Started: time.Now(), Status: model.Error, Summary: d.Name + " could not be tested: " + err.Error()}
		} else {
			r := &drill.Runner{WorkDir: cfg.WorkDir, Source: src, Steps: steps, Log: output, NoEngine: noEngine, Budget: budget, Shared: shared}
			if !o.shrink {
				r.Before = stateOf(d).Compare
			}
			r.Seed = stateOf(d).Seed
			if eng != nil {
				r.Engine, r.Helpers = eng, engine.HelperImages()
			}
			return r.Run(ctx, d)
		}
	}
	starts, enough := ctx, func() {}
	if o.max > 0 {
		starts, enough = context.WithTimeout(ctx, o.max)
	}
	defer enough()
	var unsaved []model.Result
	runAll(starts, len(drills), jobs, one, func(i int, res model.Result) {
		d := drills[i]
		results[i] = &res
		if err := report.Append(cfg.StateDir, res); err != nil {
			fmt.Fprintln(stderr, "undisaster: could not save the result:", err)
			code = worstCode(code, model.Error)
			unsaved = append(unsaved, res)
			if res.Status == model.Pass {
				tellNoRun(ctx, cfg.Notify, fmt.Errorf("%s passed, but its result could not be saved: %w", d.Name, err), stderr)
			}
		}
		if err := notify.Send(context.WithoutCancel(ctx), cfg.Notify, res); err != nil {
			fmt.Fprintln(stderr, "undisaster: could not send a notification:", err)
			code = worstCode(code, model.Error)
		}
		if !o.json {
			report.Text(stdout, res, isTerminal(stdout) && colourful())
			if res.Status == model.Fail && stateOf(d).LastPass == nil {
				fmt.Fprintln(stdout, "       This drill has never passed with these settings, so check them first: paths, host, versions.\n       \"restic ls latest\" shows the paths in a restic backup.")
			}
		}
		code = worstCode(code, res.Status)
	})
	if err := shared.Close(ctx, cfg.WorkDir, eng); err != nil {
		fmt.Fprintln(stderr, "undisaster: some restored data may be left behind. Run: undisaster clean.", engine.Clean(err.Error()))
		code = worstCode(code, model.Error)
	}
	var waiting []string
	for i, r := range results {
		if r == nil {
			waiting = append(waiting, drills[i].Name)
		}
	}
	switch {
	case len(waiting) == 0:
	case ctx.Err() != nil: // stopped before all had their turn
		code = worstCode(code, model.Error)
	default:
		fmt.Fprintf(stderr, "undisaster: no time left for: %s. They go first next time.\n", strings.Join(waiting, ", "))
		for _, r := range waiting {
			i := slices.IndexFunc(states, func(s report.State) bool { return s.Drill.Name == r })
			s := states[i]
			if s.Last != nil { // still the latest that is known
				code = worstCode(code, s.Last.Status)
			}
			if _, looked := newest[r]; o.due && !looked {
				newest[r] = newestBackup(ctx, s.Drill)
			}
			if newest[r] == model.Fail || newest[r] == model.Error {
				code = worstCode(code, newest[r])
				fmt.Fprintf(stderr, "undisaster: %s: its newest backup is too old or cannot be looked up.\n", r)
			}
			if s.Overdue {
				code = worstCode(code, model.Fail)
			}
		}
	}
	if o.json {
		if err := writeJSON(stdout, slices.DeleteFunc(results, func(r *model.Result) bool { return r == nil })); err != nil {
			return 2, err
		}
	}
	if o.html != "" || o.metrics != "" {
		states, err := allStates(cfg, time.Now())
		for _, res := range unsaved { // or a page would show the result before
			i := slices.IndexFunc(states, func(s report.State) bool { return s.Drill.Name == res.Drill })
			if i >= 0 {
				states[i].Add(res)
			}
		}
		if err == nil {
			err = writePages(o, states)
		}
		if err != nil {
			return worstCode(code, model.Error), err
		}
	}
	return code, nil
}

func writePages(o options, states []report.State) error {
	var errs []error
	if o.html != "" {
		errs = append(errs, writeFile(o.html, 0o600, func(w io.Writer) error { return report.HTML(w, states, time.Now()) }))
	}
	if o.metrics != "" {
		// Prometheus runs as another user. The metrics name drills, and nothing in them.
		errs = append(errs, writeFile(o.metrics, 0o644, func(w io.Writer) error { return report.Metrics(w, states, time.Now()) }))
	}
	return errors.Join(errs...)
}

func triedAt(s report.State) time.Time {
	if s.Last == nil || s.Last.Started.After(time.Now()) { // the clock was wrong then
		return time.Time{}
	}
	return s.Last.Started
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

// allStates is where this machine's drills stand, and those of other machines.
func allStates(cfg *model.Config, now time.Time) ([]report.State, error) {
	own, err := report.Status(cfg, now)
	if err != nil {
		return nil, err
	}
	return append(own, report.Others(cfg.Others, now)...), nil
}

func status(cfg *model.Config, o options, stdout io.Writer) (int, error) {
	now := time.Now()
	states, err := allStates(cfg, now)
	if err != nil {
		return 2, err
	}
	if err := writePages(o, states); err != nil {
		return 2, err
	}
	if o.json {
		if err := writeJSON(stdout, report.Rows(states)); err != nil {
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

// cleanMoved clears the work folders and engines that earlier runs used, if the config
// has changed since, and then remembers the present ones.
func cleanMoved(ctx context.Context, cfg *model.Config) error {
	type place struct{ WorkDir, Engine string }
	file := filepath.Join(cfg.StateDir, "places.json")
	var known []place
	if text, err := os.ReadFile(file); err == nil {
		_ = json.Unmarshal(text, &known)
	}
	now := place{cfg.WorkDir, cfg.Engine}
	keep := []place{now}
	var errs []error
	for _, p := range known {
		if p == now {
			continue
		}
		if err := cleanPlace(ctx, p.WorkDir, p.Engine, p.WorkDir == cfg.WorkDir); err != nil {
			keep = append(keep, p)
			errs = append(errs, fmt.Errorf("the earlier work folder %s: %w", p.WorkDir, err))
		}
	}
	if !slices.Equal(keep, known) {
		if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
			return errors.Join(append(errs, err)...)
		}
		errs = append(errs, writeFile(file, 0o600, func(w io.Writer) error { return writeJSON(w, keep) }))
	}
	return errors.Join(errs...)
}

func cleanPlace(ctx context.Context, workDir, name string, locked bool) error {
	if _, err := os.Stat(workDir); errors.Is(err, os.ErrNotExist) {
		return nil // an unmounted or deleted folder; its containers stop by themselves
	}
	if !locked {
		unlock, err := drill.Lock(workDir)
		if err != nil {
			return err
		}
		defer unlock()
	}
	eng, err := engine.New(name, drill.Scope(workDir))
	if err != nil {
		if drill.Leftovers(workDir) {
			return err
		}
		return drill.Clean(ctx, workDir, nil)
	}
	return drill.Clean(ctx, workDir, eng)
}

func clean(ctx context.Context, cfg *model.Config, stdout io.Writer) (int, error) {
	unlock, err := drill.Lock(cfg.WorkDir)
	if err != nil {
		return 2, err
	}
	defer unlock()
	eng, err := engine.New(cfg.Engine, drill.Scope(cfg.WorkDir))
	if err != nil {
		if needsEngine(cfg.Drills) || drill.Leftovers(cfg.WorkDir) {
			return 2, err
		}
		eng = nil
	}
	if err := errors.Join(drill.Clean(ctx, cfg.WorkDir, eng), cleanMoved(ctx, cfg)); err != nil {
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

func writeFile(path string, mode os.FileMode, write func(io.Writer) error) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".undisaster-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	// A page made readable for others stays readable.
	if old, err := os.Stat(path); err == nil && old.Mode().IsRegular() {
		mode = old.Mode().Perm()
	}
	if err := errors.Join(f.Chmod(mode), write(f), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func colourful() bool {
	return os.Getenv("NO_COLOR") == "" && !strings.EqualFold(os.Getenv("TERM"), "dumb")
}

func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	i, err := f.Stat()
	if err != nil || i.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	null, err := os.Stat(os.DevNull) // it is a character device too
	return err != nil || !os.SameFile(i, null)
}
