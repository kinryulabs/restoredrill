// Package drill runs one restore drill from start to clean-up.
package drill

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	mrand "math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/kinryulabs/undisaster/internal/check"
	"github.com/kinryulabs/undisaster/internal/disk"
	"github.com/kinryulabs/undisaster/internal/engine"
	"github.com/kinryulabs/undisaster/internal/model"
	"github.com/kinryulabs/undisaster/internal/source"
)

const (
	marker         = ".undisaster-run"
	cleanupTimeout = 10 * time.Minute // a busy machine can take long, and giving up leaves data behind
	defaultReady   = 3 * time.Minute
	probeTimeout   = 10 * time.Second
)

// settle is how long an app must stay up after everything has started.
var settle = 5 * time.Second

// Runner carries what a drill needs. Engine may be nil when the recipe has no services.
type Runner struct {
	guardEvery time.Duration               // for tests; 2 s if 0
	diskFree   func(string) (int64, error) // for tests; disk.Free if nil

	WorkDir string
	Source  model.Source
	Engine  model.Engine
	// NoEngine says why there is no Engine.
	NoEngine string
	// Budget is shared by drills that run at the same time.
	Budget  *Budget
	Shared  *Shared
	Helpers []string  // images the engine needs for itself
	Steps   io.Writer // what is going on, one line per step
	// Before is the last result that passed, which the size of this one is compared with.
	Before *model.Result
	// Seed, if set, picks the same files for a sample as the drill did that had it.
	Seed int64
	Log  io.Writer // container logs; they may contain app output, so they are never stored
}

func (r *Runner) logf(format string, a ...any) {
	if r.Log != nil {
		fmt.Fprintln(r.Log, engine.Clean(fmt.Sprintf(format, a...)))
	}
}

func (r *Runner) stepf(format string, a ...any) {
	if r.Steps != nil {
		fmt.Fprintln(r.Steps, engine.Clean(fmt.Sprintf(format, a...)))
	}
}

// ErrRunning means that another undisaster holds the lock.
var ErrRunning = errors.New("another undisaster is already running")

// Lock takes the work folder for this process, so that clearing stale runs can
// never remove a drill that is still going. The engine's scope is tied to the same folder.
func Lock(workDir string) (unlock func(), err error) {
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(workDir, ".lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("%w with the work folder %s", ErrRunning, workDir)
	}
	return func() { f.Close() }, nil
}

// Scope names the containers that belong to a work folder.
func Scope(workDir string) string {
	if real, err := filepath.EvalSymlinks(workDir); err == nil {
		workDir = real
	}
	sum := sha256.Sum256([]byte(filepath.Clean(workDir)))
	return hex.EncodeToString(sum[:6])
}

var runDirName = regexp.MustCompile(`^[0-9a-f]{12}$`)

// Leftovers reports whether an earlier run left anything in workDir.
func Leftovers(workDir string) bool {
	entries, _ := os.ReadDir(workDir)
	for _, e := range entries {
		if e.IsDir() && runDirName.MatchString(e.Name()) {
			return true
		}
	}
	return false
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
			// An orphaned restore can recreate a folder after its marker is gone. It is
			// not provably ours, so it is reported and not deleted.
			if runDirName.MatchString(e.Name()) {
				errs = append(errs, fmt.Errorf("%s looks like restored data from a drill that was killed; delete it if you did not put it there", dir))
			}
			continue
		}
		errs = append(errs, removeTree(ctx, eng, dir))
	}
	return errors.Join(errs...)
}

func removeTree(ctx context.Context, eng model.Engine, dir string) error {
	if eng != nil {
		return eng.RemoveTree(ctx, dir)
	}
	if err := makeWritable(dir); err != nil {
		return err
	}
	return engine.RemoveOwn(ctx, dir)
}

// makeWritable lets the contents of read-only restored folders be deleted. It does not
// follow links.
func makeWritable(dir string) error {
	return filepath.WalkDir(dir, func(p string, d os.DirEntry, _ error) error {
		if d != nil && d.IsDir() {
			_ = os.Chmod(p, 0o700)
		}
		return nil
	})
}

// outcome is an error that already knows whether it speaks against the backup.
type outcome struct {
	status model.Status
	claim  string
	detail string
	cause  error // what a source said, if it was one
}

func (o *outcome) Error() string { return o.detail }

func failed(claim, format string, a ...any) error {
	return &outcome{status: model.Fail, claim: claim, detail: fmt.Sprintf(format, a...)}
}

