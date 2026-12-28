package discover

import (
	"time"

	"github.com/kinryulabs/undisaster/internal/dated"
	"github.com/kinryulabs/undisaster/internal/source"
)

// A copy made without keeping the files' times gives all of them its own. So the dates in
// the names of a series tell which dump is the newest, if every one of them has a full one.
// The drill looks for it in the same way, with all names at hand; here they pass by.

// written are the ways to write a date. Next to one of these, package dated can read a
// name only in that way.
var written = [...]string{"2026-04-28", "28-04-2026", "04-28-2026", "1777777777"}

const dayFirst, monthFirst = 1, 2

// latest finds the newest of the files it is given.
type latest struct {
	some   bool
	byTime source.Entry
	byName [len(written)]source.Entry
	named  [len(written)]time.Time
	not    [len(written)]bool // there was a name without a date like this
}

func (l *latest) add(e source.Entry) {
	if !l.some || later(e, l.byTime) {
		l.byTime = e
	}
	for i, like := range written {
		if l.not[i] {
			continue
		}
		at, _ := dated.Times([]string{e.Path, like})
		if at == nil {
			l.not[i] = true
			continue
		}
		if t := at[0]; !l.some || t.After(l.named[i]) || t.Equal(l.named[i]) && later(e, l.byName[i]) {
			l.byName[i], l.named[i] = e, t
		}
	}
	l.some = true
}

// newest also returns the date in its name, or zero if the names did not decide.
func (l *latest) newest() (source.Entry, time.Time) {
	either := !l.not[dayFirst] && !l.not[monthFirst] // 06-09-2026 can be in June or in September
	for i := range written {
		if !l.not[i] && !(either && (i == dayFirst || i == monthFirst)) {
			if i == len(written)-1 { // seconds, or another number: not to be judged by
				return l.byName[i], time.Time{}
			}
			return l.byName[i], l.named[i]
		}
	}
	return l.byTime, time.Time{}
}

// looksNew tells whether the newest dump is much older by its name than by its file time.
func (d *dump) looksNew() bool {
	return !d.named.IsZero() && d.newest.ModTime.Sub(dated.Latest(d.named)) > 24*time.Hour
}

// made is when the newest dump was made.
func (d *dump) made() time.Time {
	if d.looksNew() {
		return d.named
	}
	return d.newest.ModTime
}

// old warns of a dump that the drill will refuse, or whose name and file disagree.
func (p *proposer) old(d *Drill, x *dump) {
	const day, limit = "2 Jan 2006", 48 * time.Hour // the default of dump_age
	why, age := "", p.at.Sub(x.made())
	fails := age >= limit
	switch {
	case x.looksNew():
		why = "A copy that does not keep the files' times makes old dumps look new. Has the job that writes them stopped?"
		fails = p.at.Sub(dated.Latest(x.named)) > limit
	case !x.named.IsZero() && !x.newest.ModTime.IsZero() && x.named.Sub(x.newest.ModTime) > 60*time.Hour:
		why = "Is the date in its name right?"
	}
	if why != "" {
		d.note(CheckThis+"by its name, the newest dump, %s, is from %s, but by its file time from %s. %s", p.show(x.newest.Path), x.named.Format(day), x.newest.ModTime.Format(day), why)
	}
	if fails {
		d.note("The newest dump is %d days older than the backup, so this drill will not pass (dump_age). Does the job that writes the dump still run?", int(age.Hours()/24))
	}
}
