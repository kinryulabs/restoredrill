package source

import (
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/kinryulabs/undisaster/internal/model"
)

func TestJobs(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	if _, err := Jobs(t.Context(), newSource(t, r.spec)); !errors.Is(err, ErrNoSnapshot) {
		t.Errorf("empty repository: %v", err)
	}
	put(t, r.data, "f", "x", 0o600, old)
	other := filepath.Join(filepath.Dir(r.data), "a")
	put(t, other, "f", "x", 0o600, old)
	day := func(n int) time.Time { return time.Date(2021, 1, n, 12, 0, 0, 0, time.UTC) }
	r.backup(day(2), "--host", "one", "--tag", "all,some")
	r.backup(day(3), "--host", "one", "--tag", "all")
	r.backup(day(1), "--host", "one", other)
	r.backup(day(4), "--host", "two")

	jobs, err := Jobs(t.Context(), newSource(t, r.spec))
	must(t, err)
	if len(jobs) != 3 || jobs[0].Host != "two" || !slices.Equal(jobs[2].Paths, []string{other, r.data}) {
		t.Fatalf("got %+v", jobs)
	}
	j := jobs[1]
	if j.Host != "one" || !slices.Equal(j.Tags, []string{"all"}) || len(j.AnyTags) != 2 ||
		!j.Newest.Time.Equal(day(3)) || len(j.Newest.ID) != 64 || len(j.Times) != 2 || !j.Times[1].Equal(day(2)) {
		t.Errorf("got %+v", j)
	}
	if _, err := Jobs(t.Context(), newSource(t, model.SourceSpec{Type: "dir", Path: r.data})); err == nil {
		t.Error("a folder has no jobs")
	}
}