func unproven(claim, format string, a ...any) error {
	return &outcome{status: model.Error, claim: claim, detail: fmt.Sprintf(format, a...)}
}

// sourceError blames the backup only when the source knows the backup is at fault,
// and not, say, the network or a full disk.
func sourceError(claim, prefix string, err error) error {
	if source.BackupAtFault(err) {
		return failed(claim, "%s%v", prefix, err)
	}
	return &outcome{status: model.Error, claim: claim, detail: prefix + err.Error(), cause: err}
}

// Run carries out the drill. It always returns a Result and always cleans up.
func (r *Runner) Run(parent context.Context, d model.Drill) (res model.Result) {
	res = model.Result{Drill: d.Name, Fingerprint: d.Fingerprint, Backup: d.Backup, RunID: newID(), Started: time.Now(), Status: model.Pass}

	ctx, cancel := context.WithTimeout(parent, d.Timeout.Or(time.Hour))
	defer cancel()
	ctx, full := context.WithCancelCause(ctx)
	defer full(nil)
	go r.guardDisk(ctx, full)

	runDir := filepath.Join(r.WorkDir, res.RunID)
	defer func() { r.Budget.free(res.RunID) }() // once the files are gone
	defer func() {
		if p := recover(); p != nil {
			add(&res, model.CheckResult{Name: "The drill ran", Type: "drill", Status: model.Error, Detail: fmt.Sprintf("undisaster hit a bug: %v", p)})
		}
		cctx, done := context.WithTimeout(context.WithoutCancel(parent), cleanupTimeout)
		defer done()
		err := r.cleanup(cctx, res.RunID, runDir)
		if id := r.Shared.done(d); id != "" {
			err = errors.Join(err, removeTree(cctx, r.Engine, filepath.Join(r.WorkDir, id)))
			r.Budget.free(id)
		}
		if err != nil {
			add(&res, model.CheckResult{Name: "Everything was cleaned up", Type: "cleanup", Status: model.Error,
				Detail: "Some restored data may be left behind. Run `undisaster clean`. " + err.Error()})
		}
		res.Seconds = time.Since(res.Started).Seconds()
		res.Summary = summary(res)
	}()

	err := r.run(ctx, d, runDir, &res)
	if d.SampleBytes > 0 {
		res.SampleSeed = r.Seed // also if a picked file could not even be restored
	}
	if err != nil {
		var o *outcome
		if !errors.As(err, &o) {
			o = &outcome{status: model.Error, claim: "The drill ran", detail: err.Error()}
		}
		var slow *source.Stopped
		complained := errors.As(o.cause, &slow) && slow.Complaint != ""
		// Running out of time or being stopped says nothing about the backup.
		if ctx.Err() != nil {
			o = &outcome{status: model.Error, claim: o.claim, detail: "The drill was stopped before it finished."}
			if errors.Is(context.Cause(ctx), disk.ErrFull) {
				o.detail = "The disk was filling up, so the drill was stopped before it could harm anything else. " + context.Cause(ctx).Error()
			} else if errors.Is(ctx.Err(), context.DeadlineExceeded) && complained {
				o.detail = fmt.Sprintf("The drill took longer than its limit of %s. restic said: %s", d.Timeout.Or(time.Hour), slow.Complaint)
			} else if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				o.detail = fmt.Sprintf("The drill took longer than its limit of %s. Raise timeout in this drill, or list just the folders the recipe needs under include in the source.", d.Timeout.Or(time.Hour))
				if d.Source.Type == "command" {
					o.detail = fmt.Sprintf("The drill took longer than its limit of %s. See whether the commands of the source end when you run them by hand, or raise timeout in this drill.", d.Timeout.Or(time.Hour))
				}
			}
		}
		add(&res, model.CheckResult{Name: o.claim, Type: "drill", Status: o.status, Detail: o.detail})
	}
	return res
}

// Budget keeps drills that run at the same time from counting on the same free space.
type Budget struct {
	mu   sync.Mutex
	held map[string]int64
}

