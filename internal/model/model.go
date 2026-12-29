// Package model holds the types and interfaces shared by every other package.
// It has no logic beyond small helpers, and imports nothing from this module.
package model

import (
	"context"
	"io"
	"io/fs"
	"time"
)

// Status is the outcome of a check or a whole drill.
type Status string

const (
	Pass  Status = "pass"  // proven to work
	Fail  Status = "fail"  // the backup is not good enough
	Error Status = "error" // the drill could not be carried out; nothing was proven
)

// Worst returns the more serious of two statuses. Fail outranks Error: a proven
// problem must not be hidden by an infrastructure one.
func Worst(a, b Status) Status {
	rank := map[Status]int{Pass: 0, Error: 1, Fail: 2}
	if rank[b] > rank[a] {
		return b
	}
	return a
}

// Config is the user's undisaster.yaml.
type Config struct {
	StateDir string  `yaml:"state_dir"` // history and reports
	WorkDir  string  `yaml:"work_dir"`  // restores land here, then are deleted
	Engine   string  `yaml:"engine"`    // podman | docker | "" (auto, podman first)
	Jobs     int     `yaml:"jobs"`      // drills at the same time; 0 = by memory and processors
	Drills   []Drill `yaml:"drills"`
	// Others are files that other machines wrote with "status --json". Globs allowed.
	Others []string `yaml:"others"`
	Notify []Notify `yaml:"notify"`
}

type Drill struct {
	Name    string            `yaml:"name"`
	Every   Duration          `yaml:"every"`   // overdue after this long without a pass
	MaxAge  Duration          `yaml:"max_age"` // required: newest snapshot must be younger
	Timeout Duration          `yaml:"timeout"`
	Source  SourceSpec        `yaml:"source"`
	Recipe  string            `yaml:"recipe"` // built-in name, or path relative to the config file
	Vars    map[string]string `yaml:"vars"`
	// MaxShrink is how many percent smaller, in bytes or in files, the backup may be than
	// the one that last passed. nil means DefaultMaxShrink; 100 switches it off.
	MaxShrink *int64 `yaml:"max_shrink"`

	// Sample, such as 20g, is how much to restore of the folders the recipe names under
	// sample. Files that are left out are looked up in the backup's own list.
	Sample      string `yaml:"sample"`
	SampleBytes int64  `yaml:"-"` // filled by config

	Loaded *Recipe `yaml:"-"` // filled by config: vars substituted, validated
	// Fingerprint changes when the source or the recipe does. Older results then no
	// longer prove anything about this drill.
	Fingerprint string `yaml:"-"`
	// Backup is the same for the source alone.
	Backup string `yaml:"-"`
}

const DefaultMaxShrink = 50

type SourceSpec struct {
	Type         string `yaml:"type"` // restic | dir | archive | command
	Repo         string `yaml:"repo"`
	PasswordFile string `yaml:"password_file"`
	// PasswordCommand prints the password. restic runs it.
	PasswordCommand string   `yaml:"password_command"`
	EnvFile         string   `yaml:"env_file"` // KEY=VALUE, for cloud credentials
	Host            string   `yaml:"host"`
	Tags            []string `yaml:"tags"`
	Path            string   `yaml:"path"` // dir: folder to copy. archive: tar files, globs allowed. restic: snapshot path filter
	// DatedBy, for dir, names a file whose date says when the backup ran, such as a log
	// the backup job writes. Globs allowed, newest match wins. Without it, the newest
	// file of all counts, which is wrong when nothing changes for a while.
	DatedBy string   `yaml:"dated_by"`
	Include []string `yaml:"include"` // restore only these paths
	// OneJob says that all snapshots which Host, Path and Tags leave are of one job, even if
	// their hosts or folders differ.
	OneJob bool `yaml:"one_job"`
	// OlderThan, for restic and archive, passes over backups younger than this, to test
	// one from longer ago.
	OlderThan Duration `yaml:"older_than"`
	// Command, for type command, restores the newest backup into the folder it is
	// started in ($UNDISASTER_DEST). TimeCommand prints when that backup was made, and
	// optionally its name, which Command then finds in $UNDISASTER_SNAPSHOT.
	Command     []string `yaml:"command"`
	TimeCommand []string `yaml:"time_command"`
}

type Notify struct {
	On      string   `yaml:"on"`      // failure (default) | always
	Webhook string   `yaml:"webhook"` // POST JSON
	Ntfy    string   `yaml:"ntfy"`    // POST plain text to an ntfy topic URL
	Command []string `yaml:"command"` // JSON on stdin
	Discord string   `yaml:"discord"` // address of a webhook
	Slack   string   `yaml:"slack"`   // address of an incoming webhook
	// Telegram is the chat; the bot's token is in TokenFile.
	Telegram string `yaml:"telegram"`
	Gotify   string `yaml:"gotify"` // address of the server
	// TokenFile holds the token for telegram, gotify or ntfy, or the last part of the
	// address for discord or slack. It is read for every message.
	TokenFile string `yaml:"token_file"`

	Email        string `yaml:"email"` // recipients, separated by commas
	From         string `yaml:"from"`  // filled by config: User if left out
	SMTP         string `yaml:"smtp"`  // host:port; TLS from the start on 465, STARTTLS elsewhere
	User         string `yaml:"user"`
	PasswordFile string `yaml:"password_file"`

	// Ping is called after every complete run, so that a monitor such as healthchecks.io
	// can raise the alarm when undisaster itself has stopped running.
	Ping string `yaml:"ping"`
}

