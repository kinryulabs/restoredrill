package report

import (
	_ "embed"
	"html/template"
	"io"
	"slices"
	"time"

	"github.com/kinryulabs/restoredrill/internal/model"
)

//go:embed report.html
var page string

var pageTemplate = template.Must(template.New("report").Funcs(template.FuncMap{
	"clean":   clean,
	"seconds": seconds,
	"bytes":   bytesText,
	"iso":     func(t time.Time) string { return t.UTC().Format(time.RFC3339) },
	"mark": func(class string) string {
		switch class {
		case "yes", "pass":
			return "✓"
		case "no", "fail":
			return "✕"
		}
		return "?"
	},
	"word": func(s model.Status) string {
		switch s {
		case model.Pass:
			return "Passed"
		case model.Fail:
			return "Failed"
		}
		return "Not tested"
	},
}).Parse(page))

const recentDrills = 10

type htmlDrill struct {
	State
	Answer answer
	Proven string
	Recent []htmlRun // newest first
	Older  int
}

type htmlRun struct {
	model.Result
	Current bool
}

// HTML writes one self-contained page: no scripts, nothing fetched.
func HTML(w io.Writer, states []State, now time.Time) error {
	data := struct {
		Headline string
		Now      time.Time
		Drills   []htmlDrill
		Stamp    func(time.Time) string
		Ago      func(time.Time) string
	}{
		Headline: headline(states), Now: now,
		Stamp: func(t time.Time) string { return stamp(t, now.Location()) },
		Ago:   func(t time.Time) string { return ago(t, now) },
	}
	for _, s := range states {
		d := htmlDrill{State: s, Answer: answerFor(s), Proven: proven(s, now)}
		d.Older = max(len(s.History)-recentDrills, 0)
		for _, r := range slices.Backward(s.History[d.Older:]) {
			d.Recent = append(d.Recent, htmlRun{r, current(s.Drill, r)})
		}
		data.Drills = append(data.Drills, d)
	}
	return pageTemplate.Execute(w, data)
}