func (b *Budget) claim(run, dir string, size int64) error {
	if b == nil {
		return disk.Room(dir, size)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	need := size
	for _, n := range b.held { // partly on the disk already, so this errs on the safe side
		need += n
	}
	if err := disk.Room(dir, need); err != nil {
		return err
	}
	if b.held == nil {
		b.held = map[string]int64{}
	}
	b.held[run] = size
	return nil
}

func (b *Budget) free(run string) {
	if b != nil {
		b.mu.Lock()
		defer b.mu.Unlock()
		delete(b.held, run)
	}
}

// guardDisk stops the drill before it fills a disk that live apps also use. A small dump
// can grow into a large database, in a place that the check before the restore never saw.
func (r *Runner) guardDisk(ctx context.Context, stop context.CancelCauseFunc) {
	every, free := cmp.Or(r.guardEvery, 2*time.Second), r.diskFree
	if free == nil {
		free = disk.Free
	}
	places := []string{r.WorkDir}
	if r.Engine != nil {
		places = append(places, r.Engine.Storage())
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
		for _, p := range places {
			// Docker's folder may be hidden from this user.
			if left, err := free(p); err == nil && left < disk.Margin/2 {
				stop(fmt.Errorf("%w: %s are left at %s", disk.ErrFull, disk.Text(left), p))
				return
			}
		}
	}
}

func add(res *model.Result, c model.CheckResult) {
	res.Checks = append(res.Checks, c)
	res.Status = model.Worst(res.Status, c.Status)
}

func summary(res model.Result) string {
	switch res.Status {
	case model.Pass:
		if res.UnopenedFiles > 0 {
			return fmt.Sprintf("%s came back, judging by a sample: %d of its %d files were not opened.", res.Drill, res.UnopenedFiles, res.UnopenedFiles+res.RestoredFiles)
		}
		return fmt.Sprintf("%s came back: restored and checked in %s.", res.Drill, time.Duration(res.Seconds*float64(time.Second)).Round(time.Second))
	case model.Fail:
		// That the backup shrank says less than what is missing from it.
		for _, shrink := range []bool{false, true} {
			for _, c := range res.Checks {
				if c.Status == model.Fail && (c.Type == "shrink") == shrink {
					return fmt.Sprintf("%s would not fully come back: %s (Check: %s)", res.Drill, c.Detail, c.Name)
				}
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
		return unproven("The app started", "This recipe starts containers: %s", r.NoEngine)
	}

	newest := "newest"
	if d.Source.OlderThan > 0 {
		newest = "tested"
	}
	r.stepf("%s: looking for the newest snapshot", d.Name)
	snap, err := r.Source.Latest(ctx)
	if err != nil {
		return sourceError("The backup can be opened", "", err)
	}
	res.Snapshot = snap
	if limit := d.MaxAge.D(); limit > 0 {
		age := time.Since(snap.Time)
		c := model.CheckResult{Name: "The newest backup is recent", Type: "age", Status: model.Pass,
			Detail: fmt.Sprintf("The %s backup is %s old; the limit is %s.", newest, human(age), human(limit))}
		if d.Source.Type == "dir" && d.Source.DatedBy == "" {
			c.Detail = fmt.Sprintf("The newest file in the backup is %s old; the limit is %s. If files can stay unchanged for longer, use dated_by.", human(age), human(limit))
		}
		switch {
		case age < -24*time.Hour:
			c.Status = model.Error
			c.Detail = "The newest backup is dated in the future, so its age cannot be judged. Check this machine's clock, and for a plain folder look for a file with a wrong date."
		case snap.OldByName(limit):
			c.Status = model.Error
			c.Detail = fmt.Sprintf("The newest backup has the date %s in its name, but its file is new; the limit is %s. Old backups may be copied again and again. If the date means something else, name the file without *.", snap.Named.Format("2 Jan 2006"), human(limit))
		case age > limit:
			c.Status = model.Fail
		}
		add(res, c)
	}

	if err := newRunDir(runDir); err != nil {
		return err
	}
	if len(rec.Services) > 0 {
		images := append([]string{}, r.Helpers...)
		for _, s := range rec.Services {
			images = append(images, s.Image)
		}
		for _, img := range images {
			r.stepf("%s: getting image %s", d.Name, img)
			if err := r.Engine.Pull(ctx, img); err != nil {
				return unproven("The app started", "Could not get the image %s: %v", img, err)
			}
		}
	}

	t, again, err := r.restored(ctx, d, snap, runDir, res.RunID)
	if err != nil {
		return err
	}
	root := t.root
	res.RestoreSeconds, res.RestoredFiles, res.RestoredBytes = t.took.Seconds(), t.files, t.bytes
	c := model.CheckResult{Name: "The backup restores", Type: "restore", Status: model.Pass, Seconds: res.RestoreSeconds,
		Detail: fmt.Sprintf("Restored %s in %s.", disk.Text(t.bytes), t.took.Round(100*time.Millisecond))}
	if t.remark != "" {
		c.Detail += " Its command said: " + t.remark
	}
	if again {
		c.Detail += " Another drill on the same backup had already done it."
	}
	env := &model.Env{RunID: res.RunID, Root: root, Snapshot: snap, Engine: r.Engine,
		Services: map[string]model.Service{}, Containers: map[string]string{}}
	if t.part != nil {
		env.Unopened = t.left.has
		res.UnopenedFiles, res.UnopenedBytes = t.left.files, t.left.bytes
		c.Detail += fmt.Sprintf(" Of the %d files in the sampled folders, %d were picked at random; the others were only looked up in the backup's own list.", t.part.rest.files, len(t.part.picked))
		if n := t.part.tooLarge; n > 0 {
			c.Detail += fmt.Sprintf(" %d are larger than sample allows (%s), so no drill ever opens them.", n, disk.Text(d.SampleBytes))
		}
	}
	add(res, c)

	early := func(claim, detail string) error { // an error if a backup job is at work
		var o *outcome
		if err := stillWritten(d, t, rec.Services, failed(claim, "%s", detail)); errors.As(err, &o) && o.status == model.Error {
			return err
		}
		return nil
	}
	for _, s := range rec.Services {
		if s.Load == nil {
			continue
		}
		if p, err := check.Resolve(root, s.Load.Dump); err == nil {
			if info, err := os.Lstat(p); err == nil && info.Mode().IsRegular() && info.Size() == 0 {
				if err := early("The database dump is complete", fmt.Sprintf("The dump %s is empty.", filepath.Base(p))); err != nil {
					return err
				}
			}
		}
	}
	small, ok := shrunk(d, r.Before, res)
	// While a dump may still be being written, what is missing says nothing. That is known
	// once the dump has been looked at.
	wait := ok && small.Status == model.Fail && early(small.Name, small.Detail) != nil
	if ok && !wait {
		add(res, small)
	}

	// Each check runs as early as it can. An app writes on start-up, which could make a
	// stale backup look fresh, and may take over the restored files. And when an app
	// does not start, the earlier answers say why.
	if err := r.checks(ctx, d, env, res, afterRestore); err != nil {
		return err
	}
	for _, s := range rec.Services {
		if s.Load == nil {
			continue
		}
		if p, err := check.Resolve(root, s.Load.Dump); err == nil {
			if info, err := os.Lstat(p); err == nil && env.OnlyListed(info) {
				return unproven("The database dump is there", "The dump %s is in a folder that the recipe allows to sample, and was not picked. Leave out sample.", s.Load.Dump)
			}
		}
	}
	plans, err := prepare(ctx, runDir, root, rec.Services)
	if err != nil {
		return stillWritten(d, t, rec.Services, err)
	}
	if wait {
		if p := growing(d, t, rec.Services); p != "" {
			return stillGrowing(small.Name, p)
		}
		add(res, small)
	}
	for i, svc := range rec.Services {
		if err := r.startService(ctx, d.Name, env, svc, plans[i]); err != nil {
			return stillWritten(d, t, rec.Services[i:i+1], err)
		}
		if err := r.checks(ctx, d, env, res, svc.Name); err != nil {
			return err
		}
	}
	started := time.Now()
	if err := r.checks(ctx, d, env, res, afterStart); err != nil {
		return err
	}
	return r.stillUp(ctx, rec.Services, env, started)
}

// growing returns the dump in a backup folder that has changed since it was copied, if one
// has. A backup job is at work there.
func growing(d model.Drill, t *tree, services []model.Service) string {
	if d.Source.Type != "dir" {
		return ""
	}
	for _, s := range services {
		if s.Load == nil {
			continue
		}
		p, err := check.Resolve(t.root, s.Load.Dump)
		if err != nil {
			continue
		}
		rel, _ := filepath.Rel(t.root, p)
		was, err1 := os.Lstat(p)
		is, err2 := os.Stat(filepath.Join(d.Source.Path, rel))
		// Not every disk keeps a file's time to the second.
		if err1 == nil && err2 == nil && (is.Size() != was.Size() || is.ModTime().Sub(was.ModTime()) > 2*time.Second) {
			return p
		}
	}
	return ""
}

func stillGrowing(claim, dump string) error {
	return unproven(claim, "The dump %s was still being written while this drill ran. Run the drill after the backup job has ended.", filepath.Base(dump))
}

// stillWritten turns a failure to load a dump into an error if the dump in a backup folder
// has changed since it was copied, or had only a moment before.
func stillWritten(d model.Drill, t *tree, services []model.Service, err error) error {
	var o *outcome
	if d.Source.Type != "dir" || !errors.As(err, &o) || o.status != model.Fail {
		return err
	}
	if p := growing(d, t, services); p != "" {
		return stillGrowing(o.claim, p)
	}
	for _, s := range services {
		if s.Load == nil {
			continue
		}
		p, err := check.Resolve(t.root, s.Load.Dump)
		if err != nil {
			continue
		}
		if info, err := os.Lstat(p); err == nil && info.ModTime().After(t.began.Add(-source.StillWritten)) {
			return unproven(o.claim, "%s But the dump had changed only a moment before, so it may still be being written. If the backup job has ended, the dump is broken.", o.detail)
		}
	}
	return err
}

// tree is a restored backup.
type tree struct {
	root         string
	began        time.Time // the restore
	took         time.Duration
	files, bytes int64
	remark       string    // what the program that restored it had to say
	part         *sampling // nil when all of it was restored
	left         *unopened
}

// restored returns the backup restored for this drill, or for several of them.
func (r *Runner) restored(ctx context.Context, d model.Drill, snap model.Snapshot, runDir, runID string) (t *tree, again bool, err error) {
	if k := r.Shared.find(d); k != nil {
		t, again, err = k.get(ctx, snap, func() (*tree, string, error) {
			id := newID()
			dir := filepath.Join(r.WorkDir, id)
			t, err := (*tree)(nil), newRunDir(dir)
			if err == nil {
				t, err = r.restore(ctx, d, snap, dir, id)
			}
			if err != nil {
				cctx, done := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
				defer done()
				err = errors.Join(err, removeTree(cctx, r.Engine, dir))
				r.Budget.free(id)
			}
			return t, id, err
		})
		if t != nil || err != nil {
			return t, again, err
		}
	}
	t, err = r.restore(ctx, d, snap, runDir, runID)
	return t, false, err
}

func (r *Runner) restore(ctx context.Context, d model.Drill, snap model.Snapshot, dir, runID string) (*tree, error) {
	part, size, err := r.plan(ctx, d, snap, filepath.Join(dir, "list"))
	if err != nil {
		return nil, err
	}
	if err := r.Budget.claim(runID, dir, size); err != nil {
		return nil, unproven("There is room to restore", "The restore does not fit: %v. Set work_dir to a larger disk, or list just the folders the recipe needs under include in the source.", err)
	}
	t := &tree{root: filepath.Join(dir, "data"), part: part, began: time.Now()}
	if err := os.Mkdir(t.root, 0o755); err != nil {
		return nil, err
	}
	r.stepf("%s: restoring %s", d.Name, disk.Text(size))
	stop := r.watch(d.Name, t.root, size)
	if part == nil {
		err = r.Source.Restore(ctx, snap, t.root)
	} else {
		err = r.Source.(source.Picker).RestoreOnly(ctx, snap, t.root, part.paths())
	}
	stop()
	if err != nil {
		return nil, sourceError("The backup restores", "The restore did not finish: ", err)
	}
	t.took = time.Since(t.began)
	if s, ok := r.Source.(interface{ Remark() string }); ok {
		t.remark = s.Remark()
	}
	t.files, t.bytes = treeSize(t.root)
	if part != nil {
		if t.left, err = part.standIns(ctx, t.root); err != nil {
			return nil, unproven(sampleClaim, "The files that are not in the sample could not be noted: %v", err)
		}
	}
	return t, nil
}

func newID() string {
	id := make([]byte, 6)
	_, _ = rand.Read(id)
	return hex.EncodeToString(id)
}

// When a check runs: after the restore, once the named database has its data, or after
// everything has started. Neither constant can be a service name.
const (
	afterRestore = ""
	afterStart   = "*"
)

func stage(c model.Check) string {
	switch {
	case c.Type == "http" || c.Type == "exec":
		return afterStart
	case c.Service != "":
		return c.Service
	}
	return afterRestore
}

func (r *Runner) checks(ctx context.Context, d model.Drill, env *model.Env, res *model.Result, now string) error {
	for _, c := range d.Loaded.Checks {
		if stage(c) != now {
			continue
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		r.stepf("%s: checking: %s", d.Name, c.Name)
		result := check.Run(ctx, env, c)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		add(res, result)
	}
	return nil
}

// stillUp catches an app that starts, answers once and then dies.
func (r *Runner) stillUp(ctx context.Context, services []model.Service, env *model.Env, started time.Time) error {
	if len(services) == 0 {
		return nil
	}
	// A database that has taken in its dump and answered does not die of it later. An
	// app that runs on restored files might.
	if slices.ContainsFunc(services, func(s model.Service) bool { return len(s.Mounts) > 0 }) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Until(started.Add(settle))):
		}
	}
	for _, svc := range services {
		claim := svc.Name + " keeps running"
		up, err := r.Engine.Running(ctx, env.Containers[svc.Name])
		if err != nil {
			r.logf("--- %v ---", err)
			return unproven(claim, "The container engine did not say whether %s is running.", svc.Name)
		}
		if !up {
			r.logf("--- last output from %s ---\n%s\n---", svc.Name, r.containerLogs(ctx, env.Containers[svc.Name]))
			if r.Engine.OutOfMemory(ctx, env.Containers[svc.Name]) {
				return unproven(claim, "%s ran out of memory. Raise memory for this service in the recipe.", svc.Name)
			}
			return failed(claim, "%s started and then stopped by itself. Run with --verbose to see its output.", svc.Name)
		}
	}
	return nil
}

// plan is what a service needs from the restored tree.
type plan struct {
	binds map[string]string
	file  string // the unpacked dump
	dump
}

// prepare looks everything up before any container runs. Afterwards an app could swap
// a file for a link to somewhere else on this machine.
func prepare(ctx context.Context, runDir, root string, services []model.Service) ([]plan, error) {
	plans := make([]plan, len(services))
	for i, svc := range services {
		claim := svc.Name + " has the data it needs"
		plans[i].binds = map[string]string{}
		for _, m := range svc.Mounts {
			host, err := check.Resolve(root, m.From)
			if err != nil {
				return nil, failed(claim, "The backup does not contain %s, which %s needs.%s", m.From, svc.Name, check.Nearby(root, m.From))
			}
			if prev, dup := plans[i].binds[host]; dup {
				return nil, unproven(claim, "The recipe mounts %s at both %s and %s.", m.From, prev, m.To)
			}
			plans[i].binds[host] = m.To
		}
		for j := range i {
			for a := range plans[j].binds {
				for b := range plans[i].binds {
					if inside(a, b) || inside(b, a) {
						return nil, unproven(claim, "The recipe gives %s and %s folders that lie inside each other, which is not safe.", services[j].Name, svc.Name)
					}
				}
			}
		}
	}
	for i, svc := range services {
		if svc.Load == nil {
			continue
		}
		var err error
		plans[i].file = filepath.Join(runDir, fmt.Sprintf("dump-%d", i))
		if plans[i].dump, err = findDump(ctx, root, svc.Load.Dump, plans[i].file); err != nil {
			return nil, err
		}
		postgres := plans[i].custom || (plans[i].version != "" && plans[i].version[0] != 'M')
		if mysql := svc.Load.Engine == "mysql"; plans[i].dump.known() && mysql == postgres {
			return nil, unproven("The dump suits the recipe", "The dump was made by %s, and the recipe loads it into %s. Use a recipe for the database the live app uses.",
				map[bool]string{true: "PostgreSQL", false: "MySQL or MariaDB"}[postgres], map[bool]string{true: "MySQL or MariaDB", false: "PostgreSQL"}[mysql])
		}
	}
	return plans, nil
}

func inside(child, parent string) bool {
	return strings.HasPrefix(child, strings.TrimSuffix(parent, "/")+"/")
}

func (r *Runner) startService(ctx context.Context, drill string, env *model.Env, svc model.Service, p plan) error {
	claim := fmt.Sprintf("%s starts with the restored data", svc.Name)
	r.stepf("%s: starting %s", drill, svc.Name)
	id, err := r.Engine.Start(ctx, env.RunID, svc, p.binds)
	if err != nil {
		r.logf("--- %s: %v ---\n%s\n---", svc.Name, err, r.containerLogs(ctx, id))
		return unproven(claim, "The container for %s could not be started. Run with --verbose to see why.", svc.Name)
	}
	env.Services[svc.Name], env.Containers[svc.Name] = svc, id

	if err := r.waitReady(ctx, env, svc, id); err != nil {
		r.logf("--- last output from %s ---\n%s\n---", svc.Name, r.containerLogs(ctx, id))
		if errors.Is(err, model.ErrEngine) {
			return unproven(claim, "The container engine had a problem while %s was starting. Run with --verbose to see it.", svc.Name)
		}
		if errors.Is(err, errTooSlow) {
			return unproven(claim, "The readiness command of %s did not finish in time. Raise ready.timeout in the recipe.", svc.Name)
		}
		// A service that has seen no restored data yet cannot speak against the backup.
		if len(svc.Mounts) == 0 && len(env.Services) == 1 {
			return unproven(claim, "%s did not start: %v", svc.Name, err)
		}
		if r.Engine.OutOfMemory(ctx, id) {
			return unproven(claim, "%s ran out of memory while starting. Raise memory for this service in the recipe.", svc.Name)
		}
		if errors.Is(err, errNotReady) {
			return unproven(claim, "%s runs, but was %v. It may only be slow: raise ready.timeout in the recipe. Or it is waiting for something the backup lacks: run with --verbose to see its output.", svc.Name, err)
		}
		return failed(claim, "%s did not start properly on the restored data: %v. Run with --verbose to see its output.", svc.Name, err)
	}
	if err := r.commands(ctx, svc, id, claim, "preparation", svc.Prepare); err != nil {
		return err
	}
	if svc.Load != nil {
		r.stepf("%s: loading the database dump", drill)
		if err := r.load(ctx, svc, id, p, env.Snapshot.Time); err != nil {
			return err
		}
	}
	return r.commands(ctx, svc, id, claim, "set-up", svc.Setup)
}

func (r *Runner) commands(ctx context.Context, svc model.Service, id, claim, kind string, list [][]string) error {
	for _, argv := range list {
		if _, err := r.Engine.Exec(ctx, id, argv, nil); err != nil {
			r.logf("--- %s command in %s: %v ---", kind, svc.Name, err)
			// Before a dump is loaded, no restored data can be at fault.
			if _, ran := model.ExitCode(err); !ran || (kind == "preparation" && len(svc.Mounts) == 0) {
				return unproven(claim, "The %s command %q could not be run in %s. Run with --verbose to see why.", kind, argv[0], svc.Name)
			}
			return failed(claim, "The %s command %q did not work in %s. Run with --verbose to see why.", kind, argv[0], svc.Name)
		}
	}
	return nil
}

// shrunk compares the backup with the one that last passed. A backup that is suddenly
// much smaller has lost a folder or a disk, even when every other check is content.
func shrunk(d model.Drill, before *model.Result, now *model.Result) (model.CheckResult, bool) {
	limit := int64(model.DefaultMaxShrink)
	if d.MaxShrink != nil {
		limit = *d.MaxShrink
	}
	if before == nil || limit >= 100 {
		return model.CheckResult{}, false
	}
	c := model.CheckResult{Name: "The backup has not suddenly shrunk", Type: "shrink", Status: model.Pass,
		Detail: fmt.Sprintf("It held %s when it last passed.", holds(before))}
	// Small backups halve for no reason worth an alarm.
	less := func(was, is, floor int64) bool {
		return was >= floor && float64(was-is)*100 > float64(was)*float64(limit)
	}
	wasFiles, wasBytes := held(before)
	files, bytes := held(now)
	if less(wasBytes, bytes, 1<<20) || less(wasFiles, files, 20) {
		c.Status = model.Fail
		c.Detail = fmt.Sprintf("It holds %s, and held %s when it last passed. If that much was deleted on purpose, run this drill once with --accept-shrink.",
			holds(now), holds(before))
	}
	return c, true
}

// held is the size of the backup, whether or not all of it was restored.
func held(r *model.Result) (files, bytes int64) {
	return r.RestoredFiles + r.UnopenedFiles, r.RestoredBytes + r.UnopenedBytes
}

func holds(r *model.Result) string {
	files, bytes := held(r)
	if files == 1 {
		return disk.Text(bytes) + " in 1 file"
	}
	return fmt.Sprintf("%s in %d files", disk.Text(bytes), files)
}

// plan finds out how large the restore is and, if the drill asks for a sample, picks it.
func (r *Runner) plan(ctx context.Context, d model.Drill, snap model.Snapshot, list string) (*sampling, int64, error) {
	if d.SampleBytes > 0 {
		src, ok := r.Source.(source.Picker)
		if !ok || d.Loaded.Sample == nil {
			return nil, 0, unproven(sampleClaim, "This source or this recipe does not work with sample. Leave it out.")
		}
		r.stepf("%s: choosing a sample", d.Name)
		if r.Seed == 0 {
			r.Seed = 1 + mrand.Int64N(1<<52) // JSON numbers are exact up to there
		}
		var roots []string
		if d.Source.OneJob {
			roots = snap.Paths
		}
		s, err := sample(ctx, src, snap, d.Loaded.Sample, d.SampleBytes, r.Seed, roots, list)
		var o *outcome
		switch {
		case errors.As(err, &o):
			return nil, 0, err
		case err != nil:
			return nil, 0, sourceError(sampleClaim, "The backup's files could not be listed: ", err)
		case s != nil:
			// Every file that is only noted still takes a little room.
			return s, s.size + s.rest.files*512, nil
		}
	}
	size, err := r.Source.Size(ctx, snap)
	if err != nil {
		return nil, 0, sourceError("There is room to restore", "Could not work out how large the restore is: ", err)
	}
	return nil, size, nil
}

// watch says now and then how far a long restore has come.
func (r *Runner) watch(drill, root string, size int64) (stop func()) {
	if r.Steps == nil {
		return func() {}
	}
	done, ended := make(chan struct{}), make(chan struct{})
	began := time.Now()
	go func() {
		defer close(ended)
		for wait := watchEvery; ; wait = min(2*wait, 5*time.Minute) { // counting takes time too
			select {
			case <-done:
				return
			case <-time.After(wait):
			}
			_, n := treeSize(root)
			of := ""
			if size > 0 {
				of = " of " + disk.Text(size)
			}
			r.stepf("%s: still restoring, %s%s after %s", drill, disk.Text(n), of, time.Since(began).Round(time.Second))
		}
	}()
	return func() { close(done); <-ended }
}

var watchEvery = 10 * time.Second // a variable for tests

var (
	errNotReady = errors.New("not ready")
	errAnswer   = errors.New("it answers")
)

var errTooSlow = errors.New("the readiness command did not finish")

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
	for pause := 200 * time.Millisecond; ; pause = min(pause*3/2, time.Second) {
		// One request that hangs must not use up the whole time. A command may need
		// longer, and would go on running in the container if it were cut off.
		once := max(time.Until(deadline), time.Second)
		if len(svc.Ready.Exec) == 0 {
			once = min(once, probeTimeout)
		}
		pctx, cancel := context.WithTimeout(ctx, once)
		last = r.probe(pctx, env.RunID, svc, id)
		slow := pctx.Err() != nil && len(svc.Ready.Exec) > 0
		cancel()
		if slow && ctx.Err() == nil {
			return errTooSlow
		}
		if last == nil {
			return nil
		}
		up, err := r.Engine.Running(ctx, id)
		if err != nil {
			r.logf("--- %v ---", err)
			return model.ErrEngine
		}
		if !up {
			return errors.New("it stopped by itself")
		}
		if time.Now().After(deadline) {
			if errors.Is(last, model.ErrEngine) {
				return model.ErrEngine
			}
			if errors.Is(last, errAnswer) { // it is up, and says that something is wrong
				return fmt.Errorf("after %s %v", limit, last)
			}
			return fmt.Errorf("%w after %s (%v)", errNotReady, limit, last)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pause):
		}
	}
}

