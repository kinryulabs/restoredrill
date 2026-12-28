package drill

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kinryulabs/undisaster/internal/model"
)

type countingSource struct {
	*fakeSource
	restores atomic.Int32
	failures int32
}

func (c *countingSource) Restore(ctx context.Context, s model.Snapshot, dest string) error {
	if c.restores.Add(1) <= c.failures {
		return errors.New("the network went away")
	}
	return c.fakeSource.Restore(ctx, s, dest)
}

func runTogether(t *testing.T, src model.Source, drills []model.Drill) []model.Result {
	t.Helper()
	work := t.TempDir()
	shared, budget := NewShared(drills), &Budget{}
	out := make([]model.Result, len(drills))
	var wg sync.WaitGroup
	for i, d := range drills {
		wg.Go(func() {
			r := &Runner{Source: src, WorkDir: work, Shared: shared, Budget: budget, Engine: &fakeEngine{}}
			out[i] = r.Run(context.Background(), d)
		})
	}
	wg.Wait()
	assertEmpty(t, work)
	if len(budget.held) > 0 {
		t.Errorf("space is still held: %v", budget.held)
	}
	return out
}

func TestSharedRestore(t *testing.T) {
	a, b, c := filesDrill(), filesDrill(), filesDrill()
	b.Name, c.Name = "b", "c"
	src := &countingSource{fakeSource: good()}
	for _, r := range runTogether(t, src, []model.Drill{a, b, c}) {
		if r.Status != model.Pass || r.RestoredBytes == 0 {
			t.Errorf("%+v", r)
		}
	}
	if n := src.restores.Load(); n != 1 {
		t.Errorf("restored %d times", n)
	}
}

func TestSharedRestoreTriesAgain(t *testing.T) {
	src := &countingSource{fakeSource: good(), failures: 1}
	bad := 0
	for _, r := range runTogether(t, src, []model.Drill{filesDrill(), filesDrill(), filesDrill()}) {
		if r.Status == model.Error && strings.Contains(r.Summary, "network") {
			bad++
		} else if r.Status != model.Pass {
			t.Errorf("%+v", r)
		}
	}
	if n := src.restores.Load(); bad != 1 || n != 2 {
		t.Errorf("%d errors, %d restores", bad, n)
	}
}

// An app that gets the files may change them, so it needs its own.
func TestAppsDoNotShare(t *testing.T) {
	d := filesDrill()
	app := filesDrill()
	app.Loaded = &model.Recipe{Checks: d.Loaded.Checks, Services: []model.Service{{Name: "app", Mounts: []model.Mount{{From: ".", To: "/data"}}}}}
	if _, ok := sharedKey(app); ok {
		t.Error("an app with mounts would share")
	}
	other := filesDrill()
	other.Source.OlderThan = model.Duration(time.Hour)
	if s := NewShared([]model.Drill{d, app, other}); len(s.left) > 0 {
		t.Errorf("%v", s.left)
	}
}

// With --for, some drills that would share never start.
func TestSharedRestoreIsRemovedEarly(t *testing.T) {
	work, src := t.TempDir(), &countingSource{fakeSource: good()}
	drills := []model.Drill{filesDrill(), filesDrill(), filesDrill()}
	shared := NewShared(drills)
	r := &Runner{Source: src, WorkDir: work, Shared: shared, Engine: &fakeEngine{}}
	if res := r.Run(context.Background(), drills[0]); res.Status != model.Pass {
		t.Fatalf("%+v", res)
	}
	if !Leftovers(work) {
		t.Fatal("nothing was kept for the others")
	}
	if err := shared.Close(context.Background(), work, nil); err != nil {
		t.Fatal(err)
	}
	assertEmpty(t, work)
}
