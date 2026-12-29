package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/kinryulabs/undisaster/internal/check"
	"github.com/kinryulabs/undisaster/internal/config"
	"github.com/kinryulabs/undisaster/internal/discover"
	"github.com/kinryulabs/undisaster/internal/disk"
	"github.com/kinryulabs/undisaster/internal/model"
	"github.com/kinryulabs/undisaster/internal/source"
)

const starter = `# undisaster: https://github.com/kinryulabs/undisaster
# Run "undisaster recipes" to see the apps it knows.
# All settings: https://github.com/kinryulabs/undisaster/blob/main/docs/config.md

drills:
  - name: documents
    every: 7d          # say so if this has not been proven for a week
    max_age: 2d        # fail if the newest backup is older than this
    source:
      type: restic     # or "dir" for a plain copy, with only a path
      repo: /path/to/restic-repo
      password_file: /path/to/restic-password
      # path: /home/me     # when the repository holds several backups; or host: NAME
      # env_file: /path    # NAME=value lines, for cloud credentials
      include: [/home/me/documents]   # restore only this
    recipe: files
    vars:
      path: home/me/documents
      min_files: "100"
      newest: 14d

# notify:
#   - ntfy: https://ntfy.sh/your-long-random-topic
`

// unfilled refuses a drill that init left something open in. Run as it is, it would
// blame the backup.
func unfilled(d model.Drill) error {
	var open []string
	for name, v := range d.Vars {
		if strings.Contains(v, discover.FillIn) {
			open = append(open, name)
		}
	}
	slices.Sort(open)
	if slices.ContainsFunc(append([]string{d.Source.Host, d.Source.Path}, append(d.Source.Tags, d.Source.Include...)...), func(s string) bool { return strings.Contains(s, discover.FillIn) }) {
		open = append(open, "source")
	}
	if len(open) == 0 {
		return nil
	}
	return fmt.Errorf("the config still says %s at %s. Only you can know what belongs there", discover.FillIn, strings.Join(open, ", "))
}

func initConfig(ctx context.Context, o options, names []string, stdout, stderr io.Writer) (int, error) {
	if len(names) > 0 {
		return 2, errors.New("init takes the backup as an option: --dir FOLDER for a plain copy, or --repo REPO --password-file FILE for restic")
	}
	if _, err := os.Lstat(o.config); err == nil { // before a long look at the backup
		return 2, fmt.Errorf("%s already exists; not changing it. To write another file, name it with -c", o.config)
	}
	if b := o.backup; o.dir+b.Repo+b.PasswordFile+b.PasswordCommand+b.EnvFile == "" {
		if err := create(o.config, []byte(starter)); err != nil {
			return 2, err
		}
		fmt.Fprintf(stdout, "Wrote %s. Edit it, then try: undisaster check -c %s\n"+
			"Or have one written that fits your backup: undisaster init --repo REPO --password-file FILE, or --dir FOLDER\n", o.config, o.config)
		return 0, nil
	}
	spec, err := initSource(o)
	if err != nil {
		return 2, err
	}
	l := &looker{ctx: ctx, spec: spec, log: stderr, now: time.Now()}
	if l.defaults, err = defaults(); err != nil {
		return 2, err
	}
	var found []discover.Backup
	if spec.Type == "dir" {
		found, err = l.folder()
	} else {
		found, err = l.repository()
	}
	if ctx.Err() != nil {
		return 2, ctx.Err()
	}
	if err != nil {
		return 2, err
	}
	text, err := discover.Write(found)
	if err != nil {
		return 2, err
	}
	if err := create(o.config, text); err != nil {
		return 2, err
	}
	cfg, err := config.Load(o.config)
	if err != nil {
		os.Remove(o.config) // made just now
		return 2, fmt.Errorf("the config that fits this backup would not work, so it was not kept: %w", err)
	}
	nextSteps(stdout, o.config, cfg, found)
	return 0, nil
}

