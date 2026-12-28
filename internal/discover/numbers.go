package discover

import (
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kinryulabs/undisaster/internal/source"
)

// A number behind a date can be a time, or the name of a database: 2026-12-28_1001. Only
// all files of a series together tell, so it is first taken for a time, and untangle has
// a second look.

// reading is how the numbers in the names of a series are read.
type reading int

const (
	asTime reading = iota
	asName         // the number behind the date is part of the name
	asSlot         // without a date, the number is an hour or day whose dump is overwritten
)

const (
	maxSamples = 2_000 // of one series
	allSamples = 200_000
)

var (
	timeParts = regexp.MustCompile(`^(?:\d{4}[-.]?\d\d[-.]?\d\d|\d\d[-.]\d\d[-.]\d{4})([-.T ]*)([0-2]\d)(?:[-.:h]?([0-5]\d)(?:[-.:m]?([0-5]\d))?([-.]?\d{3,9})?)?[hmsZ]?$`)
	slotParts = regexp.MustCompile(`(?i)^(|.*[-_.])([0-3]\d)(h?\.(?:sql|psql|dump|pgdump|archive|backup)(?:\.(?:gz|bz2|xz|zst))?)$`)
)

// stamp is what a name says behind its first date.
type stamp struct {
	day      string
	time     time.Duration // of the day
	number   string        // the fraction, or else the time
	fraction bool
}

func stampOf(name string) (st stamp, ok bool) {
	plain := strings.ReplaceAll(name, "_", "-")
	m := date.FindString(plain)
	day, ok := dayOf(m)
	if !ok {
		return st, false
	}
	st.day = day.Format(time.DateOnly)
	g := timeParts.FindStringSubmatch(m)
	if g == nil {
		return st, true
	}
	st.time = time.Duration(num(g[2]))*time.Hour + time.Duration(num(g[3]))*time.Minute + time.Duration(num(g[4]))*time.Second
	if st.fraction = g[5] != ""; st.fraction {
		st.number = strings.Trim(g[5], "-.")
	} else {
		st.number = g[2] + g[3] + g[4]
	}
	return st, true
}

// beforeNumber is the length of the date in m, a match of date, without the number.
func beforeNumber(m string) int {
	g := timeParts.FindStringSubmatchIndex(m)
	switch {
	case g == nil:
		return len(m)
	case g[10] >= 0:
		return g[10]
	}
	return g[2]
}

// undateSlot is undate for a name like shop-06.sql.
func undateSlot(name string) (undated, bool) {
	g := slotParts.FindStringSubmatch(name)
	if u := undate(name); g == nil || u.full || u.month || strings.Contains(u.loose, "*") {
		return undated{}, false
	}
	front, rest := globEscape.Replace(g[1]), globEscape.Replace(g[3])
	return undated{loose: front + "*" + rest, tight: front + "[0-9][0-9]" + rest}, true
}

func (d *dump) undate(name string) undated {
	switch d.reading {
	case asName:
		return undateAs(name, true)
	case asSlot:
		if u, ok := undateSlot(name); ok {
			return u
		}
	}
	return undate(name)
}

func keyAsName(p string) string {
	return strings.TrimPrefix(seriesKey(parent(p))+"/"+undateAs(path.Base(p), true).loose, "/")
}

func keyAsSlot(p string) (string, bool) {
	u, ok := undateSlot(path.Base(p))
	return strings.TrimPrefix(seriesKey(parent(p))+"/"+u.loose, "/"), ok
}

// key is the series that p belongs to, once untangle has been there.
func (s *Scan) key(p string) string {
	key := seriesKey(p)
	if s.readings[key] == asName {
		return keyAsName(p)
	}
	if slot, ok := keyAsSlot(p); ok && s.readings[slot] == asSlot {
		return slot
	}
	return key
}

func (s *Scan) untangle() {
	if s.untangled {
		return
	}
	s.untangled = true
	for _, d := range s.sorted() {
		names, unclear := d.numbersAreNames()
		d.unclear = unclear
		if !names {
			if !unclear {
				d.samples = nil
			}
			continue
		}
		s.readings[d.key] = asName
		delete(s.dumps, d.key)
		for _, e := range d.samples {
			if n := s.group(keyAsName(e.Path), e); n != nil {
				n.reading = asName
				n.samples = nil
			}
		}
	}
	s.findSlots()
}

// byNumber lists patterns for the case that the number is a name.
func (d *dump) byNumber() (out []string) {
	const most = 3
	for _, e := range d.samples {
		one := *d
		one.reading, one.newest = asName, e
		if p := one.places()[0].path(); !slices.Contains(out, p) {
			if out = append(out, p); len(out) > most {
				return append(out[:most], "so on")
			}
		}
	}
	return out
}

