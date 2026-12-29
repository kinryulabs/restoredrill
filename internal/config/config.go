// Package config reads undisaster.yaml and recipes, and explains what is wrong with them.
package config

import (
	"errors"
	"fmt"
	"net"
	"net/mail"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/kinryulabs/undisaster/internal/disk"
	"github.com/kinryulabs/undisaster/internal/model"
)

const (
	defaultState   = "~/.local/state/undisaster"
	defaultTimeout = time.Hour
	defaultEvery   = 7 * 24 * time.Hour
)

// MaxJobs is the most drills that may run at the same time.
const MaxJobs = 32

// Invalid is a config with mistakes. Notify holds what can still be used to tell someone.
type Invalid struct {
	error
	Notify []model.Notify
}

func (e *Invalid) Unwrap() error { return e.error }

func isThere(file string) bool {
	_, err := os.Stat(file)
	return err == nil
}

// Load reads the config file, fills in defaults, makes paths absolute, and loads
// every drill's recipe. The error lists every problem found, one per line.
func Load(file string) (*model.Config, error) {
	if err := trusted(file, os.Geteuid(), os.Getenv("SUDO_UID")); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		// The name that this program had until version 0.1.0.
		if old := filepath.Join(filepath.Dir(file), "restoredrill.yaml"); isThere(old) {
			return nil, fmt.Errorf("there is no config file at %s, but there is a restoredrill.yaml. Rename it: the program has a new name, and the content still works", file)
		}
		return nil, fmt.Errorf("there is no config file at %s. Run \"undisaster init\" to make one, or name yours with -c", file)
	}
	if err != nil {
		return nil, fmt.Errorf("cannot read the config file: %w", err)
	}
	root, err := parse(data, file)
	if err != nil {
		return nil, err
	}
	c := &model.Config{}
	if err := decode(root, c, &walker{problems: &problems{file: file}}); err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(file)
	if err != nil {
		return nil, err
	}
	base := filepath.Dir(abs)
	p := &problems{file: file}

	if c.StateDir == "" {
		c.StateDir = defaultState
	}
	fix(p, "state_dir", &c.StateDir, base)
	if c.WorkDir == "" {
		c.WorkDir = filepath.Join(c.StateDir, "work")
	}
	fix(p, "work_dir", &c.WorkDir, base)
	if err := checkWorkDir(c.WorkDir, os.Geteuid()); err != nil {
		p.add("%w", err)
	}
	if c.Engine != "" && c.Engine != "podman" && c.Engine != "docker" {
		p.add("engine must be podman or docker, or left out to use whichever is installed, got %q", c.Engine)
	}

	if c.Jobs < 0 || c.Jobs > MaxJobs {
		p.add("jobs is how many drills may run at the same time, from 1 to %d, or left out to decide by memory and processors, got %d", MaxJobs, c.Jobs)
	}

	for i := range c.Others {
		fix(p, "others", &c.Others[i], base)
	}
	if len(c.Drills) == 0 && len(c.Others) == 0 {
		p.add("there are no drills. Add at least one under drills")
	}
	seen := map[string]bool{}
	for i := range c.Drills {
		d := &c.Drills[i]
		where := fmt.Sprintf("drill %q", d.Name)
		switch {
		case d.Name == "":
			where = fmt.Sprintf("drill number %d", i+1)
			p.add("%s: it needs a name", where)
		case !drillName.MatchString(d.Name):
			p.add("%s: a name may only use small letters, digits and -, such as my-photos", where)
		case seen[d.Name]:
			p.add("%s: two drills have this name. Rename one", where)
		}
		seen[d.Name] = true
		d.Timeout = model.Duration(d.Timeout.Or(defaultTimeout))
		d.Every = model.Duration(d.Every.Or(defaultEvery))
		if d.MaxAge == 0 {
			p.add("%s: it needs max_age. Without it, a backup job that stopped long ago would still pass. Allow a little more than the time between two backups, such as max_age: 2d for a nightly backup", where)
		}
		if d.Source.OlderThan > 0 && d.MaxAge > 0 && d.MaxAge <= d.Source.OlderThan {
			p.add("%s: max_age must be longer than older_than, or no backup would ever fit both", where)
		}
		if d.MaxShrink != nil && (*d.MaxShrink < 1 || *d.MaxShrink > 100) {
			p.add("%s: max_shrink is a percentage from 1 to 100, where 100 allows anything, got %d", where, *d.MaxShrink)
		}
		validateSource(p, where, &d.Source, base)
		if d.Loaded, err = LoadRecipe(d.Recipe, base, d.Vars); err != nil {
			p.add("%s: %w", where, err)
			continue
		}
		validateSample(p, where, d)
		if d.Backup, err = backup(d); err != nil {
			return nil, err
		}
		if d.Fingerprint, err = fingerprint(d); err != nil {
			p.add("%s: %w", where, err)
		}
	}
	// All at once, as each disk that does not answer takes a while.
	var asked sync.WaitGroup
	for _, d := range c.Drills {
		if at := location(d.Source); filepath.IsAbs(at) {
			asked.Go(func() { _ = disk.Answers(at) })
		}
	}
	asked.Wait()
	for i, d := range c.Drills {
		where := fmt.Sprintf("drill %q", d.Name)
		if d.Name == "" {
			where = fmt.Sprintf("drill number %d", i+1)
		}
		keepApart(p, where, c, d.Source)
	}
	var usable []model.Notify
	for i := range c.Notify {
		before := len(p.errs)
		validateNotify(p, fmt.Sprintf("notify number %d", i+1), &c.Notify[i], base)
		if len(p.errs) == before {
			usable = append(usable, c.Notify[i])
		}
	}
	if err := p.err(); err != nil {
		return nil, &Invalid{err, usable}
	}
	return c, nil
}