func create(file string, text []byte) error {
	f, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, os.ErrExist) {
		return fmt.Errorf("%s already exists; not changing it", file)
	}
	if err != nil {
		return err
	}
	_, err = f.Write(text)
	if err = errors.Join(err, f.Close()); err != nil {
		os.Remove(file)
	}
	return err
}

func initSource(o options) (model.SourceSpec, error) {
	s := o.backup
	restic := s.Repo != "" || s.PasswordFile != "" || s.PasswordCommand != "" || s.EnvFile != ""
	switch {
	case o.dir != "" && restic:
		return s, errors.New("--dir is for a plain copy and takes none of the options for restic. Look at one backup at a time")
	case o.dir != "":
		dir, err := full(o.dir)
		return model.SourceSpec{Type: "dir", Path: dir}, err
	case s.Repo == "":
		return s, errors.New("--repo is missing, which says where the restic repository is")
	case (s.PasswordFile == "") == (s.PasswordCommand == ""):
		return s, errors.New("restic needs the password: give --password-file FILE, a file that holds it, or --password-command COMMAND, which prints it")
	case source.WithoutPassword(s.Repo) != s.Repo:
		return s, errors.New("the address in --repo has a password in it, which would end up in the config. Leave out user and password there, " +
			"write them as RESTIC_REST_USERNAME= and RESTIC_REST_PASSWORD= into a file only you can read, and give that with --env-file")
	}
	s.Type = "restic"
	s.Repo = strings.TrimPrefix(s.Repo, "local:")
	var err error
	if !config.RemoteRepo(s.Repo) {
		if strings.Contains(s.Repo, "://") {
			return s, errors.New("--repo looks like a web address without a type. For a restic REST server, put rest: in front of it")
		}
		if s.Repo, err = full(s.Repo); err != nil {
			return s, err
		}
	}
	for _, f := range []*string{&s.PasswordFile, &s.EnvFile} {
		if *f == "" {
			continue
		}
		if *f, err = full(*f); err != nil {
			return s, err
		}
		if info, err := os.Stat(*f); err == nil && !info.Mode().IsRegular() {
			return s, fmt.Errorf("%s is not a file. The config needs one that is still there tomorrow", *f)
		}
	}
	return s, nil
}

// full makes a path absolute, as the config may be somewhere else. The shell leaves the ~
// in --repo=~/backup alone.
func full(p string) (string, error) {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		p = home + p[1:]
	}
	return filepath.Abs(p)
}

func defaults() (discover.Defaults, error) {
	all, err := config.Builtins()
	if err != nil {
		return nil, err
	}
	out := discover.Defaults{}
	for _, r := range all {
		out[r.Name] = map[string]string{}
		for k, v := range r.Vars {
			out[r.Name][k] = v.Default
		}
	}
	return out, nil
}

// looker goes through one repository or folder.
type looker struct {
	ctx      context.Context
	spec     model.SourceSpec
	log      io.Writer
	now      time.Time
	defaults discover.Defaults
}

func (l *looker) say(format string, a ...any) {
	fmt.Fprintln(l.log, discover.Clean(fmt.Sprintf(format, a...)))
}

func moment(t time.Time) string { return t.Local().Format("2 Jan 2006, 15:04") }

