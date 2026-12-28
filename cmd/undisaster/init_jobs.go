package main

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/kinryulabs/undisaster/internal/dated"
	"github.com/kinryulabs/undisaster/internal/discover"
	"github.com/kinryulabs/undisaster/internal/model"
	"github.com/kinryulabs/undisaster/internal/source"
)

// unit is what gets drills together: a job, or several that are one whose host or path is
// another in every run.
type unit struct {
	source.Job
	members           []int // in the list of jobs
	newHost, newPaths bool
}

// units puts together the jobs that differ only by a made-up host or a date in a path.
func units(jobs []source.Job) (out []unit) {
	groups := map[string][]int{}
	var keys []string
	for i, j := range jobs {
		host, _ := source.SteadyHost(j.Host)
		parts := []string{host}
		for _, p := range j.Paths {
			parts = append(parts, dated.Strip(p))
		}
		key := strings.Join(parts, "\x00")
		if groups[key] == nil {
			keys = append(keys, key)
		}
		groups[key] = append(groups[key], i)
	}
	for _, key := range keys {
		all := groups[key]
		if len(all) == 1 || !takeTurns(jobs, all) {
			for _, i := range all {
				out = append(out, unit{Job: jobs[i], members: []int{i}})
			}
			continue
		}
		u := unit{Job: jobs[all[0]], members: all} // the newest comes first
		u.Times, u.AnyTags = nil, nil
		for _, i := range all {
			j := jobs[i]
			u.newHost = u.newHost || j.Host != u.Host
			u.newPaths = u.newPaths || !slices.Equal(j.Paths, u.Paths)
			u.Times = append(u.Times, j.Times...)
			u.AnyTags = append(u.AnyTags, j.AnyTags...)
			u.Tags = slices.DeleteFunc(slices.Clone(u.Tags), func(t string) bool { return !slices.Contains(j.Tags, t) })
		}
		slices.SortFunc(u.Times, func(a, b time.Time) int { return b.Compare(a) })
		out = append(out, u)
	}
	slices.SortStableFunc(out, func(a, b unit) int { return b.Newest.Time.Compare(a.Newest.Time) })
	return out
}

// takeTurns tells one job under changing names from several that run side by side: no name
// has a snapshot from between those of another. A drill wants the same of a tag.
func takeTurns(jobs []source.Job, all []int) bool {
	for _, i := range all {
		first, last := jobs[i].Times[len(jobs[i].Times)-1], jobs[i].Times[0]
		for _, k := range all {
			if k != i && slices.ContainsFunc(jobs[k].Times, func(t time.Time) bool { return t.After(first) && t.Before(last) }) {
				return false
			}
		}
	}
	return true
}

var digits = regexp.MustCompile(`\d+`)

// numbered tells whether jobs[i] looks like one run of a job that backs up a numbered
// folder, such as a snapshot of the file system. It could also be one of several jobs.
func numbered(jobs []source.Job, i int) bool {
	like := func(j source.Job) string {
		return j.Host + "\x00" + digits.ReplaceAllString(strings.Join(j.Paths, "\x00"), "0")
	}
	n := 0
	for _, j := range jobs {
		if len(j.Times) == 1 && like(j) == like(jobs[i]) {
			n++
		}
	}
	return n > 3 && len(jobs[i].Times) == 1
}

// pickUnit adds to spec what tells u from all other jobs in the repository.
func pickUnit(spec model.SourceSpec, jobs []source.Job, u unit) (out model.SourceSpec, sourceNotes map[string]string, notes []string) {
	if len(u.members) == 1 {
		out, sourceNotes, tellable := pickJob(spec, jobs, u.members[0])
		if !tellable {
			notes = append(notes, "Other backups in this repository cannot be told from this one by host or path. "+
				"Give its snapshots a tag (restic tag --add NAME SNAPSHOT, and --tag NAME in the backup job), and write that tag below.")
		}
		if sourceNotes == nil {
			sourceNotes = map[string]string{}
		}
		if dated.Strip(out.Path) != out.Path {
			sourceNotes["path"] = discover.CheckThis + "it has a date in it. If the next backup has another, give the job a --tag, and name that here under tags"
		}
		if numbered(jobs, u.members[0]) {
			sourceNotes["path"] = discover.CheckThis + "many snapshots have a folder like this with another number. If they are one job, put a tag or host here in place of path, add one_job: true, write * for the number in include and vars, and keep one of these drills"
		}
		if _, madeUp := source.SteadyHost(u.Host); madeUp && out.Host != "" {
			sourceNotes["host"] = discover.CheckThis + "looks made up for a container. If the next backup comes from another, give the job a fixed --host"
		}
		return out, sourceNotes, notes
	}
	what, fix := "path has another date", "a --tag"
	if u.newHost {
		what, fix = "host is another", "a fixed --host or a --tag"
		if u.newPaths {
			what, fix = "host and path are others", "a --tag"
		}
	}
	note := fmt.Sprintf("This looks like one job whose %s in every run: %d of them follow each other.", what, len(u.members))
	for _, t := range u.Tags {
		used := false
		for i, j := range jobs {
			used = used || !slices.Contains(u.members, i) && slices.Contains(j.AnyTags, t)
		}
		if !used && !strings.Contains(t, ",") {
			spec.Tags = []string{t}
			return spec, map[string]string{"tags": "all of them have it, and no other backup"}, []string{note}
		}
	}
	spec.Tags = []string{discover.FillIn}
	note += fmt.Sprintf(" Pinned to the newest, its drills would fail from tomorrow on. Give the job %s, then name it below.", fix)
	if u.newHost && !u.newPaths {
		note += " For a host, write host: NAME in place of tags."
	}
	note += " Snapshots that are there already get a tag with: restic tag --add NAME SNAPSHOT."
	return spec, map[string]string{"tags": "a tag that only this job has"}, []string{note}
}

// title names the unit for a person.
func (u unit) title() string {
	paths := slices.Clone(u.Paths[:min(len(u.Paths), 5)])
	if u.newPaths {
		for i, p := range paths {
			paths[i] = dated.Strip(p)
		}
	}
	host := "host " + u.Host
	if u.newHost {
		host = "a host with changing names (last " + u.Host + ")"
	}
	out := host + ", " + strings.Join(paths, ", ")
	if n := len(u.Paths) - 5; n > 0 {
		out += fmt.Sprintf(" and %d more", n)
	}
	return out
}
