package report

import (
	"strings"
	"testing"
	"time"

	"github.com/kinryulabs/undisaster/internal/model"
)

func TestMetrics(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	good := &model.Result{Status: model.Pass, Started: now.Add(-time.Hour), RestoreSeconds: 1.5, RestoredBytes: 2_500_000_000}
	bad := &model.Result{Status: model.Fail, Started: now}
	var b strings.Builder
	err := Metrics(&b, []State{
		{Drill: model.Drill{Name: "good"}, Last: good, LastPass: good},
		{Drill: model.Drill{Name: "bad"}, Last: bad, LastPass: good},
		{Drill: model.Drill{Name: "new"}, Overdue: true},
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		`undisaster_proven{drill="good"} 1`, `undisaster_proven{drill="bad"} 0`, `undisaster_proven{drill="new"} 0`,
		`undisaster_failed{drill="bad"} 1`, `undisaster_failed{drill="new"} 0`,
		`undisaster_last_pass_timestamp_seconds{drill="bad"} 1.7999964e+09`,
		`undisaster_restored_bytes{drill="good"} 2.5e+09`,
	} {
		if !strings.Contains(b.String(), line+"\n") {
			t.Errorf("lacks %s", line)
		}
	}
	if strings.Contains(b.String(), `last_run_timestamp_seconds{drill="new"}`) {
		t.Error("a drill that never ran has a last run")
	}
}