func (l *looker) repository() ([]discover.Backup, error) {
	src, err := source.New(l.spec)
	if err != nil {
		return nil, err
	}
	l.say("Opening the repository ...")
	jobs, err := source.Jobs(l.ctx, src)
	if err != nil {
		return nil, err
	}
	const most = 20
	var out []discover.Backup
	var retired []string
	skipped := 0
	for i, j := range units(jobs) {
		title := j.title()
		if i > 0 && isRetired(j.Job, l.now) {
			retired = append(retired, title+" (newest from "+j.Newest.Time.Local().Format("2 Jan 2006")+")")
			continue
		}
		if len(out) == most {
			skipped++
			continue
		}
		spec, sourceNotes, notes := pickUnit(l.spec, jobs, j)
		b := discover.Backup{Title: "Backup of " + title + ". Newest: " + moment(j.Newest.Time) + ".", Source: spec, SourceNotes: sourceNotes, Notes: notes, Label: j.Host}
		if (j.newHost || !slices.ContainsFunc(jobs, func(k source.Job) bool { return k.Host != j.Host })) && len(j.Paths) > 0 {
			b.Label = filepath.Base(discover.Undated(j.Paths[0]))
		}
		b.MaxAge, b.MaxAgeNote = discover.MaxAge(j.Times)
		l.late(&b, j.Newest.Time)
		if err := l.look(&b, src, j.Newest, j.Paths); err != nil {
			return nil, err
		}
		if j.newPaths {
			for i, d := range b.Drills {
				if slices.ContainsFunc(d.Include, func(p string) bool { return discover.Undated(p) != p }) {
					b.Drills[i].Notes = append(d.Notes, discover.CheckThis+"there is a date in what this drill looks at, and the next backup will have another. Have the job back up a path that stays.")
				}
			}
		}
		out = append(out, b)
	}
	last := &out[len(out)-1]
	if n := len(retired); n > 0 {
		shown := strings.Join(retired[:min(n, 5)], "; ")
		if n > 5 {
			shown += fmt.Sprintf("; %d more", n-5)
		}
		last.Notes = append(last.Notes, "No drill for backups that seem to have been given up: "+shown+". If one of them should still run, it has stopped.")
	}
	if skipped > 0 {
		last.Notes = append(last.Notes, fmt.Sprintf("The repository holds %d more backups, which were not looked at.", skipped))
	}
	return out, nil
}

// isRetired tells a job that was given up from one that is late: nobody misses a daily
// backup for a month without there being newer ones of something else.
func isRetired(j source.Job, now time.Time) bool {
	age := now.Sub(j.Newest.Time)
	if len(j.Times) > 1 {
		if usual := j.Times[0].Sub(j.Times[len(j.Times)-1]) / time.Duration(len(j.Times)-1); age < 4*usual {
			return false
		}
	}
	return age > 30*24*time.Hour
}

// pickJob adds to spec what tells jobs[i] from all others in the repository.
func pickJob(spec model.SourceSpec, jobs []source.Job, i int) (model.SourceSpec, map[string]string, bool) {
	me := jobs[i]
	others := slices.Delete(slices.Clone(jobs), i, i+1)
	hosts := slices.DeleteFunc(slices.Clone(others), func(k source.Job) bool { return k.Host == me.Host })
	if len(hosts) > 0 && me.Host != "" {
		spec.Host = me.Host
		others = slices.DeleteFunc(others, func(k source.Job) bool { return k.Host != me.Host })
	}
	if len(others) == 0 {
		return spec, nil, true
	}
	for _, p := range me.Paths {
		if !slices.ContainsFunc(others, func(k source.Job) bool { return slices.Contains(k.Paths, p) }) && filepath.IsAbs(p) {
			spec.Path = p
			return spec, map[string]string{"path": "only this backup contains it"}, true
		}
	}
	for _, t := range me.Tags {
		if !slices.ContainsFunc(others, func(k source.Job) bool { return slices.Contains(k.AnyTags, t) }) && !strings.Contains(t, ",") {
			spec.Tags = []string{t}
			return spec, map[string]string{"tags": "only this backup has it"}, true
		}
	}
	spec.Tags = []string{discover.FillIn}
	return spec, map[string]string{"tags": "a tag that only this backup has"}, false
}

func (l *looker) late(b *discover.Backup, newest time.Time) {
	var limit model.Duration
	if limit.UnmarshalText([]byte(b.MaxAge)) == nil && l.now.Sub(newest) > limit.D() {
		b.Notes = append(b.Notes, "The newest backup is older than max_age, so its drills will fail. Has the backup job stopped?")
	}
}

