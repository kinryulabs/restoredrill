package source

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/kinryulabs/restoredrill/internal/model"
)

type restic struct {
	spec model.SourceSpec
}

var snapshotID = regexp.MustCompile(`^[0-9a-f]{8,64}$`)

// run is the only place restic is started.
func (r *restic) run(ctx context.Context, sub string, args ...string) ([]byte, error) {
	switch sub {
	case "snapshots", "stats", "restore":
	default:
		return nil, fmt.Errorf("restic %s is not allowed: only snapshots, stats and restore are", sub)
	}
	bin := os.Getenv("RESTIC_BINARY")
	if bin == "" {
		bin = "restic"
	}
	bin, err := exec.LookPath(bin)
	if err != nil {
		return nil, errors.New("restic is not installed, or not where it can be found. Install it, or set RESTIC_BINARY to its full path")
	}
	if pw, err := os.ReadFile(r.spec.PasswordFile); err != nil {
		return nil, fmt.Errorf("cannot read password_file: %w", err)
	} else if len(bytes.TrimSpace(pw)) == 0 {
		return nil, fmt.Errorf("password_file %s is empty", r.spec.PasswordFile)
	}
	env, err := r.environ()
	if err != nil {
		return nil, err
	}

	// --no-cache: a local cache could hide that the repository itself has lost data.
	argv := append([]string{sub, "--no-lock", "--no-cache", "--password-file=" + r.spec.PasswordFile}, args...)
	cmd := exec.CommandContext(ctx, bin, argv...)
	cmd.Env = env
	// restic may start ssh or rclone; stopping has to reach those too.
	cmd.SysProcAttr = childAttr()
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	var stdout bytes.Buffer
	stderr := &headBuffer{room: 64 << 10}
	cmd.Stdout, cmd.Stderr = &stdout, stderr
	before := r.indexFiles()
	// childAttr ties restic's life to this OS thread, so the thread has to last as long.
	runtime.LockOSThread()
	err = cmd.Run()
	runtime.UnlockOSThread()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, explainRestic(err, redact(stderr.String(), env), before != "" && before == r.indexFiles())
	}
	return stdout.Bytes(), nil
}

// indexFiles names a local repository's index files. A prune replaces them before it
// deletes any data, so data that is missing while they stay the same is really lost.
// It returns "" when that cannot be told.
func (r *restic) indexFiles() string {
	if !filepath.IsAbs(r.spec.Repo) {
		return ""
	}
	entries, err := os.ReadDir(filepath.Join(r.spec.Repo, "index"))
	if err != nil {
		return ""
	}
	names := []string{"index:"}
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return strings.Join(names, " ")
}

