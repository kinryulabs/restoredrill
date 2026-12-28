package source

import (
	"context"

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
	return some.Restore(ctx, s, dest)
}