var datedFolder = regexp.MustCompile(`^(?:.*[-_.])?(?:(?:19|20)\d\d[-_.]?[01]\d[-_.]?[0-3]\d.*|(?:.*[-_.])?[0-3]\d[-_.][01]\d[-_.](?:19|20)\d\d.*|(?:hourly|daily|weekly|monthly)\.\d+)$`)

func (l *looker) folder() ([]discover.Backup, error) {
	src, err := source.New(l.spec)
	if err != nil {
		return nil, err
	}
	if err := l.copies(); err != nil {
		return nil, err
	}
	l.say("Looking at %s ...", l.spec.Path)
	snap, err := src.Latest(l.ctx)
	if err != nil {
		if strings.HasSuffix(err.Error(), "Use type: restic") {
			return nil, fmt.Errorf("%s is a restic repository, not a plain copy. Give it with --repo, and --password-file", l.spec.Path)
		}
		return nil, err
	}
	b := discover.Backup{
		Title:      "Backup in " + l.spec.Path + ". Newest file: " + moment(snap.Time) + ".",
		Source:     l.spec,
		MaxAge:     "2d",
		MaxAgeNote: "CHECK: a little more than the time between two backups",
		Notes: []string{"A plain folder has no date, so its newest file stands in for it. If nothing in it changes for days, " +
			"name a file that your backup job always writes: dated_by, under source."},
	}
	l.late(&b, snap.Time)
	if err := l.look(&b, src, snap, []string{""}); err != nil {
		return nil, err
	}
	return []discover.Backup{b}, nil
}

// copies refuses a folder that holds one copy for each day: the one looked at now would
// be tested for ever.
func (l *looker) copies() error {
	entries, err := os.ReadDir(l.spec.Path)
	if err != nil {
		return nil // Latest explains it better
	}
	dated, link := 0, ""
	for _, e := range entries {
		switch {
		case e.Type()&os.ModeSymlink != 0:
			if info, err := os.Stat(filepath.Join(l.spec.Path, e.Name())); err == nil && info.IsDir() {
				link = e.Name()
			}
		case !e.IsDir(), strings.HasPrefix(e.Name(), "."), e.Name() == "lost+found":
		case datedFolder.MatchString(e.Name()):
			dated++
		default:
			return nil
		}
	}
	if dated < 2 {
		return nil
	}
	advice := "Have your backup job keep a link to the newest one, such as latest, and give that"
	if link != "" {
		advice = "Give the newest, perhaps through the link in it: --dir " + filepath.Join(l.spec.Path, link)
	} else {
		for _, name := range []string{"hourly.0", "daily.0", "weekly.0"} {
			if _, err := os.Stat(filepath.Join(l.spec.Path, name)); err == nil {
				advice = "Give the newest: --dir " + filepath.Join(l.spec.Path, name)
				break
			}
		}
	}
	return fmt.Errorf("%s holds %d copies with a date in their names, not one backup. %s", l.spec.Path, dated, advice)
}

// look recognises what is in a snapshot.
func (l *looker) look(b *discover.Backup, src model.Source, snap model.Snapshot, roots []string) error {
	restic := l.spec.Type == "restic"
	if restic {
		l.say("Listing %s", b.Title)
	}
	scan := discover.NewScan(snap.Time, restic, roots)
	n := 0
	err := src.(source.Lister).List(l.ctx, snap, func(e source.Entry) error {
		if n++; n%1_000_000 == 0 {
			l.say("  %d million files and folders so far", n/1_000_000)
		}
		scan.Add(e)
		return nil
	})
	if err != nil {
		return err
	}
	if err := l.peek(scan, snap); err != nil {
		return err
	}
	var notes []string
	b.Drills, notes = scan.Propose(roots, l.defaults)
	b.Notes = append(b.Notes, notes...)
	return nil
}

// What is restored for a moment to look into it. restic cannot give only a file's start.
const (
	peekEach  = 200 << 20
	peekTotal = 500 << 20
)

