// Package dated reads dates in file names. A copy made by scp -r or sftp gives every file
// the time of the copy, so that an old dump can look like the newest.
package dated

import (
	"regexp"
	"strconv"
	"time"
)

var (
	yearFirst = regexp.MustCompile(`(20\d\d)([-_.]?)(\d\d)([-_.]?)(\d\d)(?:[-_.T ]*([0-2]\d)[-_.:h]?([0-5]\d)(?:[-_.:m]?([0-5]\d))?)?`)
	yearLast  = regexp.MustCompile(`(\d\d)([-_.])(\d\d)([-_.])(20\d\d)(?:[-_.T ]*([0-2]\d)[-_.:h]?([0-5]\d)(?:[-_.:m]?([0-5]\d))?)?`)
	epoch     = regexp.MustCompile(`1[5-9]\d{8}(?:\d{3})?`)
)

// Times returns when each name says it was made, to the second if it does, and otherwise
// to the day. It returns nil unless every name has a date and all are written alike.
func Times(names []string) []time.Time {
	for _, read := range []func(string) (time.Time, bool){
		func(s string) (time.Time, bool) { return last(yearFirst, s, 1, 3, 5) },
		// The day comes first in most of the world, and second in the United States. It is
		// only clear if one of the names has a day after the 12th.
		func(s string) (time.Time, bool) { return last(yearLast, s, 5, 3, 1) },
		func(s string) (time.Time, bool) { return last(yearLast, s, 5, 1, 3) },
		seconds,
	} {
		if out := all(names, read); out != nil {
			if both := all(names, func(s string) (time.Time, bool) { return last(yearLast, s, 5, 1, 3) }); both != nil &&
				all(names, func(s string) (time.Time, bool) { return last(yearLast, s, 5, 3, 1) }) != nil {
				return nil
			}
			return out
		}
	}
	return nil
}

func all(names []string, read func(string) (time.Time, bool)) []time.Time {
	out := make([]time.Time, 0, len(names))
	for _, n := range names {
		t, ok := read(n)
		if !ok {
			return nil
		}
		out = append(out, t)
	}
	return out
}

// last reads the last date in s. The numbers say which group is the year, month and day.
func last(re *regexp.Regexp, s string, year, month, day int) (t time.Time, ok bool) {
	for _, m := range re.FindAllStringSubmatchIndex(s, -1) {
		group := func(i int) string {
			if m[2*i] < 0 {
				return ""
			}
			return s[m[2*i]:m[2*i+1]]
		}
		dateEnd := m[2*5+1]
		if inNumber(s, m[0], dateEnd) && (m[2*6] < 0 || inNumber(s, m[0], m[1])) || group(2) != group(4) {
			continue
		}
		y, mo, d := number(group(year)), number(group(month)), number(group(day))
		h, mi, sec := number(group(6)), number(group(7)), number(group(8))
		if m[2*6] >= 0 && inNumber(s, m[0], m[1]) || h > 23 { // no clock, but some other number
			h, mi, sec = 0, 0, 0
		}
		at := time.Date(y, time.Month(mo), d, h, mi, sec, 0, time.UTC)
		if at.Month() == time.Month(mo) && at.Day() == d {
			t, ok = at, true
		}
	}
	return t, ok
}

func seconds(s string) (t time.Time, ok bool) {
	for _, m := range epoch.FindAllStringIndex(s, -1) {
		if !inNumber(s, m[0], m[1]) {
			t, ok = time.Unix(int64(number(s[m[0]:m[0]+10])), 0).UTC(), true
		}
	}
	return t, ok
}

// inNumber tells whether s[from:to] is a part of a longer number.
func inNumber(s string, from, to int) bool {
	digit := func(i int) bool { return i >= 0 && i < len(s) && s[i] >= '0' && s[i] <= '9' }
	return digit(from-1) || digit(to)
}

func number(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

// Latest is the latest moment that a date in a name can mean: the end of that day, in the
// time zone that is furthest behind.
func Latest(t time.Time) time.Time {
	return t.Truncate(24 * time.Hour).Add(36 * time.Hour)
}