// Recipe says how to bring one app back and how to tell that it is really back.
type Recipe struct {
	Name        string         `yaml:"name"`
	Description string         `yaml:"description"`
	Vars        map[string]Var `yaml:"vars"`
	Services    []Service      `yaml:"services"`        // started in order
	Checks      []Check        `yaml:"checks"`          // run in order after all services are ready
	Sample      *Sampling      `yaml:"sample" json:"-"` // changes no verdict of a full drill
}

// Sampling says which folders may be restored in part, because no check needs the
// content of every file in them.
type Sampling struct {
	Paths []string `yaml:"paths"` // inside the restored tree, no globs
	Keep  []string `yaml:"keep"`  // names of files and folders below those to always restore
	// Listed are folders of which no file is ever picked, such as previews that the app
	// can make again.
	Listed []string `yaml:"listed"`
}

type Var struct {
	Help     string `yaml:"help"`
	Default  string `yaml:"default"`
	Required bool   `yaml:"required"`
}

// Service is one throwaway container. Its name is its hostname on the drill network.
type Service struct {
	Name    string            `yaml:"name"`
	Image   string            `yaml:"image"`
	Command []string          `yaml:"command"`
	Env     map[string]string `yaml:"env"`
	User    string            `yaml:"user"`
	Mounts  []Mount           `yaml:"mounts"`
	Ready   Probe             `yaml:"ready"`
	Memory  string            `yaml:"memory"`  // limit, such as 4g; 2g if empty
	Prepare [][]string        `yaml:"prepare"` // after ready, before load: commands run in the container
	Load    *Load             `yaml:"load"`    // after that: load a database dump
	Setup   [][]string        `yaml:"setup"`   // after load: commands run in the container
}

// Mount exposes restored data, writable, to a container. It is always the
// throwaway copy, never the backup or the live app.
type Mount struct {
	From string `yaml:"from"` // path inside the restored tree; globs allowed, newest match wins
	To   string `yaml:"to"`
}

type Load struct {
	Engine   string `yaml:"engine"` // postgres | mysql
	Dump     string `yaml:"dump"`   // path inside the restored tree; globs allowed, newest match wins
	Database string `yaml:"database"`
	User     string `yaml:"user"`
	Password string `yaml:"password"`
	// Newest: a dump that says when it was made (MySQL's, and PostgreSQL's custom format)
	// was made at most this long before the snapshot. A copy can carry a newer file date.
	Newest Duration `yaml:"newest"`
}

// Probe is repeated until it succeeds or Timeout passes. Set Exec or HTTP.
type Probe struct {
	Exec    []string   `yaml:"exec"` // exit status 0
	HTTP    *HTTPProbe `yaml:"http"`
	Timeout Duration   `yaml:"timeout"`
}

type HTTPProbe struct {
	URL      string            `yaml:"url"` // host is the service name
	Headers  map[string]string `yaml:"headers"`
	Status   int               `yaml:"status"` // default 200
	Contains string            `yaml:"contains"`
}

// Check is one claim about the restored app. Type decides which fields apply.
type Check struct {
	Type string `yaml:"type"` // files | file_types | sqlite | sql | http | exec | files_match
	Name string `yaml:"name"` // plain-language claim, shown in reports

	// files: Path exists; MinFiles / MinBytes / Newest apply to what is under it.
	Path     string   `yaml:"path"`
	MinFiles int      `yaml:"min_files"`
	MinBytes int64    `yaml:"min_bytes"`
	Newest   Duration `yaml:"newest"` // newest file (or, for sql/sqlite, the returned time) is within this of the snapshot time

	// files: SHA256 is the checksum of the one file at Path.
	SHA256 string `yaml:"sha256"`
	// file_types: how many percent of the files under Path may hold something else than
	// their name says.
	MaxDamaged int64 `yaml:"max_damaged"`

	// sqlite (Path is the database; integrity is always checked first) and
	// sql (Service + Load credentials of that service).
	Service string `yaml:"service"`
	Query   string `yaml:"query"` // one row, one column, except files_match
	Min     *int64 `yaml:"min"`   // result, as an integer, is at least this

	// http, exec
	HTTP    *HTTPProbe `yaml:"http"`
	Command []string   `yaml:"command"` // exec: run in Service, exit status 0
	// Show puts the first lines the command prints into the result when it fails. They
	// are stored and sent out, so the command must print names only, never contents.
	Show bool `yaml:"show"`

	// files_match: Query (against Service, or the SQLite file at Path) returns one
	// file path per row, and optionally its size in bytes as a second column. Each, after StripPrefix, must exist under Root.
	Root        string `yaml:"root"`
	StripPrefix string `yaml:"strip_prefix"`
	MaxMissing  int    `yaml:"max_missing"`
}