// peek looks into dumps and databases, for their kind, version and app, and into the apps'
// settings. Without it the config only has more left open, so most errors do not matter.
func (l *looker) peek(scan *discover.Scan, snap model.Snapshot) error {
	root := l.spec.Path
	var files []source.Entry
	if l.spec.Type == "dir" {
		files = scan.Peek(0, 0)
	} else if files = scan.Peek(peekEach, peekTotal); len(files) > 0 {
		tmp, err := os.MkdirTemp("", "undisaster-init-")
		if err != nil {
			return err
		}
		defer func() {
			if err := removeCopy(tmp); err != nil {
				l.say("undisaster: could not delete restored files, so delete %s yourself: %v", tmp, err)
			}
		}()
		root = filepath.Join(tmp, "files")
		var size int64
		spec := l.spec
		for _, f := range files {
			size += f.Size
			spec.Include = append(spec.Include, "/"+f.Path)
		}
		if err := disk.Room(tmp, size); err != nil {
			l.say("  Not looking into the dumps: %v", err)
			return nil
		}
		l.say("  Looking into %d dumps, databases and settings files, %s, for their kind and version ...", len(files), disk.Text(size))
		src, err := source.New(spec)
		if err != nil {
			return err
		}
		if err := src.Restore(l.ctx, snap, root); err != nil {
			if l.ctx.Err() != nil {
				return l.ctx.Err()
			}
			l.say("  Not all of them could be read: %v", err)
		}
	}
	for _, f := range files {
		if l.ctx.Err() != nil {
			return l.ctx.Err()
		}
		p, err := check.Resolve(root, f.Path)
		if err != nil {
			continue
		}
		in, err := check.OpenFile(p)
		if err != nil {
			continue
		}
		if scan.IsSQLite(f.Path) {
			in.Close() // it was opened to make sure that it is a plain file
			scan.LookSQLite(l.ctx, f.Path, p)
			continue
		}
		scan.Look(l.ctx, f.Path, in)
		in.Close()
	}
	return nil
}

// removeCopy deletes a restored folder, also when folders in it are read-only. It does not
// follow links.
func removeCopy(dir string) error {
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, _ error) error {
		if d != nil && d.IsDir() {
			_ = os.Chmod(p, 0o700)
		}
		return nil
	})
	return os.RemoveAll(dir)
}

// nextSteps says what was found and what to do now.
func nextSteps(out io.Writer, file string, cfg *model.Config, found []discover.Backup) {
	var b strings.Builder
	ready := ""
	open := 0
	i := 0
	for _, k := range found {
		fmt.Fprintf(&b, "\n%s\n", discover.Clean(k.Title))
		for _, n := range k.Notes {
			fmt.Fprintf(&b, "  ! %s\n", discover.Clean(n))
		}
		for _, d := range k.Drills {
			state := ""
			if unfilled(cfg.Drills[i]) != nil {
				state = " (to be filled in)"
				open++
			} else if ready == "" {
				ready = d.Name
			}
			i++
			fmt.Fprintf(&b, "  %-20s %s%s\n", d.Name, discover.Clean(d.Title), state)
		}
	}
	c := ""
	if file != "undisaster.yaml" {
		c = " -c " + file
	}
	fmt.Fprintf(&b, "\nWrote %s, with a drill for each. Next:\n", file)
	fmt.Fprint(&b, "  1. Open it and go through the lines with CHECK")
	if slices.ContainsFunc(cfg.Drills, func(d model.Drill) bool { return len(d.Loaded.Services) > 0 }) {
		fmt.Fprint(&b, ", above all the versions")
	}
	fmt.Fprint(&b, ".")
	if open > 0 {
		fmt.Fprintf(&b, " Replace every %s.", discover.FillIn)
	}
	fmt.Fprintf(&b, "\n  2. undisaster check%s\n  3. undisaster run%s", c, c)
	if ready != "" && len(cfg.Drills) > 1 {
		fmt.Fprintf(&b, " %s   (one first; without a name, all)", ready)
	}
	fmt.Fprintln(out, b.String())
}