// numbersAreNames looks at files of the same day. unclear says that both readings fit.
func (d *dump) numbersAreNames() (names, unclear bool) {
	type file struct {
		stamp
		made time.Time
	}
	days := map[string][]file{}
	onDays := map[string]map[string]bool{} // number to days
	fractions, all := 0, 0
	for _, e := range d.samples {
		st, ok := stampOf(path.Base(e.Path))
		if !ok || st.number == "" {
			continue
		}
		all++
		if st.fraction {
			fractions++
		}
		days[st.day] = append(days[st.day], file{st, e.ModTime})
		if onDays[st.number] == nil {
			onDays[st.number] = map[string]bool{}
		}
		onDays[st.number][st.day] = true
	}
	if len(onDays) < 2 {
		return false, false
	}
	again := 0
	for _, on := range onDays {
		if len(on) > 1 {
			again++
		}
	}
	const most = 50 // more are hardly names
	clear := !d.lost && again > 1 && len(onDays) <= most
	if fractions == all {
		for _, files := range days {
			for i, f := range files {
				// Two of the same second.
				if slices.ContainsFunc(files[:i], func(g file) bool { return g.time == f.time && g.number != f.number }) {
					unclear = !clear
				}
			}
		}
		return clear, unclear
	}
	follows, not, together := 0, 0, 0
	for _, files := range days {
		slices.SortFunc(files, func(a, b file) int { return int(a.time - b.time) })
		for i := 1; i < len(files); i++ {
			apart, made := files[i].time-files[i-1].time, files[i].made.Sub(files[i-1].made)
			switch {
			case files[i].number == files[i-1].number:
			case apart >= 5*time.Minute && (made-apart).Abs() <= max(apart/4, 2*time.Minute):
				follows++
			default:
				not++
				if apart < 5*time.Minute || made.Abs() < apart/2 {
					together++
				}
			}
		}
	}
	// A copy that does not keep the time of its files gives all of them its own.
	kept := false
	var first *file
	for _, files := range days {
		for i := range files {
			if first == nil {
				first = &files[i]
			}
			kept = kept || files[i].day != first.day && files[i].made.Sub(first.made).Abs() > 12*time.Hour
		}
	}
	switch {
	case not*4 <= follows: // now and then one is late
		return false, false
	case clear && follows == 0 && together == not && kept:
		return true, false
	}
	return false, true
}

// findSlots puts together dumps with a number in their names that is the hour or day at
// which they were made. Those that only look like it are named.
func (s *Scan) findSlots() {
	groups := map[string][]*dump{}
	var keys []string
	for _, d := range s.sorted() {
		if key, ok := keyAsSlot(d.newest.Path); ok && d.count == 1 {
			if groups[key] == nil {
				keys = append(keys, key)
			}
			groups[key] = append(groups[key], d)
		}
	}
	for _, key := range keys {
		all := groups[key]
		if len(all) < 3 {
			continue
		}
		if !areSlots(all) {
			s.slotLike = append(s.slotLike, all)
			continue
		}
		s.readings[key] = asSlot
		for _, d := range all {
			delete(s.dumps, d.key)
		}
		for _, d := range all {
			if n := s.group(key, d.newest); n != nil {
				n.reading = asSlot
			}
		}
	}
}

func areSlots(all []*dump) bool {
	var numbers []int
	var made []time.Time
	for _, d := range all {
		n, _ := strconv.Atoi(slotParts.FindStringSubmatch(path.Base(d.newest.Path))[2])
		numbers, made = append(numbers, n), append(made, d.newest.ModTime)
	}
	most, least := slices.Max(numbers), slices.Min(numbers)
	if most > 31 {
		return false
	}
	if least == 0 && most == 23 && len(numbers) == 24 || least == 1 && len(numbers) == most && most >= 28 {
		return true
	}
	// The hour, in any time zone, or the day.
	if most-least >= 2 && most < 24 {
		first, low, high := 0.0, 0.0, 0.0
		for i, at := range made {
			off := float64(at.UTC().Hour()-numbers[i]) + float64(at.Minute())/60
			if i == 0 {
				first = off
			}
			for off -= first; off < -12; {
				off += 24
			}
			for off >= 12 {
				off -= 24
			}
			low, high = min(low, off), max(high, off)
		}
		if high-low <= 0.75 {
			return true
		}
	}
	for _, zone := range []time.Duration{0, 14 * time.Hour, -12 * time.Hour} {
		fits := true
		for i, at := range made {
			fits = fits && at.UTC().Add(zone).Day() == numbers[i]
		}
		if fits {
			return true
		}
	}
	return false
}

// sample keeps a file of a series for untangle.
func (s *Scan) sample(d *dump, e source.Entry) {
	if len(d.samples) >= maxSamples || s.sampled >= allSamples {
		d.lost = true
		return
	}
	s.sampled++
	d.samples = append(d.samples, e)
}