var sampleText = regexp.MustCompile(`^([1-9][0-9]{0,5})([mgt])$`)

func validateSample(p *problems, where string, d *model.Drill) {
	if d.Sample == "" {
		return
	}
	m := sampleText.FindStringSubmatch(d.Sample)
	switch {
	case m == nil:
		p.add("%s: sample is how much to restore, such as 20g, got %q", where, d.Sample)
		return
	case d.Source.Type != "restic" && d.Source.Type != "dir":
		p.add("%s: sample works with the source types restic and dir, not with %s", where, d.Source.Type)
	case d.Loaded.Sample == nil:
		p.add("%s: the recipe %s needs every file, so sample does not work with it. Leave it out", where, d.Loaded.Name)
	default:
		for _, f := range slices.Concat(d.Loaded.Sample.Paths, d.Loaded.Sample.Listed) {
			if strings.ContainsAny(f, `*?[\`) {
				p.add("%s: sample works only with plain paths, and %q has a *, ?, [ or backslash. Write the path in full, or leave out sample", where, f)
			}
		}
	}
	n, _ := strconv.ParseInt(m[1], 10, 64)
	d.SampleBytes = n * map[string]int64{"m": 1e6, "g": 1e9, "t": 1e12}[m[2]]
}

// trusted refuses, for root, a file that somebody else could have changed: a config can
// name commands to run. The user who called sudo could do so anyway.
func trusted(file string, uid int, sudo string) error {
	if uid != 0 {
		return nil
	}
	info, err := os.Stat(file)
	if err != nil {
		return nil // reading it will say so
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Uid != 0 && strconv.FormatUint(uint64(st.Uid), 10) != sudo {
		return fmt.Errorf("%s belongs to another user, who could have root run anything. Make it root's: chown root %s", file, file)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("others may write to %s, and could have root run anything. Forbid it: chmod go-w %s", file, file)
	}
	return nil
}

var (
	drillName = regexp.MustCompile(`^[a-z0-9-]+$`)
	repoKind  = regexp.MustCompile(`^(sftp|rest|s3|b2|azure|gs|swift|rclone):`)
)

// RemoteRepo tells whether a restic repository's address is something else than a folder.
func RemoteRepo(repo string) bool { return repoKind.MatchString(repo) }

// resolvePath expands a leading ~ and makes s absolute, relative to base.
func resolvePath(s, base string) (string, error) {
	if s == "~" || strings.HasPrefix(s, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("cannot tell what ~ stands for in %q, because HOME is not set. Write the full path", s)
		}
		return filepath.Join(home, s[1:]), nil
	}
	if strings.HasPrefix(s, "~") {
		return "", fmt.Errorf("only ~/ is understood, not %q. Write the full path", s)
	}
	if !filepath.IsAbs(s) {
		s = filepath.Join(base, s)
	}
	return filepath.Clean(s), nil
}

func fix(p *problems, where string, s *string, base string) {
	if *s == "" {
		return
	}
	out, err := resolvePath(*s, base)
	if err != nil {
		p.add("%s: %w", where, err)
		return
	}
	*s = out
}

func validateSource(p *problems, where string, s *model.SourceSpec, base string) {
	where += ": source"
	if s.Type != "command" && (len(s.Command) > 0 || len(s.TimeCommand) > 0) {
		p.add("%s: command and time_command are only for type command. Remove them, or change the type", where)
	}
	if s.OneJob && s.Type != "restic" {
		p.add("%s: one_job works with the type restic only. Remove it", where)
	}
	if s.OlderThan > 0 && s.Type != "restic" && s.Type != "archive" {
		p.add("%s: older_than works with the types restic and archive, where older backups can be told apart. Remove it", where)
	}
	switch s.Type {
	case "restic":
		switch {
		case s.Repo == "":
			p.add("%s: it needs repo, where the restic repository is", where)
		case repoKind.MatchString(s.Repo):
		case strings.Contains(s.Repo, "://"):
			p.add("%s: repo looks like a web address without a type. For a restic REST server, put rest: in front of it", where)
		default:
			s.Repo = strings.TrimPrefix(s.Repo, "local:")
			fix(p, where+": repo", &s.Repo, base)
		}
		if (s.PasswordFile == "") == (s.PasswordCommand == "") {
			p.add("%s: it needs password_file, a file that holds the repository password, or password_command, a command that prints it, and not both", where)
		}
		fix(p, where+": password_file", &s.PasswordFile, base)
		fix(p, where+": env_file", &s.EnvFile, base)
		if strings.HasPrefix(s.Path, "~") {
			fix(p, where+": path", &s.Path, base)
		}
		if s.Path != "" {
			s.Path = path.Clean(s.Path) // restic compares it letter by letter
		}
		if s.Path != "" && !path.IsAbs(s.Path) {
			p.add("%s: path must be the full path that was backed up, such as /srv/app, got %q", where, s.Path)
		}
		for _, inc := range s.Include {
			if !path.IsAbs(inc) || slices.Contains(strings.Split(inc, "/"), "..") {
				p.add("%s: include must list full paths as they were backed up, such as /srv/app/data, got %q", where, inc)
			}
		}
		if s.DatedBy != "" {
			p.add("%s: dated_by is only for type dir; restic keeps its own dates. Remove it", where)
		}
		if slices.Contains(s.Tags, "") {
			p.add("%s: tags has an empty item. Fill it in or remove it", where)
		}
	case "dir":
		if s.Repo != "" || s.PasswordFile != "" || s.PasswordCommand != "" || s.EnvFile != "" || s.Host != "" || len(s.Tags) > 0 {
			p.add("%s: repo, password_file, password_command, env_file, host and tags are only for type restic. Remove them, or change the type", where)
		}
		if s.Path == "" {
			p.add("%s: it needs path, the backup folder to test", where)
		}
		fix(p, where+": path", &s.Path, base)
		if s.DatedBy != "" && !filepath.IsLocal(s.DatedBy) {
			p.add("%s: dated_by must be a file inside the backup folder, such as backup.log, got %q", where, s.DatedBy)
		}
		for _, inc := range s.Include {
			if !filepath.IsLocal(inc) {
				p.add("%s: include must list paths inside the backup folder, such as data/photos, without a leading / or \"..\", got %q", where, inc)
			} else if strings.Contains(inc, "*") {
				p.add("%s: include does not take a * in a plain folder, got %q. Write the names out", where, inc)
			}
		}
	case "archive":
		if s.Repo != "" || s.PasswordFile != "" || s.PasswordCommand != "" || s.EnvFile != "" || s.Host != "" || len(s.Tags) > 0 || s.DatedBy != "" || len(s.Include) > 0 {
			p.add("%s: type archive takes only path. Remove the other settings, or change the type", where)
		}
		if s.Path == "" {
			p.add("%s: it needs path, the tar files to test, such as /mnt/backup/app-*.tar.gz. The newest is used", where)
		}
		fix(p, where+": path", &s.Path, base)
	case "command":
		if s.Repo != "" || s.PasswordFile != "" || s.PasswordCommand != "" || s.Host != "" || len(s.Tags) > 0 || s.DatedBy != "" || len(s.Include) > 0 || s.Path != "" {
			p.add("%s: type command takes only command, time_command and env_file. Remove the other settings, or change the type", where)
		}
		fix(p, where+": env_file", &s.EnvFile, base)
		command(p, where+": command", s.Command)
		command(p, where+": time_command", s.TimeCommand)
		for _, argv := range [][]string{s.Command, s.TimeCommand} {
			if len(argv) > 0 && strings.ContainsAny(argv[0], "~/") {
				fix(p, where+": command", &argv[0], base)
			}
		}
	case "":
		p.add("%s: it needs a type: restic, dir (a plain folder), archive (tar files) or command (anything else)", where)
	default:
		p.add("%s: type must be restic, dir (a plain folder), archive (tar files) or command (anything else), got %q", where, s.Type)
	}
}

// location is the folder a source reads from, or the address of a repository elsewhere.
func location(s model.SourceSpec) string {
	switch s.Type {
	case "restic":
		return s.Repo
	case "archive":
		return filepath.Dir(s.Path)
	}
	return s.Path
}

// keepApart refuses settings that would have undisaster write into a backup, or
// delete one while clearing its work folder.
func keepApart(p *problems, where string, c *model.Config, s model.SourceSpec) {
	backup := location(s)
	if !filepath.IsAbs(backup) {
		return
	}
	if disk.Answers(backup) != nil {
		return // the drill says so
	}
	backup = realPath(backup)
	for _, own := range [][2]string{{"state_dir", c.StateDir}, {"work_dir", c.WorkDir}} {
		name, dir := own[0], own[1]
		if within(realPath(dir), backup) {
			p.add("%s: %s (%s) is inside the backup, which must never be written to. Set %s to a folder somewhere else", where, name, dir, name)
		}
	}
	if within(backup, realPath(c.WorkDir)) {
		p.add("%s: the backup is inside work_dir (%s), where things get deleted. Set work_dir to a folder somewhere else", where, c.WorkDir)
	}
}

func within(p, dir string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && filepath.IsLocal(rel)
}

func validateNotify(p *problems, where string, n *model.Notify, base string) {
	if n.Ping != "" && n.On != "" {
		p.add("%s: on does nothing with ping, which is called after every run. Remove it", where)
	}
	if n.On == "" {
		n.On = "failure"
	}
	if n.On != "failure" && n.On != "always" {
		p.add("%s: on must be failure or always, got %q", where, n.On)
	}
	count := 0
	// The addresses often hold a secret, so messages do not repeat them.
	for _, dest := range [][2]string{{"webhook", n.Webhook}, {"ntfy", n.Ntfy}, {"ping", n.Ping}, {"discord", n.Discord}, {"slack", n.Slack}, {"gotify", n.Gotify}} {
		name, u := dest[0], dest[1]
		if u == "" {
			continue
		}
		count++
		if v, err := url.Parse(u); err != nil || (v.Scheme != "http" && v.Scheme != "https") || v.Host == "" {
			p.add("%s: %s must be a full address starting with https:// or http://", where, name)
		}
	}
	if n.Command != nil {
		count++
		command(p, where+": command", n.Command)
		if len(n.Command) > 0 && strings.ContainsAny(n.Command[0], "~/") {
			fix(p, where+": command", &n.Command[0], base)
		}
	}
	if n.Telegram != "" {
		count++
		if !telegramChat.MatchString(n.Telegram) {
			p.add("%s: telegram must be the number of a chat, such as 123456789, or the @name of a channel", where)
		}
	}
	if n.Email != "" {
		count++
		validateEmail(p, where, n)
	} else if n.From != "" || n.SMTP != "" || n.User != "" || n.PasswordFile != "" {
		p.add("%s: from, smtp, user and password_file are only for email. Remove them, or set email to who should get the mail", where)
	}
	switch {
	case n.TokenFile == "" && (n.Telegram != "" || n.Gotify != ""):
		p.add("%s: it needs token_file, a file that holds the token", where)
	case n.TokenFile != "" && n.Telegram == "" && n.Gotify == "" && n.Ntfy == "" && n.Discord == "" && n.Slack == "":
		p.add("%s: token_file is only for telegram, gotify, ntfy, discord and slack. Remove it", where)
	}
	fix(p, where+": token_file", &n.TokenFile, base)
	fix(p, where+": password_file", &n.PasswordFile, base)
	if count != 1 {
		p.add("%s: it needs exactly one of ntfy, discord, slack, telegram, gotify, email, webhook, command or ping, but has %d. Use a separate entry for each", where, count)
	}
}

var telegramChat = regexp.MustCompile(`^(-?[0-9]+|@[A-Za-z0-9_]+)$`)

func validateEmail(p *problems, where string, n *model.Notify) {
	if _, err := mail.ParseAddressList(n.Email); err != nil {
		p.add("%s: email must be an address such as me@example.org, or several with commas between them", where)
	}
	if host, port, err := net.SplitHostPort(n.SMTP); err != nil || host == "" || port == "" || strings.Contains(n.SMTP, "/") {
		p.add("%s: it needs smtp, the mail server and its port, such as mail.example.org:587", where)
	}
	if (n.User == "") != (n.PasswordFile == "") {
		p.add("%s: user and password_file, a file that holds the password, go together. Set both, or neither if the mail server asks for no login", where)
	}
	if n.From == "" {
		if n.From = n.User; !strings.Contains(n.User, "@") {
			p.add("%s: it needs from, the address the mail comes from", where)
			return
		}
	}
	if _, err := mail.ParseAddress(n.From); err != nil {
		p.add("%s: from must be an address such as backup@example.org", where)
	}
}
