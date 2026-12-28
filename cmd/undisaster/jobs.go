package main

import (
	"context"
	"io"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"github.com/kinryulabs/undisaster/internal/model"
)

// perDrill is the memory one more drill should find free. A container may use 2 GB.
const perDrill = 3 << 30

var freeMemory = func() int64 { // a variable for tests
	text, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(text), "\n") {
		if f := strings.Fields(line); len(f) > 1 && f[0] == "MemAvailable:" {
			kb, _ := strconv.ParseInt(f[1], 10, 64)
			return kb << 10
		}
	}
	return 0
}

// jobsFor is how many drills to run at the same time when nobody has said.
func jobsFor(cpus int, memory int64) int {
	return max(1, min(4, cpus/2, int(memory/perDrill)))
}

func defaultJobs() int { return jobsFor(runtime.NumCPU(), freeMemory()) }

// runAll runs n drills, up to jobs at a time, and calls finish with each result, never
// for two at once. A drill that could not be tested while others were running is
// repeated by itself first: the crowd may have been the reason.
func runAll(ctx context.Context, n, jobs int, run func(int) model.Result, finish func(int, model.Result)) {
	type ended struct {
		i   int
		res model.Result
	}
	done := make(chan ended)
	active, shared := map[int]bool{}, map[int]bool{}
	var again []ended
	for next := 0; ; {
		for next < n && ctx.Err() == nil && len(active) < jobs && (len(active) == 0 || freeMemory() >= perDrill) {
			i := next
			next++
			active[i] = true
			if len(active) > 1 {
				for k := range active {
					shared[k] = true
				}
			}
			go func() { done <- ended{i, run(i)} }()
		}
		if len(active) == 0 {
			break
		}
		e := <-done
		delete(active, e.i)
		if e.res.Status == model.Error && shared[e.i] && ctx.Err() == nil {
			again = append(again, e)
			continue
		}
		finish(e.i, e.res)
	}
	for _, e := range again {
		if ctx.Err() == nil {
			e.res = run(e.i)
		}
		finish(e.i, e.res)
	}
}

// lines lets several drills write to one place.
type lines struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
