// Package source reads backups: restic repositories, plain folders, tar
// files, and anything else through commands. Nothing in it ever writes to a backup; what
// the user's own commands do is up to them.
package source

import (
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/kinryulabs/undisaster/internal/model"
)

// These mark errors that are the backup's fault, rather than a failure to look at it.
var (
	ErrNoSnapshot  = errors.New("no backup found")
	ErrNotInBackup = errors.New("not in the backup")
	ErrDamaged     = errors.New("the backup is damaged")
)

// BackupAtFault reports whether err proves something about the backup itself.
func BackupAtFault(err error) bool {
	return errors.Is(err, ErrNoSnapshot) || errors.Is(err, ErrNotInBackup) || errors.Is(err, ErrDamaged)
}

// explained is a message for people that errors.Is still matches to its kind.
type explained struct {
	kind error
	msg  string
}

func (e *explained) Error() string { return e.msg }
func (e *explained) Unwrap() error { return e.kind }

func explain(kind error, format string, a ...any) error {
	return &explained{kind, fmt.Sprintf(format, a...)}
}

// New returns the source for spec. It does not touch the backup yet.
func New(spec model.SourceSpec) (model.Source, error) {
	switch spec.Type {
	case "restic":
		if spec.Repo == "" || (spec.PasswordFile == "") == (spec.PasswordCommand == "") {
			return nil, errors.New("a restic source needs repo, and password_file or password_command")
		}
		return &restic{spec: spec}, nil
	case "dir":
		if spec.Path == "" {
			return nil, errors.New("a dir source needs path")
		}
		return newDir(spec)
	case "archive":
		if spec.Path == "" {
			return nil, errors.New("an archive source needs path")
		}
		return &archive{pattern: spec.Path, older: spec.OlderThan.D()}, nil
	case "command":
		return newCommand(spec)
	}
	return nil, fmt.Errorf("unknown source type %q: use restic, dir, archive or command", spec.Type)
}

// oldEnough tells whether a backup from t is old enough. A limit of 0 allows all.
func oldEnough(t time.Time, limit time.Duration) bool { return limit <= 0 || time.Since(t) >= limit }

// emptyDest makes sure dest is an empty folder, so that a restore can neither
// overwrite anything nor be led elsewhere by a link that is already there.
func emptyDest(dest string) error {
	if err := os.MkdirAll(dest, 0o700); err != nil {
		return err
	}
	entries, err := os.ReadDir(dest)
	if err != nil {
		return err
	}
	if len(entries) > 0 {
		return fmt.Errorf("refusing to restore into %s, because it is not empty", dest)
	}
	return nil
}
