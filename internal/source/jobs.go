package source

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/kinryulabs/undisaster/internal/model"
)

// Job is a series of snapshots of the same machine and the same folders.
type Job struct {
	Host    string
	Paths   []string // sorted
	Tags    []string // that all of its snapshots have
	AnyTags []string // that any of them has
	Newest  model.Snapshot
	Times   []time.Time // newest first
}

// Jobs lists what a restic repository holds, the job with the newest snapshot first.
// Host, Tags and Path in the source narrow it down.
func Jobs(ctx context.Context, src model.Source) ([]Job, error) {
	r, ok := src.(*restic)
	if !ok {
		return nil, errors.New("only a restic repository can hold several backups")
	}
	args, filters := r.filters()
	out, err := r.run(ctx, "snapshots", args...)
	if err != nil {
		return nil, err
	}
	var all []struct {
		listed
		Tags []string `json:"tags"`
	}
	if err := json.Unmarshal(out, &all); err != nil {
		return nil, fmt.Errorf("cannot understand restic's list of snapshots: %w", err)
	}
	var jobs []Job
	index := map[string]int{}
	for _, s := range all {
		if s.ID == "" {
			continue
		}
		paths := slices.Sorted(slices.Values(s.Paths))
		key := strings.Join(append([]string{s.Host}, paths...), "\x00")
		i, known := index[key]
		if !known {
			i = len(jobs)
			index[key] = i
			jobs = append(jobs, Job{Host: s.Host, Paths: paths, Tags: s.Tags})
		}
		j := &jobs[i]
		j.Tags = slices.DeleteFunc(slices.Clone(j.Tags), func(t string) bool { return !slices.Contains(s.Tags, t) })
		for _, t := range s.Tags {
			if !slices.Contains(j.AnyTags, t) {
				j.AnyTags = append(j.AnyTags, t)
			}
		}
		j.Times = append(j.Times, s.Time)
		if j.Newest.ID == "" || s.Time.After(j.Newest.Time) {
			j.Newest = s.Snapshot
		}
	}
	if len(jobs) == 0 {
		return nil, noSnapshot(filters)
	}
	for _, j := range jobs {
		slices.SortFunc(j.Times, func(a, b time.Time) int { return b.Compare(a) })
	}
	slices.SortStableFunc(jobs, func(a, b Job) int { return b.Newest.Time.Compare(a.Newest.Time) })
	return jobs, nil
}
