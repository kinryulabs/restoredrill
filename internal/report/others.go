package report

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/kinryulabs/undisaster/internal/model"
)

// Row is one drill in "status --json", which other machines read back with Others.
type Row struct {
	Drill    string        `json:"drill"`
	Overdue  bool          `json:"overdue"`
	Last     *model.Result `json:"last"`
	LastPass *time.Time    `json:"last_pass"`
	Every    float64       `json:"every_seconds"`
	Changed  bool          `json:"settings_changed"`
}

// Rows prepares states for JSON.
func Rows(states []State) []Row {
	rows := []Row{}
	for _, s := range states {
		r := Row{Drill: s.Drill.Name, Overdue: s.Overdue, Last: s.Last, Every: s.Drill.Every.D().Seconds(), Changed: s.Changed}
		if s.LastPass != nil {
			r.LastPass = &s.LastPass.Started
		}
		rows = append(rows, r)
	}
	return rows
}

const largestOther = 16 << 20

// Others reads what other machines wrote with "status --json". Each file is named after
// its machine. Whether a drill is overdue is judged again: a machine that stopped
// sending files looked fine when it sent the last one.
func Others(patterns []string, now time.Time) ([]State, error) {
	var files []string
	for _, p := range patterns {
		found, err := filepath.Glob(p)
		if err != nil {
			return nil, fmt.Errorf("others: %q is not a valid pattern", p)
		}
		if len(found) == 0 {
			return nil, fmt.Errorf("others: there is no file %s, so nothing is known about other machines", p)
		}
		files = append(files, found...)
	}
	slices.Sort(files)
	var out []State
	for _, file := range slices.Compact(files) {
		rows, err := readRows(file)
		if err != nil {
			return nil, fmt.Errorf("others: %s: %w", file, err)
		}
		machine := strings.TrimSuffix(filepath.Base(file), filepath.Ext(file))
		for _, r := range rows {
			out = append(out, r.state(machine, now))
		}
	}
	return out, nil
}

func readRows(file string) ([]Row, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, largestOther+1))
	if err != nil {
		return nil, err
	}
	var rows []Row
	if err := json.Unmarshal(data, &rows); err != nil || len(data) > largestOther {
		return nil, fmt.Errorf(`it is not what "undisaster status --json" prints, or was cut off`)
	}
	for _, r := range rows {
		if r.Drill == "" || r.Every <= 0 || (r.Last != nil && !known(r.Last.Status)) {
			return nil, fmt.Errorf(`it is not what this version of "undisaster status --json" prints`)
		}
	}
	return rows, nil
}

func (r Row) state(machine string, now time.Time) State {
	s := State{Drill: model.Drill{Name: machine + ": " + r.Drill, Every: model.Duration(r.Every * float64(time.Second))}, Changed: r.Changed, Overdue: true}
	if r.Last != nil {
		s.Last = r.Last
		s.Drill.Fingerprint = r.Last.Fingerprint
		s.History = []model.Result{*r.Last}
	}
	if r.LastPass != nil && r.LastPass.Sub(now) <= clockSlack {
		s.LastPass = &model.Result{Started: *r.LastPass, Status: model.Pass, Fingerprint: s.Drill.Fingerprint}
		if s.Last != nil && s.Last.Started.Equal(*r.LastPass) && s.Last.Status == model.Pass {
			s.LastPass = s.Last
		}
		s.Overdue = now.Sub(*r.LastPass) > s.Drill.Every.D()
	}
	return s
}

// Trend says how the time and the size of restores have moved, over at most the last 30
// passes. It is empty when there is little to compare.
func (s State) Trend() string {
	var passes []model.Result
	for _, r := range s.History {
		if r.Status == model.Pass && current(s.Drill, r) && r.RestoreSeconds > 0 {
			passes = append(passes, r)
		}
	}
	passes = passes[max(0, len(passes)-30):]
	if len(passes) < 3 {
		return ""
	}
	first, last := passes[0], passes[len(passes)-1]
	return fmt.Sprintf("Over %d passes, from %s to %s of data, and from %s to %s to restore.", len(passes),
		bytesText(first.RestoredBytes+first.UnopenedBytes), bytesText(last.RestoredBytes+last.UnopenedBytes),
		seconds(first.RestoreSeconds), seconds(last.RestoreSeconds))
}
