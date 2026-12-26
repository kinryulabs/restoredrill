// Package drill runs one restore drill from start to clean-up.
package drill

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/kinryulabs/restoredrill/internal/check"
	"github.com/kinryulabs/restoredrill/internal/model"
	"github.com/kinryulabs/restoredrill/internal/source"
)

const (
	marker         = ".restoredrill-run"
	spaceMargin    = 1 << 30
	cleanupTimeout = 3 * time.Minute
	defaultReady   = 3 * time.Minute
)

// Runner carries what a drill needs. Engine may be nil when the recipe has no services.
type Runner struct {
	WorkDir string
	Source  model.Source
	Engine  model.Engine
	Helpers []string  // images the engine needs for itself
	Log     io.Writer // progress and container logs; may contain app output, so it is never stored
}

func (r *Runner) logf(format string, a ...any) {
	if r.Log != nil {
		fmt.Fprintf(r.Log, format+"\n", a...)
	}
}

// Lock allows one restoredrill at a time per work folder and per user, so that
// clearing stale runs can never remove a drill that is still going. The per-user
// lock matters because two configs can share one container engine.
func Lock(workDir string) (unlock func(), err error) {
	dirs := []string{workDir}
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, filepath.Join(home, ".local", "state", "restoredrill"))
	}
	var held []*os.File
	unlock = func() {
		for _, f := range held {
			f.Close()
		}
	}
	for i, dir := range dirs {
		if i > 0 && filepath.Clean(dir) == filepath.Clean(workDir) {
			continue // a second lock on the same file would block ourselves
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			unlock()
			return nil, err
		}
		f, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			unlock()
			return nil, err
		}
		held = append(held, f)
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			unlock()
			return nil, errors.New("another restoredrill is already running")
		}
	}
	return unlock, nil
}

// Clean removes whatever earlier, interrupted runs left behind. Hold Lock first.
func Clean(ctx context.Context, workDir string, eng model.Engine) error {
	var errs []error
	if eng != nil {
		errs = append(errs, eng.Cleanup(ctx, ""))
	}
	entries, err := os.ReadDir(workDir)
	if err != nil && !os.IsNotExist(err) {
		errs = append(errs, err)
	}
	for _, e := range entries {
		dir := filepath.Join(workDir, e.Name())
		if !e.IsDir() {
			continue
		}
		if _, err := os.Lstat(filepath.Join(dir, marker)); err != nil {
			continue // not ours
		}
		errs = append(errs, removeTree(ctx, eng, dir))
	}
	return errors.Join(errs...)
}

func removeTree(ctx context.Context, eng model.Engine, dir string) error {
	if eng != nil {
		return eng.RemoveTree(ctx, dir)
	}
	// Restored folders can be read-only, which stops their contents being deleted.
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if d != nil && d.IsDir() {
			_ = os.Chmod(p, 0o700)
		}
		return nil
	})
	return os.RemoveAll(dir)
}

// outcome is an error that already knows whether it speaks against the backup.
type outcome struct {
	status model.Status
	claim  string
	detail string
}

func (o *outcome) Error() string { return o.detail }

func failed(claim, format string, a ...any) error {
	return &outcome{model.Fail, claim, fmt.Sprintf(format, a...)}
}

func unproven(claim, format string, a ...any) error {
	return &outcome{model.Error, claim, fmt.Sprintf(format, a...)}
}

// sourceError blames the backup only when the source knows the backup is at fault,
// and not, say, the network or a full disk.
func sourceError(claim, prefix string, err error) error {
	if source.BackupAtFault(err) {
		return failed(claim, "%s%v", prefix, err)
	}
	return unproven(claim, "%s%v", prefix, err)
}

// Run carries out the drill. It always returns a Result and always cleans up.
func (r *Runner) Run(parent context.Context, d model.Drill) (res model.Result) {
	id := make([]byte, 6)
	_, _ = rand.Read(id)
	res = model.Result{Drill: d.Name, RunID: hex.EncodeToString(id), Started: time.Now(), Status: model.Pass}

	ctx, cancel := context.WithTimeout(parent, d.Timeout.Or(time.Hour))
	defer cancel()

	runDir := filepath.Join(r.WorkDir, res.RunID)
	defer func() {
		if p := recover(); p != nil {
			add(&res, model.CheckResult{Name: "The drill ran", Type: "drill", Status: model.Error, Detail: fmt.Sprintf("restoredrill hit a bug: %v", p)})
		}
		cctx, done := context.WithTimeout(context.WithoutCancel(parent), cleanupTimeout)
		defer done()
		if err := r.cleanup(cctx, res.RunID, runDir); err != nil {
			add(&res, model.CheckResult{Name: "Everything was cleaned up", Type: "cleanup", Status: model.Error,
				Detail: "Some restored data may be left behind. Run `restoredrill clean`. " + err.Error()})
		}
		res.Seconds = time.Since(res.Started).Seconds()
		res.Summary = summary(res)
	}()

	if err := r.run(ctx, d, runDir, &res); err != nil {
		var o *outcome
		if !errors.As(err, &o) {
			o = &outcome{model.Error, "The drill ran", err.Error()}
		}
		// Running out of time or being stopped says nothing about the backup.
		if ctx.Err() != nil {
			o = &outcome{model.Error, o.claim, "The drill was stopped before it finished."}
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				o.detail = fmt.Sprintf("The drill took longer than its limit of %s.", d.Timeout.Or(time.Hour))
			}
		}
		add(&res, model.CheckResult{Name: o.claim, Type: "drill", Status: o.status, Detail: o.detail})
	}
	return res
}

