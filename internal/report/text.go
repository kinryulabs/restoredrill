package report

import (
	"bufio"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/kinryulabs/undisaster/internal/model"
)

// clean makes control characters, line breaks and invisible direction marks visible,
// because names can come from a backup and end up on a terminal.
func clean(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && n == 1:
			fmt.Fprintf(&b, `\x%02x`, s[i])
		case unicode.IsPrint(r):
			b.WriteRune(r)
		default:
			b.WriteString(strings.Trim(strconv.QuoteRune(r), "'"))
		}
		i += n
	}
	return b.String()
}

var colors = map[model.Status]string{model.Pass: "32", model.Fail: "31", model.Error: "33"}

func paint(s string, st model.Status, color bool) string {
	if !color || colors[st] == "" {
		return s
	}
	return "\x1b[1;" + colors[st] + "m" + s + "\x1b[0m"
}

// Text prints one finished drill.
func Text(w io.Writer, r model.Result, color bool) {
	b := bufio.NewWriter(w)
	defer b.Flush()
	word := fmt.Sprintf("%-5s", strings.ToUpper(clean(string(r.Status))))
	fmt.Fprintf(b, "%s  %s\n", paint(word, r.Status, color), clean(r.Summary))
	var facts []string
	if !r.Snapshot.Time.IsZero() {
		facts = append(facts, "backup from "+stamp(r.Snapshot.Time, r.Started.Location()))
	}
	if r.RestoreSeconds > 0 {
		facts = append(facts, "restore took "+seconds(r.RestoreSeconds))
	}
	if r.RestoredBytes > 0 {
		facts = append(facts, bytesText(r.RestoredBytes))
	}
	if r.UnopenedFiles > 0 {
		facts = append(facts, fmt.Sprintf("%d more files (%s) only looked up", r.UnopenedFiles, bytesText(r.UnopenedBytes)))
	}
	if len(facts) > 0 {
		fmt.Fprintf(b, "       %s\n", strings.Join(facts, ", "))
	}
	for _, c := range r.Checks {
		word := fmt.Sprintf("%-5s", clean(string(c.Status)))
		fmt.Fprintf(b, "  %s  %s\n", paint(word, c.Status, color), clean(c.Name))
		if c.Detail != "" {
			fmt.Fprintf(b, "         %s\n", clean(c.Detail))
		}
	}
}

// StatusText prints where every drill stands.
func StatusText(w io.Writer, states []State, now time.Time) {
	b := bufio.NewWriter(w)
	defer b.Flush()
	fmt.Fprintln(b, headline(states))
	for _, s := range states {
		a := answerFor(s)
		fmt.Fprintf(b, "\n%s: %s\n  %s\n", clean(s.Drill.Name), a.Word, clean(a.Why))
		fmt.Fprintf(b, "  Last proven: %s\n", proven(s, now))
		if s.LastPass != nil && s.LastPass.RestoreSeconds > 0 {
			fmt.Fprintf(b, "  Restore took: %s\n", seconds(s.LastPass.RestoreSeconds))
		}
		if t := s.Trend(); t != "" {
			fmt.Fprintf(b, "  Over time: %s\n", t)
		}
		if s.Changed && len(s.History) > 0 {
			r := s.History[len(s.History)-1]
			fmt.Fprintf(b, "  Last drill: %s, %s (%s), with earlier settings\n", r.Status, stamp(r.Started, now.Location()), ago(r.Started, now))
		} else if s.Last != nil && s.Last != s.LastPass {
			fmt.Fprintf(b, "  Last drill: %s, %s (%s)\n", s.Last.Status, stamp(s.Last.Started, now.Location()), ago(s.Last.Started, now))
		}
	}
}

// answer is the reply to "would my app come back?".
type answer struct {
	Word  string
	Class string // CSS class, and the mark drawn next to the word
	Why   string
}

