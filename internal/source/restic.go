package source

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kinryulabs/undisaster/internal/dated"
	"github.com/kinryulabs/undisaster/internal/disk"
	"github.com/kinryulabs/undisaster/internal/model"
)

type restic struct {
	spec model.SourceSpec
}

var answerWithin = 5 * time.Minute // a variable for tests

// Stopped is the error when a restic that was still busy had to end. It keeps what restic
// complained about until then.
type Stopped struct {
	error
	Complaint string
}

var retrying = regexp.MustCompile(`returned error, retrying after [^:]*: (.*)`)

// complaint is why restic kept trying. What it says last is only that it was stopped.
func complaint(stderr string) string {
	found := retrying.FindAllStringSubmatch(stderr, -1)
	if len(found) == 0 {
		return ""
	}
	return shorten(found[len(found)-1][1])
}

func (s *Stopped) Unwrap() error { return s.error }

func (s *Stopped) said() string {
	if s.Complaint == "" {
		return ""
	}
	return ". restic said: " + s.Complaint
}

var snapshotID = regexp.MustCompile(`^[0-9a-f]{8,64}$`)

// run returns what restic prints.
func (r *restic) run(ctx context.Context, sub string, args ...string) ([]byte, error) {
	var out bytes.Buffer
	if err := r.stream(ctx, &out, sub, args...); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// stream is the only place restic is started.
func (r *restic) stream(ctx context.Context, stdout io.Writer, sub string, args ...string) error {
	switch sub {
	case "snapshots", "stats", "restore", "ls":
	default:
		return fmt.Errorf("restic %s is not allowed: only snapshots, stats, restore and ls are", sub)
	}
	bin := os.Getenv("RESTIC_BINARY")
	if bin == "" {
		bin = "restic"
	}
	for _, file := range []string{r.spec.Repo, r.spec.PasswordFile} {
		if filepath.IsAbs(file) {
			if err := disk.Answers(file); err != nil {
				return err
			}
		}
	}
	bin, err := exec.LookPath(bin)
	if err != nil {
		return errors.New("restic is not installed, or not where it can be found. Install it, or set RESTIC_BINARY to its full path")
	}
	if r.spec.PasswordCommand != "" {
		// restic runs it.
	} else if pw, err := os.ReadFile(r.spec.PasswordFile); err != nil {
		if errors.Is(err, os.ErrPermission) {
			return fmt.Errorf("cannot read password_file: %w. Run undisaster as a user who may read the password and the repository", err)
		}
		return fmt.Errorf("cannot read password_file: %w", err)
	} else if len(bytes.TrimSpace(pw)) == 0 {
		return fmt.Errorf("password_file %s is empty", r.spec.PasswordFile)
	}
	env, err := r.environ()
	if err != nil {
		return err
	}

	// --no-cache: a local cache could hide that the repository itself has lost data.
	argv := []string{sub, "--no-lock", "--no-cache"}
	if r.spec.PasswordCommand != "" {
		env = append(env, "RESTIC_PASSWORD_COMMAND="+r.spec.PasswordCommand)
	} else {
		argv = append(argv, "--password-file="+r.spec.PasswordFile)
	}
	argv = append(argv, args...)
	before := r.indexFiles()
	stderr, err := streamTool(ctx, "", env, stdout, bin, argv...)
	if errors.Is(err, errLeftRunning) { // ssh, kept for the next connection
		err = nil
	}
	if ctx.Err() != nil {
		return &Stopped{ctx.Err(), complaint(redact(stderr, env))}
	}
	if err != nil {
		return explainRestic(err, redact(stderr, env), before != "" && before == r.indexFiles())
	}
	if sub == "snapshots" {
		return skipped(redact(stderr, env))
	}
	return nil
}

// skipped looks for snapshots that restic before 0.20 left out of its list with no more
// than a remark. The newest backup could be one of them.
func skipped(stderr string) error {
	for _, line := range strings.Split(stderr, "\n") {
		// One that is gone was forgotten just now.
		if !strings.HasPrefix(line, `Ignoring "`) && !strings.HasPrefix(line, "could not load snapshot") || strings.Contains(line, "no such file") || strings.Contains(line, "does not exist") {
			continue
		}
		if err := damagedSnapshot(line); err != nil {
			return err
		}
		return fmt.Errorf("restic could not read all snapshots, so the newest may be missing: %s", shorten(line))
	}
	return nil
}

// The wordings of 0.16 and later, of 0.15, and of those before.
var loadSnapshot = regexp.MustCompile(`(?:failed to|could not) load snapshot ([0-9a-f]+)|<snapshot/([0-9a-f]+)>`)

func damagedSnapshot(stderr string) error {
	m := loadSnapshot.FindStringSubmatch(stderr)
	if m == nil || !corrupt.MatchString(stderr) {
		return nil
	}
	return explain(ErrDamaged, "the snapshot %s in the repository is damaged, and nobody can tell any more whether it was the newest. Others may still be fine. Run \"restic check\" to see more", m[1]+m[2])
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
	vars, err := withEnvFile(r.spec.EnvFile)
	if err != nil {
		return nil, err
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

var secretName = regexp.MustCompile(`(?i)key|secret|token|pass|auth|cred|sas|sig`)

var addressQuery = regexp.MustCompile(`(https?://[^\s"?]+)\?[^\s"]*`)

// redact removes credentials that restic or a helper might repeat in an error.
func redact(s string, env []string) string {
	var secrets []string
	for _, kv := range env {
		name, value, _ := strings.Cut(kv, "=")
		if name == "RESTIC_REPOSITORY" {
			secrets = append(secrets, addressSecrets(value)...)
		} else if name != "UNDISASTER_SNAPSHOT" && secretName.MatchString(name) && !strings.HasPrefix(value, "/") {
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
	// Azure's addresses carry the credential, in an order that is not that of env_file.
	s = addressQuery.ReplaceAllString(s, "$1?***")
	s = login.ReplaceAllString(s, "://***@")
	s = quotedAddress.ReplaceAllString(s, "parse the address")
	return quotedPiece.ReplaceAllString(s, "$1")
}

var (
	// The data arrived, and is not what was once written.
	corrupt = regexp.MustCompile(`(?i)ciphertext verification failed|invalid data returned|hash mismatch|wrong hash`)
	// Lost data looks like this, but so does a cut connection or a prune running alongside.
	unreadable = regexp.MustCompile(`(?i)not found in (repository|index)|<(data|index)/[0-9a-f]+>.*(no such file|does not exist|not found|too short)|unexpected EOF`)
	login      = regexp.MustCompile(`://[^/\s:@]*:[^/\s@]+@`)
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
		return errors.New("the password from password_file or password_command does not open this restic repository")
	case code == 10 || strings.Contains(stderr, "Is there a repository at the following location"):
		return errors.New("there is no restic repository at the address in repo. Check the address, and that the disk or share it is on is mounted")
	case damagedSnapshot(stderr) != nil:
		return damagedSnapshot(stderr)
	case corrupt.MatchString(stderr), settled && unreadable.MatchString(stderr):
		return explain(ErrDamaged, "part of the backup is damaged or missing: %s", short)
	case unreadable.MatchString(stderr):
		return fmt.Errorf("restic could not read part of the backup: %s. A lost connection or a \"restic prune\" at the same moment can cause this. If it keeps happening, run \"restic check\"", short)
	case strings.Contains(stderr, "Host key verification failed"):
		return errors.New("ssh does not know the server with the repository yet. Connect to it once by hand with ssh, as the user that runs undisaster")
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
		if mark := strings.ToLower(line); detail == "" && (strings.Contains(mark, "integrity error") || strings.Contains(mark, "checksum mismatch")) { // borg says more after it
			detail = line
		}
		if !strings.Contains(line, "Error is not recoverable") && !strings.Contains(line, "Exiting with failure status") { // tar's last words
			last = line
		}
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

// filters returns the arguments that pick this source's snapshots, and the same in words.
func (r *restic) filters() (args, filters []string) {
	args = []string{"--json"}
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
	return args, filters
}

func noSnapshot(filters []string) error {
	if len(filters) > 0 {
		return explain(ErrNoSnapshot, "the repository opens, but no snapshot in it matches %s. Run \"restic snapshots\" to see what it holds", strings.Join(filters, ", "))
	}
	return explain(ErrNoSnapshot, "the repository opens, but there are no snapshots in it")
}

var resticVersion = regexp.MustCompile(`^restic 0\.(\d+)\.\d+ `)

// tooOld refuses a restic that ends without an error after it could not read the data.
func tooOld(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, _, err := runTool(ctx, "", nil, cmp.Or(os.Getenv("RESTIC_BINARY"), "restic"), "version")
	m := resticVersion.FindSubmatch(out)
	if err != nil || m == nil {
		return nil
	}
	if minor, _ := strconv.Atoi(string(m[1])); minor < 12 {
		return fmt.Errorf("restic 0.%s does not report all damage. Install restic 0.12 or newer, or set RESTIC_BINARY to one", m[1])
	}
	return nil
}

func (r *restic) Latest(ctx context.Context) (model.Snapshot, error) {
	args, filters := r.filters()
	// restic tries a storage that refuses it again and again, for a quarter of an hour.
	limit := answerWithin
	if until, ok := ctx.Deadline(); ok {
		limit = max(limit, time.Until(until)/2) // many snapshots take long on slow storage
	}
	sctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	out, err := r.run(sctx, "snapshots", args...)
	var stopped *Stopped
	if ctx.Err() == nil && errors.As(err, &stopped) {
		return model.Snapshot{}, fmt.Errorf("the repository gave no answer within %s%s", limit.Round(time.Second), stopped.said())
	}
	if err != nil {
		return model.Snapshot{}, err
	}
	if err := tooOld(ctx); err != nil {
		return model.Snapshot{}, err
	}
	var all []listed
	if err := json.Unmarshal(out, &all); err != nil {
		return model.Snapshot{}, fmt.Errorf("cannot understand restic's list of snapshots: %w", err)
	}
	var newest model.Snapshot
	for _, s := range all {
		if s.ID != "" && oldEnough(s.Time, r.spec.OlderThan.D()) && (newest.ID == "" || s.Time.After(newest.Time)) {
			newest = s.Snapshot
			newest.Paths = s.Paths
		}
	}
	if !r.spec.OneJob {
		if err := oneJob(all, len(r.spec.Tags) > 0); err != nil {
			return model.Snapshot{}, err
		}
	}
	if newest.ID == "" && r.spec.OlderThan > 0 && len(all) > 0 {
		return model.Snapshot{}, explain(ErrNoSnapshot, "the repository has no snapshot as old as older_than asks for")
	}
	if newest.ID == "" {
		return model.Snapshot{}, noSnapshot(filters)
	}
	return newest, nil
}

type listed struct {
	model.Snapshot
	Host  string   `json:"hostname"`
	Paths []string `json:"paths"`
}

// oneJob refuses snapshots of different machines or folders: the newest of them could
// belong to another job, and hide that the one meant here has stopped. With a tag they may
// follow each other: a container can get a new host name, and a dump a new path.
func oneJob(all []listed, tagged bool) error {
	type job struct {
		host, paths string
		oldest      time.Time
		newest      time.Time
	}
	var jobs []job
	hosts := map[string]bool{}
	for _, s := range all {
		sorted := slices.Sorted(slices.Values(s.Paths))
		j := job{s.Host, strings.Join(sorted, pathSep), s.Time, s.Time}
		hosts[s.Host] = true
		i := slices.IndexFunc(jobs, func(k job) bool { return k.host == j.host && k.paths == j.paths })
		if i < 0 {
			jobs = append(jobs, j)
			continue
		}
		if j.newest.After(jobs[i].newest) {
			jobs[i].newest = j.newest
		}
		if j.oldest.Before(jobs[i].oldest) {
			jobs[i].oldest = j.oldest
		}
	}
	if len(jobs) < 2 {
		return nil
	}
	slices.SortFunc(jobs, func(a, b job) int { return b.newest.Compare(a.newest) })
	if tagged {
		inTurn := true
		for i, older := range jobs[1:] {
			inTurn = inTurn && older.newest.Before(jobs[i].oldest) && alike(older.host, older.paths, jobs[i].host, jobs[i].paths)
		}
		if inTurn {
			return nil
		}
	}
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
	if tagged {
		return fmt.Errorf("snapshots of more than one job have the tag, so it is not clear which to test: %s. %s, or give each job its own tag. If they are one job whose host or folders changed, set one_job: true", strings.Join(lines, "; "), advice)
	}
	return fmt.Errorf("the repository holds more than one kind of backup, so it is not clear which to test: %s. %s. "+
		"If they are one job whose host or folders changed, set one_job: true",
		strings.Join(lines, "; "), advice)
}

func (r *restic) Size(ctx context.Context, s model.Snapshot) (int64, error) {
	if !snapshotID.MatchString(s.ID) {
		return 0, fmt.Errorf("%q is not a restic snapshot ID", s.ID)
	}
	if len(r.spec.Include) > 0 {
		// stats cannot count part of a snapshot. A dry run can, from restic 0.17 on.
		// Its target is never created.
		args := append([]string{"--dry-run", "--json", "--target=" + filepath.Join(os.TempDir(), "undisaster-dry-run")}, includes(r.include(s))...)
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

// includes turns plain paths into flags. restic takes patterns.
func includes(paths []string) []string {
	var out []string
	for _, inc := range paths {
		out = append(out, "--include="+literal.Replace(path.Join("/", inc)))
	}
	return out
}

func (r *restic) Restore(ctx context.Context, s model.Snapshot, dest string) error {
	return r.restore(ctx, s, dest, r.include(s))
}

// include returns the folders to restore. Those of one_job can have a * where the folder
// has another name in every backup; the snapshot knows which it was.
func (r *restic) include(s model.Snapshot) []string {
	if !r.spec.OneJob {
		return r.spec.Include
	}
	var out []string
	for _, inc := range r.spec.Include {
		if strings.Contains(inc, "*") {
			for _, p := range s.Paths {
				if real, ok := follow(inc, p); ok {
					inc = real
					break
				}
			}
		}
		out = append(out, inc)
	}
	return out
}

// follow puts the names in the folder p in place of the wildcards in pattern.
func follow(pattern, p string) (string, bool) {
	want, have := strings.Split(path.Clean(pattern), "/"), strings.Split(path.Clean(p), "/")
	for i := range min(len(want), len(have)) {
		if ok, err := path.Match(strings.NewReplacer(`\`, `\\`, "?", `\?`, "[", `\[`).Replace(want[i]), have[i]); err != nil || !ok {
			return "", false
		}
		want[i] = have[i]
	}
	return strings.Join(want, "/"), true
}

func (r *restic) restore(ctx context.Context, s model.Snapshot, dest string, include []string) error {
	if !snapshotID.MatchString(s.ID) {
		return fmt.Errorf("%q is not a restic snapshot ID", s.ID)
	}
	if err := emptyDest(dest); err != nil {
		return err
	}
	args := append([]string{"--quiet", "--target=" + dest}, includes(include)...)
	if _, err := r.run(ctx, "restore", append(args, s.ID)...); err != nil {
		return err
	}
	// restic is content when an include matches nothing.
	for _, inc := range include {
		if _, err := os.Lstat(filepath.Join(dest, path.Join("/", inc))); errors.Is(err, os.ErrNotExist) {
			return notInSnapshot(inc)
		}
	}
	return nil
}

func notInSnapshot(inc string) error {
	if strings.Contains(inc, "*") {
		return fmt.Errorf("the snapshot has no %s, which include asks for. A * there only works with one_job, for a folder that was itself given to restic backup; else write the folder's full name", inc)
	}
	return explain(ErrNotInBackup, "the snapshot has no %s, which include asks for", inc)
}

// madeUpHost matches the names that Docker, Podman and Kubernetes give to containers.
var madeUpHost = regexp.MustCompile(`^(?:[0-9a-f]{12}|(.+)-\d{8,10}-[0-9a-z]{5}|(.+)-[0-9a-f]{8,10}-[0-9a-z]{5})$`)

// SteadyHost returns the part of a made-up host name that stays, if it is one.
func SteadyHost(host string) (string, bool) {
	m := madeUpHost.FindStringSubmatch(host)
	if m == nil {
		return host, false
	}
	return m[1] + m[2] + "-*", true
}

const pathSep = ", "

// alike tells whether two jobs with the same tag, one after the other, are surely the same:
// two ordinary hosts or folders can be two jobs, of which one has stopped.
func alike(hostA, pathsA, hostB, pathsB string) bool {
	hostA, _ = SteadyHost(hostA)
	hostB, _ = SteadyHost(hostB)
	if hostA != hostB {
		return false
	}
	if dated.Strip(pathsA) == dated.Strip(pathsB) {
		return true
	}
	b := strings.Split(pathsB, pathSep)
	return slices.ContainsFunc(strings.Split(pathsA, pathSep), func(p string) bool { return slices.Contains(b, p) }) // a folder was added or left out
}
