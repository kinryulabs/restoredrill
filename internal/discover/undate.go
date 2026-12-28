package discover

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	clock    = `(?:[-_.T ]*[0-2]\d[-_.:h]?[0-5]\d(?:[-_.:m]?[0-5]\d)?(?:[-_.]?\d{3,9})?(?:[ms]\b)?|[-_.T ][0-2]\d[hZ]?\b)?Z?`
	dayNames = `monday|tuesday|wednesday|thursday|friday|saturday|sunday|mon|tue|wed|thu|fri|sat|sun`
	months   = `january|february|march|april|may|june|july|august|september|october|november|december|jan|feb|mar|apr|jun|jul|aug|sep|oct|nov|dec`
)

var (
	date = regexp.MustCompile(`(?:19|20)\d\d[-_.]?[01]\d[-_.]?[0-3]\d` + clock +
		`|\b[0-3]\d[-.][0-3]\d[-.](?:19|20)\d\d` + clock + `|\b1[5-9]\d{8}\b`)
	weekday   = regexp.MustCompile(`(?i)\b(?:` + dayNames + `)\b`)
	yearMonth = regexp.MustCompile(`\b(?:19|20)\d\d[-.]?(?:0[1-9]|[1-5]\d)\b`) // or the week, as in 202652

	yearFirst = regexp.MustCompile(`^(\d{4})\D?(\d\d)\D?(\d\d)`)
	yearLast  = regexp.MustCompile(`^(\d\d)\D(\d\d)\D(\d{4})`)
	// What automysqlbackup and others write next to a date: the day of the week, the month,
	// or the number of the week.
	before     = regexp.MustCompile(`(?i)(?:^|[-.])((` + dayNames + `|` + months + `|week[-.]?\d{1,2})[-.])$`)
	after      = regexp.MustCompile(`(?i)^[-.](` + dayNames + `|` + months + `|week[-.]?\d{1,2})\b`)
	bareNumber = regexp.MustCompile(`^[-.](\d{1,2})\b`)
	digit      = regexp.MustCompile(`\d`)
)

// undated is a name with its dates taken out, as a pattern.
type undated struct {
	loose string // * for a date
	tight string // [0-9] for each of its digits, and for a name of a day or month the letters it can have
	full  bool   // there was a full date, and not only a day of the week or a month
	month bool   // there was a year with a month or week
}

// whole tells whether the name was nothing but a date.
func (u undated) whole() bool { return (u.full || u.month) && u.loose == "*" }

func undate(name string) undated { return undateAs(name, false) }

// undateAs leaves a number behind the date where it is if it is part of the name.
func undateAs(name string, isName bool) undated {
	// \b takes _ for a letter; most names of dumps do not.
	plain := strings.ReplaceAll(name, "_", "-")
	u := undated{}
	at := date.FindAllStringIndex(plain, -1)
	if u.full = len(at) > 0; !u.full {
		at = yearMonth.FindAllStringIndex(plain, -1)
		if u.month = len(at) > 0; !u.month {
			at = weekday.FindAllStringIndex(plain, -1)
		}
	}
	var loose, tight strings.Builder
	last := 0
	for _, m := range at {
		from, to := m[0], m[1]
		if u.full {
			if isName {
				to = from + beforeNumber(plain[from:to])
				m[1] = to
			}
			from, to = widen(plain, last, from, to)
		}
		between := globEscape.Replace(name[last:from])
		loose.WriteString(between + "*")
		tight.WriteString(between + words(name[from:m[0]]))
		if u.full || u.month {
			tight.WriteString(digits(name[m[0]:m[1]]))
			tight.WriteString(words(name[m[1]:to]))
		} else {
			tight.WriteString(anyDay(name[from:to]))
		}
		last = to
	}
	rest := globEscape.Replace(name[last:])
	u.loose, u.tight = loose.String()+rest, tight.String()+rest
	return u
}

func digits(s string) string { return digit.ReplaceAllString(globEscape.Replace(s), "[0-9]") }

// widen takes the names of day, month or week around the date in s[from:to] along with it.
// They have to be right for that date: a database can be called august.
func widen(s string, last, from, to int) (int, int) {
	day, ok := dayOf(s[from:to])
	if !ok {
		return from, to
	}
	for {
		m := before.FindStringSubmatchIndex(s[last:from])
		if m == nil || !fits(s[last+m[4]:last+m[5]], day) {
			break
		}
		from = last + m[2]
	}
	// Like 2026-12-28_04h00m_52: only this program puts the week there without a word.
	if m := bareNumber.FindStringSubmatchIndex(s[to:]); m != nil && strings.HasSuffix(s[from:to], "m") && fits("week"+s[to+m[2]:to+m[3]], day) {
		to += m[1]
	}
	for {
		m := after.FindStringSubmatchIndex(s[to:])
		if m == nil || !fits(s[to+m[2]:to+m[3]], day) {
			break
		}
		to += m[1]
	}
	return from, to
}

