package main

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kinryulabs/undisaster/internal/model"
)

func TestRunAll(t *testing.T) {
	defer func(f func() int64) { freeMemory = f }(freeMemory)
	freeMemory = func() int64 { return 1 << 40 }

	var now, most atomic.Int32
	tries := make([]atomic.Int32, 6)
	run := func(i int) model.Result {
		n := now.Add(1)
		defer now.Add(-1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
		time.Sleep(20 * time.Millisecond)
		switch try := tries[i].Add(1); {
		case i == 2 && try == 1: // the crowd was the reason
			return model.Result{Status: model.Error}
		case i == 3:
			return model.Result{Status: model.Error}
		case i == 4:
			return model.Result{Status: model.Fail}
		}
		return model.Result{Status: model.Pass}
	}
	got := make([]model.Status, 6)
	runAll(context.Background(), 6, 3, run, func(i int, r model.Result) { got[i] = r.Status })
	want := []model.Status{model.Pass, model.Pass, model.Pass, model.Error, model.Fail, model.Pass}
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if most.Load() != 3 {
		t.Errorf("%d at a time, want 3", most.Load())
	}
	if tries[4].Load() != 1 || tries[3].Load() != 2 {
		t.Error("only what could not be tested is repeated, and once")
	}

	// Short of memory: one after another, whatever was asked for.
	freeMemory = func() int64 { return 1 << 30 }
	most.Store(0)
	runAll(context.Background(), 6, 3, run, func(int, model.Result) {})
	if most.Load() != 1 {
		t.Errorf("%d at a time with little memory, want 1", most.Load())
	}
}

func TestRunAllStops(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	finished := 0
	runAll(ctx, 5, 1, func(int) model.Result { stop(); return model.Result{Status: model.Error} }, func(int, model.Result) { finished++ })
	if finished != 1 {
		t.Errorf("%d drills reported after a stop, want the one that ran", finished)
	}
}

func TestJobsFor(t *testing.T) {
	for _, c := range []struct {
		cpus int
		gb   int64
		want int
	}{{1, 64, 1}, {4, 64, 2}, {32, 64, 4}, {32, 7, 2}, {32, 0, 1}} {
		if got := jobsFor(c.cpus, c.gb<<30); got != c.want {
			t.Errorf("%d processors, %d GB: %d, want %d", c.cpus, c.gb, got, c.want)
		}
	}
}