func answerFor(s State) answer {
	every := "recently"
	if s.Drill.Every > 0 {
		every = "in the last " + span(s.Drill.Every.D())
	}
	switch {
	case s.Problem != "":
		return answer{"Not known", "unsure", s.Problem}
	case s.Last == nil && s.Changed:
		return answer{"Not known", "unsure", "The settings of this drill changed since the last drill, so earlier results no longer prove anything."}
	case s.Last == nil:
		return answer{"Not known", "unsure", "No drill has run yet, so nothing is proven."}
	case s.Last.Status == model.Fail:
		return answer{"No", "no", orElse(s.Last.Summary, "The last drill found a problem with the backup.")}
	case s.Last.Status == model.Error:
		return answer{"Not known", "unsure", orElse(s.Last.Summary, "The last drill could not be carried out.")}
	case s.LastPass == nil:
		return answer{"Not known", "unsure", "The last drill passed but is dated in the future, so a clock was wrong and it does not count as proof."}
	case s.Overdue:
		return answer{"Not proven lately", "unsure", "It came back in the last drill, but no drill has passed " + every + "."}
	}
	return answer{"Yes", "yes", orElse(s.Last.Summary, "It came back in the last drill.")}
}

func headline(states []State) string {
	yes := 0
	for _, s := range states {
		if answerFor(s).Class == "yes" {
			yes++
		}
	}
	switch {
	case len(states) == 0:
		return "No drills are set up yet."
	case len(states) == 1 && yes == 1:
		return "Your app would come back."
	case len(states) == 1:
		return "It is not proven that your app would come back."
	case yes == len(states):
		return fmt.Sprintf("All %d apps would come back.", yes)
	case yes == 0:
		return fmt.Sprintf("None of your %d apps is proven to come back.", len(states))
	}
	return fmt.Sprintf("%d of %d apps would come back.", yes, len(states))
}

func proven(s State, now time.Time) string {
	if s.LastPass == nil {
		for _, r := range s.History {
			if r.Status != model.Pass {
				continue
			}
			if current(s.Drill, r) {
				return "never with a correct clock"
			}
			return "never with the present settings"
		}
		return "never"
	}
	t := s.LastPass.Started
	out := stamp(t, now.Location()) + " (" + ago(t, now) + ")"
	if s.Overdue {
		out += ", overdue"
	}
	return out
}

func orElse(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func stamp(t time.Time, loc *time.Location) string { return t.In(loc).Format("2 Jan 2006, 15:04 MST") }

func ago(t, now time.Time) string {
	d := now.Sub(t)
	switch {
	case d < -time.Minute:
		return "in the future; check the clock"
	case d < time.Minute:
		return "just now"
	}
	return span(d) + " ago"
}

func span(d time.Duration) string {
	n, unit := int64(d/(24*time.Hour)), "day"
	if d < time.Hour {
		n, unit = int64(d/time.Minute), "minute"
	} else if d < 48*time.Hour {
		n, unit = int64(d/time.Hour), "hour"
	}
	if n != 1 {
		unit += "s"
	}
	return fmt.Sprintf("%d %s", n, unit)
}

func seconds(s float64) string {
	d := time.Duration(s * float64(time.Second))
	switch {
	case d < 10*time.Second:
		return fmt.Sprintf("%.1f s", d.Seconds())
	case d < time.Minute:
		return fmt.Sprintf("%d s", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%d min %d s", int(d.Minutes()), int(d.Seconds())%60)
	}
	return fmt.Sprintf("%d h %d min", int(d.Hours()), int(d.Minutes())%60)
}

func bytesText(n int64) string {
	if n < 1000 {
		return fmt.Sprintf("%d bytes", n)
	}
	v, unit := float64(n), ""
	for _, u := range []string{"KB", "MB", "GB", "TB"} {
		if v < 1000 {
			break
		}
		v, unit = v/1000, u
	}
	return fmt.Sprintf("%.1f %s", v, unit)
}