func (r *Runner) probe(ctx context.Context, runID string, svc model.Service, id string) error {
	if len(svc.Ready.Exec) > 0 {
		if _, err := r.Engine.Exec(ctx, id, svc.Ready.Exec, nil); err != nil {
			if _, ran := model.ExitCode(err); !ran && ctx.Err() == nil {
				r.logf("--- %v ---", err)
				return model.ErrEngine
			}
			return errors.New("its readiness command fails")
		}
	}
	if p := svc.Ready.HTTP; p != nil {
		status, body, err := r.Engine.HTTP(ctx, runID, *p)
		if err != nil {
			if errors.Is(err, model.ErrEngine) && ctx.Err() == nil {
				r.logf("--- %v ---", err)
				return model.ErrEngine
			}
			return errors.New("it does not answer")
		}
		want := p.Status
		if want == 0 {
			want = 200
		}
		if status != want {
			return fmt.Errorf("%w HTTP %d, not %d", errAnswer, status, want)
		}
		if !strings.Contains(body, p.Contains) {
			return fmt.Errorf("%w, but without the text %q", errAnswer, p.Contains)
		}
	}
	return nil
}

func treeSize(root string) (files, bytes int64) {
	_ = filepath.WalkDir(root, func(_ string, e os.DirEntry, err error) error {
		if err == nil && e.Type().IsRegular() {
			if i, err := e.Info(); err == nil {
				files++
				bytes += i.Size()
			}
		}
		return nil
	})
	return files, bytes
}

func human(d time.Duration) string {
	d = max(d, 0)
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%d min", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h", int(d.Hours()))
	}
	return fmt.Sprintf("%d days", int(d.Hours()/24))
}
