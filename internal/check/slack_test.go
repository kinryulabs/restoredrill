package check

import (
	"testing"
	"time"

	"github.com/kinryulabs/restoredrill/internal/model"
)

func TestRowsWrittenDuringALongBackup(t *testing.T) {
	c := model.Check{Newest: model.Duration(time.Hour)}
	for _, tc := range []struct {
		name          string
		snapshot, row time.Duration // before now
		want          model.Status
	}{
		{"during a long backup", 5 * time.Hour, 4 * time.Hour, model.Pass},
		{"in the future", time.Minute, -time.Hour, model.Error},
		{"long after the backup", 48 * time.Hour, 24 * time.Hour, model.Error},
	} {
		now := time.Now()
		row := []value{{text: now.Add(-tc.row).UTC().Format(time.RFC3339)}}
		if got := judge(c, now.Add(-tc.snapshot), row); got.status != tc.want {
			t.Errorf("%s: %+v", tc.name, got)
		}
	}
}
