package check

import (
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/kinryulabs/undisaster/internal/model"
)

// value is one database field, as text.
type value struct {
	text string
	null bool
	size string // files_match: the optional second column
}

func nothing(text string) bool {
	n, err := strconv.ParseFloat(text, 64)
	return err == nil && n == 0 || strings.EqualFold(text, "f") || strings.EqualFold(text, "false")
}

// judge applies min and newest to the rows of a one-value query.
func judge(c model.Check, snapshot time.Time, rows []value) verdict {
	if len(rows) > 1 {
		return unproven("The query returned more than one row, and the check needs a single value.")
	}
	if len(rows) == 0 || rows[0].null || strings.TrimSpace(rows[0].text) == "" {
		return fail("The query found nothing in the restored database.")
	}
	text := strings.TrimSpace(rows[0].text)
	v := pass("The query found data in the restored database.")
	if c.Min == nil && c.Newest == 0 && nothing(text) {
		return fail("The query returned %q, which counts as nothing found.", text)
	}
	if c.Min != nil {
		if v = judgeMin(text, *c.Min); v.status != model.Pass {
			return v
		}
	}
	if c.Newest > 0 {
		return judgeNewest(text, snapshot, c.Newest.D())
	}
	return v
}

func judgeMin(text string, least int64) verdict {
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		// Sums and averages come back as decimals.
		f, err := strconv.ParseFloat(text, 64)
		if err != nil || math.IsNaN(f) || math.Abs(f) >= math.MaxInt64 {
			return unproven("The query did not return a number that can be compared with the minimum.")
		}
		n = int64(math.Floor(f))
	}
	if n < least {
		return fail("The query returned %s; at least %s was expected.", count(n), count(least))
	}
	return pass("The query returned %s; at least %s was expected.", count(n), count(least))
}

const (
	// A time without a zone may be local time. Zones run from UTC-12 to UTC+14, so
	// read as UTC it can look up to 12 hours older than it is.
	zoneSlack = 12 * time.Hour
	// A snapshot is dated when the backup began, and a long one catches rows written
	// after that. Nothing real is later than now, give or take a clock. A time without
	// a zone may come from one ahead of UTC.
	longBackup     = 12 * time.Hour
	clockSlack     = 10 * time.Minute
	zoneAheadSlack = 24 * time.Hour
)

func judgeNewest(text string, snapshot time.Time, limit time.Duration) verdict {
	if snapshot.IsZero() {
		return unproven("The time of the backup is not known, so the age of its data cannot be judged.")
	}
	t, slack, ok := parseTime(text)
	if !ok {
		return unproven("The query did not return a time that undisaster can read.")
	}
	age := snapshot.Sub(t)
	note, ahead := "", max(clockSlack, min(longBackup, time.Since(snapshot)+clockSlack))
	if slack > 0 {
		ahead = zoneAheadSlack
		note = " (stored without a time zone, so read as UTC)"
	}
	switch {
	case age < -ahead:
		return unproven("The newest entry is dated %s after the backup%s, so it cannot show how recent the data is.", span(-age), note)
	case age <= limit && age < 0:
		return pass("The newest entry is dated %s after the backup began%s.", span(-age), note)
	case age <= limit:
		return pass("The newest entry is from %s before the backup%s.", span(age), note)
	case age <= limit+slack:
		return unproven("The newest entry seems to be from %s before the backup, over the limit of %s, but it has no time zone, so it may be newer than it looks. Make the query return UTC with a zone, or raise the limit.", span(age), span(limit))
	}
	return fail("The newest entry is from %s before the backup; the limit is %s%s.", span(age), span(limit), note)
}

var zoned, zoneless []string

func init() {
	for _, day := range []string{"2006-01-02T", "2006-01-02 "} {
		for _, clock := range []string{"15:04:05", "15:04"} {
			zoneless = append(zoneless, day+clock)
			for _, zone := range []string{"Z07:00", "Z0700", "Z07"} {
				zoned = append(zoned, day+clock+zone, day+clock+" "+zone)
			}
		}
	}
	zoned = append(zoned, "2006-01-02 15:04:05 -0700 MST", time.RFC1123Z)
}

// parseTime reads a time as databases print it. slack is how much later than t the
// real moment may be, because the text does not say.
func parseTime(s string) (t time.Time, slack time.Duration, ok bool) {
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		if len(s) == 14 { // 20060102150405, as MediaWiki and MySQL write it
			if t, err := time.Parse("20060102150405", s); err == nil && t.Year() >= 1970 && t.Year() < 2200 {
				return t, zoneSlack, true
			}
		}
		// Seconds, milli-, micro- or nanoseconds since 1970, told apart by size.
		for f >= 1e11 && !math.IsInf(f, 0) {
			f /= 1000
		}
		// Small numbers are counts or years, not times; 0 is how many apps say "never".
		if f != 0 && !(f >= 1e8 && f < 1e11) {
			return t, 0, false
		}
		return time.UnixMilli(int64(f * 1000)), 0, true
	}
	if i := strings.Index(s, " m="); i > 0 { // Go's time.String
		s = s[:i]
	}
	for _, name := range []string{" UTC", " GMT"} {
		if cut, found := strings.CutSuffix(s, name); found && !strings.ContainsAny(cut, "+Z") && strings.Count(cut, "-") == 2 {
			s = cut + "Z"
		}
	}
	for _, l := range zoned {
		if t, err := time.Parse(l, s); err == nil {
			return t, 0, true
		}
	}
	for _, l := range zoneless {
		if t, err := time.Parse(l, s); err == nil {
			return t, zoneSlack, true
		}
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return t, zoneSlack + 24*time.Hour, true
	}
	return t, 0, false
}