func add(res *model.Result, c model.CheckResult) {
	res.Checks = append(res.Checks, c)
	res.Status = model.Worst(res.Status, c.Status)
}

func summary(res model.Result) string {
	switch res.Status {
	case model.Pass:
		return fmt.Sprintf("%s came back: restored and checked in %s.", res.Drill, time.Duration(res.Seconds*float64(time.Second)).Round(time.Second))
	case model.Fail:
		for _, c := range res.Checks {
			if c.Status == model.Fail {
				return fmt.Sprintf("%s would not fully come back: %s", res.Drill, c.Detail)
			}
		}
	}
	for _, c := range res.Checks {
		if c.Status == model.Error {
			return fmt.Sprintf("%s could not be tested: %s", res.Drill, c.Detail)
		}
	}
	return res.Drill + " could not be tested."
}

func (r *Runner) cleanup(ctx context.Context, runID, runDir string) error {
	var errs []error
	if r.Engine != nil {
		errs = append(errs, r.Engine.Cleanup(ctx, runID))
	}
	if _, err := os.Lstat(runDir); err == nil {
		errs = append(errs, removeTree(ctx, r.Engine, runDir))
	}
	return errors.Join(errs...)
}

func (r *Runner) run(ctx context.Context, d model.Drill, runDir string, res *model.Result) error {
	rec := d.Loaded
	if rec == nil || len(rec.Checks) == 0 {
		return errors.New("this drill has no checks, so it would prove nothing")
	}
	if len(rec.Services) > 0 && r.Engine == nil {
		return unproven("The app started", "This recipe starts containers, and neither podman nor docker was found.")
	}

	r.logf("%s: looking for the newest snapshot", d.Name)
	snap, err := r.Source.Latest(ctx)
	if err != nil {
		return sourceError("The backup can be opened", "", err)
	}
	res.Snapshot = snap
	if limit := d.MaxAge.D(); limit > 0 {
		age := time.Since(snap.Time)
		c := model.CheckResult{Name: "The newest backup is recent", Type: "age", Status: model.Pass,
			Detail: fmt.Sprintf("The newest backup is %s old; the limit is %s.", human(age), human(limit))}
		if age > limit {
			c.Status = model.Fail
		}
		add(res, c)
	}

	if err := os.MkdirAll(runDir, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(runDir, marker), nil, 0o600); err != nil {
		return err
	}
	size, err := r.Source.Size(ctx, snap)
	if err != nil {
		return sourceError("There is room to restore", "Could not work out how large the restore is: ", err)
	}
	if free := freeBytes(runDir); size+spaceMargin > free {
		return unproven("There is room to restore", "The restore needs %s plus some room to work, and only %s is free. Set work_dir to a larger disk.", bytesText(size), bytesText(free))
	}

	if len(rec.Services) > 0 {
		images := append([]string{}, r.Helpers...)
		for _, s := range rec.Services {
			images = append(images, s.Image)
		}
		for _, img := range images {
			r.logf("%s: getting image %s", d.Name, img)
			if err := r.Engine.Pull(ctx, img); err != nil {
				return unproven("The app started", "Could not get the image %s: %v", img, err)
			}
		}
	}

	root := filepath.Join(runDir, "data")
	if err := os.Mkdir(root, 0o755); err != nil {
		return err
	}
	r.logf("%s: restoring %s", d.Name, bytesText(size))
	began := time.Now()
	if err := r.Source.Restore(ctx, snap, root); err != nil {
		return sourceError("The backup restores", "The restore did not finish: ", err)
	}
	res.RestoreSeconds = time.Since(began).Seconds()
	res.RestoredBytes = treeBytes(root)
	add(res, model.CheckResult{Name: "The backup restores", Type: "restore", Status: model.Pass, Seconds: res.RestoreSeconds,
		Detail: fmt.Sprintf("Restored %s in %s.", bytesText(res.RestoredBytes), time.Since(began).Round(100*time.Millisecond))})

	env := &model.Env{RunID: res.RunID, Root: root, Snapshot: snap, Engine: r.Engine,
		Services: map[string]model.Service{}, Containers: map[string]string{}}
	// Checks that only read the restored data run before anything starts: an app
	// writes on start-up, which could make a stale backup look fresh.
	if err := r.checks(ctx, d, env, res, false); err != nil {
		return err
	}
	for _, svc := range rec.Services {
		if err := r.startService(ctx, d.Name, runDir, env, svc); err != nil {
			return err
		}
	}
	return r.checks(ctx, d, env, res, true)
}

func needsApp(c model.Check) bool {
	return c.Service != "" || c.Type == "http"
}