// Snapshot identifies what was restored.
type Snapshot struct {
	ID    string    `json:"id"`
	Time  time.Time `json:"time"`
	Paths []string  `json:"-"` // that were backed up; restic only
	// Named is the date in the name, if Time comes from it and not from the file, whose own
	// time is then the later FileTime.
	Named    time.Time `json:"-"`
	FileTime time.Time `json:"-"`
}

// OldByName tells that only the name says that the snapshot is older than limit.
func (s Snapshot) OldByName(limit time.Duration) bool {
	return !s.Named.IsZero() && time.Since(s.Time) > limit && time.Since(s.FileTime) <= limit
}

// Source reads backups. Implementations must never write to the backup.
type Source interface {
	Latest(ctx context.Context) (Snapshot, error)
	// Size estimates restored bytes, for the disk space check. 0 means unknown.
	Size(ctx context.Context, s Snapshot) (int64, error)
	// Restore writes the snapshot's tree under dest, so that a file backed up as
	// /srv/app/x lands at dest/srv/app/x (dir: relative to Path).
	Restore(ctx context.Context, s Snapshot, dest string) error
}

// Engine runs throwaway containers. Everything it creates carries the run ID as
// a label, so Cleanup can remove it even after a crash.
type Engine interface {
	Name() string
	// Storage is the folder in which containers and volumes grow.
	Storage() string
	// Start creates the run's isolated network when needed (no route out) and starts svc.
	// binds maps absolute host path to container path.
	Start(ctx context.Context, runID string, svc Service, binds map[string]string) (containerID string, err error)
	Running(ctx context.Context, containerID string) (bool, error)
	// OutOfMemory reports whether a stopped container was killed at its memory limit.
	OutOfMemory(ctx context.Context, containerID string) bool
	// Exec returns stdout untrimmed. When the command itself fails, the error works with ExitCode.
	Exec(ctx context.Context, containerID string, argv []string, stdin []byte) (stdout string, err error)
	// ExecTo is Exec for output of any size.
	ExecTo(ctx context.Context, containerID string, argv []string, stdin []byte, stdout io.Writer) error
	// CopyIn places a host file inside the container.
	CopyIn(ctx context.Context, containerID, hostPath, containerPath string) error
	// HTTP makes a GET from inside the run's network, using a helper container.
	HTTP(ctx context.Context, runID string, p HTTPProbe) (status int, body string, err error)
	Logs(ctx context.Context, containerID string, lines int) string
	// Pull fetches an image if missing. It is the only step that uses the network.
	Pull(ctx context.Context, image string) error
	// Cleanup removes containers, volumes and network of runID ("" = every run in this
	// engine's scope).
	Cleanup(ctx context.Context, runID string) error
	// RemoveTree deletes a restored tree, including files owned by container users.
	RemoveTree(ctx context.Context, dir string) error
}

// Env is what checks get to work with.
type Env struct {
	RunID      string
	Root       string // restored tree on the host
	Snapshot   Snapshot
	Engine     Engine
	Services   map[string]Service
	Containers map[string]string // service name -> container ID
	// Unopened tells the files of which a sample left out the content. nil: none.
	Unopened func(fs.FileInfo) bool
}

// OnlyListed tells whether the file's name, size and date come from the backup's list,
// while its content was not restored.
func (e *Env) OnlyListed(info fs.FileInfo) bool { return e.Unopened != nil && e.Unopened(info) }

type CheckResult struct {
	Name    string  `json:"name"`
	Type    string  `json:"type"`
	Status  Status  `json:"status"`
	Detail  string  `json:"detail"` // plain language; never file contents or secrets
	Seconds float64 `json:"seconds"`
}

type Result struct {
	Drill       string `json:"drill"`
	RunID       string `json:"run_id"`
	Fingerprint string `json:"fingerprint"`
	// Backup identifies the source alone. Sizes can be compared as long as it is the same.
	Backup         string    `json:"backup,omitempty"`
	Status         Status    `json:"status"`
	Summary        string    `json:"summary"` // one plain sentence
	Snapshot       Snapshot  `json:"snapshot"`
	Started        time.Time `json:"started"`
	Seconds        float64   `json:"seconds"`
	RestoreSeconds float64   `json:"restore_seconds"`
	RestoredBytes  int64     `json:"restored_bytes"`
	RestoredFiles  int64     `json:"restored_files"`
	// What a sample left out: files that were only looked up in the backup's list.
	UnopenedFiles int64         `json:"unopened_files,omitempty"`
	UnopenedBytes int64         `json:"unopened_bytes,omitempty"`
	SampleSeed    int64         `json:"sample_seed,omitempty"` // picks the same files again
	Checks        []CheckResult `json:"checks"`
}