func dayOf(s string) (time.Time, bool) {
	var y, m, d int
	if g := yearFirst.FindStringSubmatch(s); g != nil {
		y, m, d = num(g[1]), num(g[2]), num(g[3])
	} else if g := yearLast.FindStringSubmatch(s); g != nil {
		y, m, d = num(g[3]), num(g[2]), num(g[1])
		if m > 12 {
			m, d = d, m
		}
	}
	t := time.Date(y, time.Month(m), d, 12, 0, 0, 0, time.UTC)
	return t, y > 0 && t.Month() == time.Month(m) && t.Day() == d
}

func num(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

func fits(word string, day time.Time) bool {
	word = strings.ToLower(word)
	if n, isWeek := strings.CutPrefix(word, "week"); isWeek {
		_, week := day.ISOWeek()
		off := num(strings.Trim(n, "-.")) - week
		return off >= -1 && off <= 1 || off >= 51 || off <= -51 // there are several ways to count
	}
	for _, name := range []string{day.Weekday().String(), day.Month().String()} {
		if name = strings.ToLower(name); word == name || word == name[:3] {
			return true
		}
	}
	return false
}

// words makes a pattern of what widen found, separators included.
func words(s string) string {
	var b strings.Builder
	for s != "" {
		n := strings.IndexAny(s, "-_.")
		switch {
		case n == 0:
			b.WriteString(s[:1])
			s = s[1:]
			continue
		case n < 0:
			n = len(s)
		}
		word := s[:n]
		s = s[n:]
		lower := strings.ToLower(word)
		switch {
		case weekday.MatchString(lower):
			b.WriteString(anyDay(word))
		case strings.HasPrefix(lower, "week"):
			b.WriteString(word[:4])
			if len(word) > 4 {
				b.WriteString("[0-9]*")
			}
		case digit.MatchString(word): // 5 and 52
			b.WriteString("[0-9]*")
		default:
			b.WriteString(anyName(word, "[jfmasond][aepuco][nbrylgptvc]", "*", 3))
		}
	}
	return b.String()
}

// anyDay is a pattern for the days of the week, written as day is.
func anyDay(day string) string {
	if len(day) > 3 {
		return anyName(day, "[mtwfs]", "*day", 0)
	}
	return anyName(day, "[mtwfs][aehoru][deintu]", "", 3)
}

// anyName writes a pattern in capitals where word has them. short is the length of a word
// to which more does not apply.
func anyName(word, pattern, more string, short int) string {
	if len(word) != short {
		pattern += more
	}
	first := strings.IndexByte(pattern, ']') + 1
	switch {
	case word == strings.ToUpper(word):
		return strings.ToUpper(pattern)
	case word[:1] == strings.ToUpper(word[:1]):
		return strings.ToUpper(pattern[:first]) + pattern[first:]
	}
	return pattern
}

var globEscape = strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`)

// seriesKey is the same for all dumps that differ only by date.
func seriesKey(p string) string {
	parts := strings.Split(p, "/")
	for i, part := range parts {
		parts[i] = undate(part).loose
	}
	return strings.Join(parts, "/")
}

// Undated returns p with a * for every date in it.
func Undated(p string) string { return unescape.Replace(seriesKey(p)) }

// Many backup programs keep some of their dumps for longer, in folders or under names
// with these words. The most frequent come first.
var rotations = []string{"last", "hourly", "daily", "weekly", "monthly", "yearly"}

var rotation = regexp.MustCompile(`(?i)\b(?:` + strings.Join(rotations, "|") + `)\b`)

// family is the same for the daily, weekly and other dumps of a database. rank tells
// which of them it is; -1 for none.
func (d *dump) family() (key string, rank int) {
	plain := strings.ReplaceAll(d.key, "_", "-")
	word := rotation.FindString(plain)
	if word == "" {
		return "", -1
	}
	key = rotation.ReplaceAllString(plain, "")
	dir, base := parent(key), key[strings.LastIndex(key, "/")+1:]
	// In monthly ones, automysqlbackup repeats the name behind the date.
	if name, rest, found := strings.Cut(base, "*"); found {
		again := strings.Trim(name, "-.")
		if again == "" {
			again = "all-databases"
		}
		base = name + "*" + strings.TrimPrefix(rest, "."+again)
	}
	return dir + "/" + base, slices.Index(rotations, strings.ToLower(word))
}
