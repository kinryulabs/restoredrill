package source

import (
	"context"
	"errors"

	"github.com/kinryulabs/undisaster/internal/model"
)

// Picker is a Lister that can also restore just some of what it listed.
type Picker interface {
	Lister
	// RestoreOnly is Restore for the given paths, as List gave them. The folders that
	// lead to them come along.
	RestoreOnly(ctx context.Context, s model.Snapshot, dest string, paths []string) error
}

var (
	_ Picker = (*restic)(nil)
	_ Picker = (*dir)(nil)
)

func (r *restic) RestoreOnly(ctx context.Context, s model.Snapshot, dest string, paths []string) error {
	return r.restore(ctx, s, dest, paths)
}

func (d *dir) RestoreOnly(ctx context.Context, s model.Snapshot, dest string, paths []string) error {
	some := *d
	some.only(paths)
	err := some.Restore(ctx, s, dest)
	if errors.Is(err, ErrNotInBackup) { // List has just seen it
		return errors.New("the backup changed while it was being read. Run the drill when no backup is being made")
	}
	return err
}