func (r *Runner) checks(ctx context.Context, d model.Drill, env *model.Env, res *model.Result, app bool) error {
	for _, c := range d.Loaded.Checks {
		if needsApp(c) != app {
			continue
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		r.logf("%s: checking: %s", d.Name, c.Name)
		result := check.Run(ctx, env, c)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		add(res, result)
	}
	return nil
}

func (r *Runner) startService(ctx context.Context, drill, runDir string, env *model.Env, svc model.Service) error {
	claim := fmt.Sprintf("%s starts with the restored data", svc.Name)
	binds := map[string]string{}
	for _, m := range svc.Mounts {
		host, err := check.Resolve(env.Root, m.From)
		if err != nil {
			return failed(claim, "The backup does not contain %s, which %s needs.", m.From, svc.Name)
		}
		if prev, dup := binds[host]; dup {
			return unproven(claim, "The recipe mounts %s at both %s and %s.", m.From, prev, m.To)
		}
		binds[host] = m.To
	}

	r.logf("%s: starting %s", drill, svc.Name)
	id, err := r.Engine.Start(ctx, env.RunID, svc, binds)
	if err != nil {
		r.logf("--- %s: %v ---\n%s\n---", svc.Name, err, r.containerLogs(ctx, id))
		return unproven(claim, "The container for %s could not be started. Run with --verbose to see why.", svc.Name)
	}
	env.Services[svc.Name], env.Containers[svc.Name] = svc, id

	if err := r.waitReady(ctx, env, svc, id); err != nil {
		r.logf("--- last output from %s ---\n%s\n---", svc.Name, r.containerLogs(ctx, id))
		// A service that has seen no restored data yet cannot speak against the backup.
		if len(svc.Mounts) == 0 && len(env.Services) == 1 {
			return unproven(claim, "%s did not start: %v", svc.Name, err)
		}
		return failed(claim, "%s did not start properly on the restored data: %v. Run with --verbose to see its output.", svc.Name, err)
	}
	if svc.Load != nil {
		r.logf("%s: loading the database dump", drill)
		if err := r.load(ctx, runDir, env, svc, id); err != nil {
			return err
		}
	}
	for _, argv := range svc.Setup {
		if _, err := r.Engine.Exec(ctx, id, argv, nil); err != nil {
			r.logf("--- set-up command in %s: %v ---", svc.Name, err)
			return failed(claim, "The set-up command %q did not work in %s. Run with --verbose to see why.", argv[0], svc.Name)
		}
	}
	return nil
}

func (r *Runner) containerLogs(ctx context.Context, id string) string {
	if id == "" {
		return ""
	}
	return r.Engine.Logs(ctx, id, 60)
}

func (r *Runner) waitReady(ctx context.Context, env *model.Env, svc model.Service, id string) error {
	limit := svc.Ready.Timeout.Or(defaultReady)
	deadline := time.Now().Add(limit)
	last := errors.New("no answer yet")
	for {
		up, err := r.Engine.Running(ctx, id)
		if err != nil {
			return err
		}
		if !up {
			return errors.New("it stopped by itself")
		}
		if last = r.probe(ctx, env.RunID, svc, id); last == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("not ready after %s (%v)", limit, last)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func (r *Runner) probe(ctx context.Context, runID string, svc model.Service, id string) error {
	if len(svc.Ready.Exec) > 0 {
		if _, err := r.Engine.Exec(ctx, id, svc.Ready.Exec, nil); err != nil {
			return errors.New("its readiness command fails")
		}
	}
	if p := svc.Ready.HTTP; p != nil {
		status, body, err := r.Engine.HTTP(ctx, runID, *p)
		if err != nil {
			return errors.New("it does not answer")
		}
		want := p.Status
		if want == 0 {
			want = 200
		}
		if status != want {
			return fmt.Errorf("it answers HTTP %d, not %d", status, want)
		}
		if !strings.Contains(body, p.Contains) {
			return fmt.Errorf("its answer does not contain %q", p.Contains)
		}
	}
	return nil
}

func treeBytes(root string) (n int64) {
	_ = filepath.WalkDir(root, func(_ string, e os.DirEntry, err error) error {
		if err == nil && e.Type().IsRegular() {
			if i, err := e.Info(); err == nil {
				n += i.Size()
			}
		}
		return nil
	})
	return n
}

func freeBytes(dir string) int64 {
	var s syscall.Statfs_t
	if syscall.Statfs(dir, &s) != nil {
		return 0
	}
	return int64(s.Bavail) * int64(s.Bsize)
}

func bytesText(n int64) string {
	v, unit := float64(n), "bytes"
	for _, u := range []string{"KB", "MB", "GB", "TB"} {
		if v < 1000 {
			break
		}
		v, unit = v/1000, u
	}
	if unit == "bytes" {
		return fmt.Sprintf("%d bytes", n)
	}
	return fmt.Sprintf("%.1f %s", v, unit)
}

func human(d time.Duration) string {
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%d min", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h", int(d.Hours()))
	}
	return fmt.Sprintf("%d days", int(d.Hours()/24))
}