// environ is this process's environment plus env_file. The repository goes in here
// because its address can hold a password.
func (r *restic) environ() ([]string, error) {
	vars := os.Environ()
	if r.spec.EnvFile != "" {
		data, err := os.ReadFile(r.spec.EnvFile)
		if err != nil {
			return nil, fmt.Errorf("cannot read env_file: %w", err)
		}
		more, err := parseEnv(string(data))
		if err != nil {
			return nil, fmt.Errorf("env_file %s: %w", r.spec.EnvFile, err)
		}
		vars = append(vars, more...)
	}
	var env []string
	for _, kv := range vars {
		name, _, _ := strings.Cut(kv, "=")
		switch name {
		// Each of these would override or clash with what the config file says.
		case "RESTIC_REPOSITORY", "RESTIC_REPOSITORY_FILE", "RESTIC_PASSWORD", "RESTIC_PASSWORD_FILE",
			"RESTIC_PASSWORD_COMMAND", "RESTIC_KEY_HINT", "RESTIC_HOST", "RESTIC_CACHE_DIR", "RESTIC_PROGRESS_FPS":
			continue
		}
		env = append(env, kv)
	}
	return append(env, "RESTIC_REPOSITORY="+r.spec.Repo), nil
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

var secretName = regexp.MustCompile(`(?i)key|secret|token|pass|auth|cred`)

// redact removes credentials that restic or a helper might repeat in an error.
func redact(s string, env []string) string {
	var secrets []string
	for _, kv := range env {
		name, value, _ := strings.Cut(kv, "=")
		if name == "RESTIC_REPOSITORY" {
			secrets = append(secrets, addressSecrets(value)...)
		} else if secretName.MatchString(name) && !strings.HasPrefix(value, "/") {
			secrets = append(secrets, value)
		}
	}
	// Longest first, so that no secret is broken up by a shorter one inside it.
	slices.SortFunc(secrets, func(a, b string) int { return len(b) - len(a) })
	for _, secret := range secrets {
		if len(secret) >= 4 {
			s = strings.ReplaceAll(s, secret, "***")
		} else if secret != "" {
			s = strings.ReplaceAll(s, "//"+secret+"@", "//***@")
		}
	}
	s = quotedAddress.ReplaceAllString(s, "parse the address")
	return quotedPiece.ReplaceAllString(s, "$1")
}

var (
	// The data arrived, and is not what was once written.
	corrupt = regexp.MustCompile(`(?i)ciphertext verification failed|invalid data returned|hash mismatch|wrong hash`)
	// Lost data looks like this, but so does a cut connection or a prune running alongside.
	unreadable = regexp.MustCompile(`(?i)not found in (repository|index)|<(data|index)/[0-9a-f]+>.*(no such file|does not exist|not found|too short)|unexpected EOF`)
	noDevices  = regexp.MustCompile(`mknod .*: operation not permitted`)
)

// explainRestic turns a failed run into a message for people. settled means a local
// repository that nobody was cleaning up during the run.
func explainRestic(err error, stderr string, settled bool) error {
	short := shorten(stderr)
	var exit *exec.ExitError
	code := 0
	if errors.As(err, &exit) {
		code = exit.ExitCode()
	}
	// restic before 0.17 has no separate exit codes, hence the texts.
	switch {
	case code == 12 || strings.Contains(stderr, "wrong password or no key found"):
		return errors.New("the password in password_file does not open this restic repository")
	case code == 10 || strings.Contains(stderr, "Is there a repository at the following location"):
		return errors.New("there is no restic repository at the address in repo. Check the address, and that the disk or share it is on is mounted")
	case corrupt.MatchString(stderr), settled && unreadable.MatchString(stderr):
		return explain(ErrDamaged, "part of the backup is damaged or missing: %s", short)
	case unreadable.MatchString(stderr):
		return fmt.Errorf("restic could not read part of the backup: %s. A lost connection or a \"restic prune\" at the same moment can cause this. If it keeps happening, run \"restic check\"", short)
	case noDevices.MatchString(stderr):
		return errors.New("the snapshot holds device files (such as those in /dev), which only root can restore. List just the folders the app needs under include in the drill's source, such as include: [/srv/app]")
	case short == "":
		return fmt.Errorf("restic did not work: %w", err)
	}
	return fmt.Errorf("restic did not work: %s", short)
}

// shorten picks the line of restic's error output that says most.
func shorten(stderr string) string {
	var fatal, detail, last string
	for _, line := range strings.Split(stderr, "\n") {
		line = strings.TrimSpace(line)
		var m struct {
			Message string `json:"message"`
		}
		if strings.HasPrefix(line, "{") && json.Unmarshal([]byte(line), &m) == nil && m.Message != "" {
			line, _, _ = strings.Cut(m.Message, "\n")
		}
		switch {
		case line == "":
			continue
		case strings.HasPrefix(line, "Fatal: ") && fatal == "":
			fatal = strings.TrimPrefix(line, "Fatal: ")
		case strings.HasPrefix(line, "ignoring error for ") && detail == "":
			detail = strings.TrimPrefix(line, "ignoring error for ")
		}
		last = line
	}
	out := last
	if fatal != "" {
		out = fatal
	}
	if detail != "" {
		out = detail
	}
	if r := []rune(out); len(r) > 300 {
		out = string(r[:300]) + "…"
	}
	return out
}

func (r *restic) Latest(ctx context.Context) (model.Snapshot, error) {
	args := []string{"--json"}
	var filters []string
	if r.spec.Host != "" {
		args = append(args, "--host="+r.spec.Host)
		filters = append(filters, "host "+r.spec.Host)
	}
	if len(r.spec.Tags) > 0 {
		// Joined by commas, restic wants all of the tags; as separate flags, any of them.
		tags := strings.Join(r.spec.Tags, ",")
		args = append(args, "--tag="+tags)
		filters = append(filters, "tags "+tags)
	}
	if r.spec.Path != "" {
		args = append(args, "--path="+r.spec.Path)
		filters = append(filters, "path "+r.spec.Path)
	}
	out, err := r.run(ctx, "snapshots", args...)
	if err != nil {
		return model.Snapshot{}, err
	}
	var all []listed
	if err := json.Unmarshal(out, &all); err != nil {
		return model.Snapshot{}, fmt.Errorf("cannot understand restic's list of snapshots: %w", err)
	}
	var newest model.Snapshot
	for _, s := range all {
		if s.ID != "" && (newest.ID == "" || s.Time.After(newest.Time)) {
			newest = s.Snapshot
		}
	}
	if err := oneJob(all); err != nil {
		return model.Snapshot{}, err
	}
	switch {
	case newest.ID != "":
		return newest, nil
	case len(filters) > 0:
		return model.Snapshot{}, explain(ErrNoSnapshot, "the repository opens, but no snapshot in it matches %s. Run \"restic snapshots\" to see what it holds", strings.Join(filters, ", "))
	}
	return model.Snapshot{}, explain(ErrNoSnapshot, "the repository opens, but there are no snapshots in it")
}

type listed struct {
	model.Snapshot
	Host  string   `json:"hostname"`
	Paths []string `json:"paths"`
}

// oneJob refuses snapshots of different machines or folders: the newest of them could
// belong to another job, and hide that the one meant here has stopped.
func oneJob(all []listed) error {
	type job struct {
		host, paths string
		newest      time.Time
	}
	var jobs []job
	hosts := map[string]bool{}
	for _, s := range all {
		sorted := slices.Sorted(slices.Values(s.Paths))
		j := job{s.Host, strings.Join(sorted, ", "), s.Time}
		hosts[s.Host] = true
		i := slices.IndexFunc(jobs, func(k job) bool { return k.host == j.host && k.paths == j.paths })
		if i < 0 {
			jobs = append(jobs, j)
		} else if j.newest.After(jobs[i].newest) {
			jobs[i].newest = j.newest
		}
	}
	if len(jobs) < 2 {
		return nil
	}
	slices.SortFunc(jobs, func(a, b job) int { return b.newest.Compare(a.newest) })
	const most = 5
	var lines []string
	for _, j := range jobs[:min(len(jobs), most)] {
		if r := []rune(j.paths); len(r) > 100 {
			j.paths = string(r[:100]) + "…"
		}
		lines = append(lines, fmt.Sprintf("host %s with %s (newest %s)", j.host, j.paths, j.newest.Format("2006-01-02")))
	}
	if n := len(jobs) - most; n > 0 {
		lines = append(lines, fmt.Sprintf("%d more", n))
	}
	advice := "Set path in the drill's source to a folder that only the right one contains"
	if len(hosts) > 1 {
		advice = "Set host in the drill's source, and path if one machine has several backups"
	}
	return fmt.Errorf("the repository holds more than one kind of backup, so it is not clear which to test: %s. %s. "+
		"If they are one job whose folders changed over time, give its current snapshots a tag (restic tag --add NAME SNAPSHOT, and --tag NAME in the backup job) and set tags: [NAME]",
		strings.Join(lines, "; "), advice)
}

func (r *restic) Size(ctx context.Context, s model.Snapshot) (int64, error) {
	if !snapshotID.MatchString(s.ID) {
		return 0, fmt.Errorf("%q is not a restic snapshot ID", s.ID)
	}
	if len(r.spec.Include) > 0 {
		// stats cannot count part of a snapshot. A dry run can, from restic 0.17 on.
		// Its target is never created.
		args := append([]string{"--dry-run", "--json", "--target=" + filepath.Join(os.TempDir(), "restoredrill-dry-run")}, r.includes()...)
		out, err := r.run(ctx, "restore", append(args, s.ID)...)
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		if n, ok := dryRunBytes(out); err == nil && ok {
			return n, nil
		}
	}
	out, err := r.run(ctx, "stats", "--mode=restore-size", "--json", s.ID)
	if err != nil {
		return 0, err
	}
	var stats struct {
		TotalSize int64 `json:"total_size"`
	}
	if err := json.Unmarshal(out, &stats); err != nil {
		return 0, fmt.Errorf("cannot understand restic's size report: %w", err)
	}
	return stats.TotalSize, nil
}

func dryRunBytes(out []byte) (int64, bool) {
	for _, line := range bytes.Split(out, []byte("\n")) {
		var m struct {
			Type  string `json:"message_type"`
			Bytes int64  `json:"total_bytes"`
		}
		if json.Unmarshal(line, &m) == nil && m.Type == "summary" {
			return m.Bytes, true
		}
	}
	return 0, false
}

var literal = strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`)

// includes turns Include into flags. restic takes patterns; Include holds plain paths.
func (r *restic) includes() []string {
	var out []string
	for _, inc := range r.spec.Include {
		out = append(out, "--include="+literal.Replace(path.Join("/", inc)))
	}
	return out
}

func (r *restic) Restore(ctx context.Context, s model.Snapshot, dest string) error {
	if !snapshotID.MatchString(s.ID) {
		return fmt.Errorf("%q is not a restic snapshot ID", s.ID)
	}
	if err := emptyDest(dest); err != nil {
		return err
	}
	args := append([]string{"--quiet", "--target=" + dest}, r.includes()...)
	if _, err := r.run(ctx, "restore", append(args, s.ID)...); err != nil {
		return err
	}
	// restic is content when an include matches nothing.
	for _, inc := range r.spec.Include {
		if _, err := os.Lstat(filepath.Join(dest, path.Join("/", inc))); errors.Is(err, os.ErrNotExist) {
			return explain(ErrNotInBackup, "the snapshot has no %s, which include asks for", inc)
		}
	}
	return nil
}
