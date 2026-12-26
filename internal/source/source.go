// Package source reads backups: restic repositories and plain folders.
// Nothing in it ever writes to a backup.
package source

import (
	"errors"
	"fmt"
	"os"

	"github.com/kinryulabs/restoredrill/internal/model"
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
		if spec.Repo == "" || spec.PasswordFile == "" {
			return nil, errors.New("a restic source needs repo and password_file")
		}
		return &restic{spec: spec}, nil
	case "dir":
		if spec.Path == "" {
			return nil, errors.New("a dir source needs path")
		}
		return newDir(spec)
	}
	return nil, fmt.Errorf("unknown source type %q: use restic or dir", spec.Type)
}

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
