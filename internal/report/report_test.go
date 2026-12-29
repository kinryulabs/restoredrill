package report

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kinryulabs/undisaster/internal/model"
)

var now = time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)

func result(drill string, st model.Status, age time.Duration) model.Result {
	return model.Result{Drill: drill, RunID: "r", Status: st, Summary: drill + " summary", Started: now.Add(-age),
		RestoreSeconds: 75, RestoredBytes: 1_200_000_000, Snapshot: model.Snapshot{ID: "s", Time: now.Add(-age - time.Hour)},
		Checks: []model.CheckResult{{Name: "The app answers", Type: "http", Status: st, Detail: "HTTP status 200."}}}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestHistoryRoundTrip(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	h, err := History(dir, "none")
	if err != nil || len(h) != 0 {
		t.Fatalf("no history yet: %v %v", h, err)
	}
	for _, name := range []string{"app", "../../etc/x", "a/b", "a%2fb", "A b é"} {
		must(t, Append(dir, result(name, model.Fail, time.Hour)))
		must(t, Append(dir, result(name, model.Pass, 48*time.Hour))) // an earlier date, but saved later
		h, err := History(dir, name)
		must(t, err)
		if len(h) != 2 || h[0].Status != model.Fail || h[1].Status != model.Pass || h[0].Drill != name {
			t.Errorf("%s: %+v", name, h)
		}
	}
	files, err := os.ReadDir(filepath.Join(dir, "history"))
	must(t, err)
	if len(files) != 5 {
		t.Errorf("%d files", len(files))
	}
	for _, f := range files {
		i, err := f.Info()
		must(t, err)
		if i.Mode().Perm() != 0o600 {
			t.Errorf("%s has mode %v", f.Name(), i.Mode())
		}
	}
	for _, bad := range []string{"", strings.Repeat("x", 300)} {
		if Append(dir, model.Result{Drill: bad}) == nil {
			t.Errorf("name of %d bytes accepted", len(bad))
		}
	}
}

func TestHistorySurvivesDamage(t *testing.T) {
	good, err := json.Marshal(result("app", model.Pass, 3*time.Hour))
	must(t, err)
	for name, damage := range map[string]string{
		"cut off":      string(good[:len(good)/2]),
		"zero bytes":   "\x00\x00\x00\x00",
		"empty object": "{}",
		"not json":     "garbage\n\n",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			must(t, Append(dir, result("app", model.Pass, 2*time.Hour)))
			file, err := historyFile(dir, "app")
			must(t, err)
			f, err := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0)
			must(t, err)
			_, err = f.WriteString(damage)
			must(t, err)
			must(t, f.Close())
			h, err := History(dir, "app")
			if err != nil || len(h) != 1 {
				t.Fatalf("after damage: %d results, %v", len(h), err)
			}
			must(t, Append(dir, result("app", model.Fail, time.Hour)))
			h, err = History(dir, "app")
			if err != nil || len(h) != 2 || h[1].Status != model.Fail {
				t.Fatalf("after the next append: %d results, %v", len(h), err)
			}
		})
	}
	// A complete line that only lost its line break still counts.
	dir := t.TempDir()
	file, err := historyFile(dir, "app")
	must(t, err)
	must(t, os.MkdirAll(filepath.Dir(file), 0o700))
	must(t, os.WriteFile(file, good, 0o600))
	must(t, Append(dir, result("app", model.Pass, time.Hour)))
	if h, err := History(dir, "app"); err != nil || len(h) != 2 {
		t.Fatalf("%d results, %v", len(h), err)
	}
}

func TestAppendConcurrently(t *testing.T) {
	dir := t.TempDir()
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := Append(dir, result("app", model.Pass, time.Duration(i)*time.Hour)); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if h, err := History(dir, "app"); err != nil || len(h) != 20 {
		t.Fatalf("%d results, %v", len(h), err)
	}
}

func TestStatus(t *testing.T) {
	const day = 24 * time.Hour
	for _, tc := range []struct {
		name    string
		every   time.Duration
		results []model.Result
		overdue bool
		word    string
	}{
		{"never", day, nil, true, "Not known"},
		{"recent pass", 7 * day, []model.Result{result("d", model.Pass, day)}, false, "Yes"},
		{"old pass", day, []model.Result{result("d", model.Pass, 3*day)}, true, "Not proven lately"},
		{"pass then fail", 7 * day, []model.Result{result("d", model.Pass, 2*day), result("d", model.Fail, day)}, false, "No"},
		{"pass then error", 7 * day, []model.Result{result("d", model.Pass, 2*day), result("d", model.Error, day)}, false, "Not known"},
		{"only fails", 7 * day, []model.Result{result("d", model.Fail, day)}, true, "No"},
		{"exactly on time", day, []model.Result{result("d", model.Pass, day)}, false, "Yes"},
		{"no schedule", 0, []model.Result{result("d", model.Pass, 900*day)}, false, "Yes"},
		{"wrong clock", day, []model.Result{result("d", model.Pass, -900*day)}, true, "Not known"},
		{"wrong clock hides no older proof for long", 7 * day, []model.Result{result("d", model.Pass, day), result("d", model.Pass, -time.Hour), result("d", model.Error, 0)}, false, "Not known"},
		{"wrong clock after a proof", 7 * day, []model.Result{result("d", model.Pass, day), result("d", model.Pass, -11*time.Minute)}, true, "Not known"},
		{"clocks differ a little", day, []model.Result{result("d", model.Pass, -9*time.Minute)}, false, "Yes"},
		{"failure after a pass from the future", 7 * day, []model.Result{result("d", model.Pass, -2*time.Hour), result("d", model.Fail, 0)}, true, "No"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, r := range tc.results {
				must(t, Append(dir, r))
			}
			s, err := Status(&model.Config{StateDir: dir, Drills: []model.Drill{{Name: "d", Every: model.Duration(tc.every)}}}, now)
			must(t, err)
			if s[0].Overdue != tc.overdue || answerFor(s[0]).Word != tc.word || len(s[0].History) != len(tc.results) {
				t.Errorf("overdue %v, %q", s[0].Overdue, answerFor(s[0]).Word)
			}
			passed := slices.ContainsFunc(tc.results, func(r model.Result) bool { return r.Status == model.Pass })
			if (s[0].Compare != nil) != passed {
				t.Errorf("a size to compare with: %v", s[0].Compare)
			}
			var b bytes.Buffer
			StatusText(&b, s, now)
			if !strings.Contains(b.String(), "d: "+tc.word+"\n") {
				t.Error(b.String())
			}
		})
	}
}

const nasty = "x\x1b[2J\r\n\u202e\x07\u009b\xff<script>alert(1)</script>"

func nastyResult() model.Result {
	r := result("app", model.Fail, time.Hour)
	r.Summary, r.Checks[0].Name, r.Checks[0].Detail = nasty, nasty, nasty
	return r
}

func TestTextEscapesControls(t *testing.T) {
	var b bytes.Buffer
	Text(&b, nastyResult(), false)
	StatusText(&b, []State{{Drill: model.Drill{Name: nasty}, Last: ptr(nastyResult())}}, now)
	for _, bad := range []string{"\x1b", "\r", "\u202e", "\x07", "\u009b", "\xff"} {
		if strings.Contains(b.String(), bad) {
			t.Errorf("%q got through", bad)
		}
	}
	if !strings.Contains(b.String(), `x\x1b[2J\r\n\u202e\a\u009b\xff<script>`) {
		t.Error(b.String())
	}
	if got := clean(`it's "日本" \ é`); got != `it's "日本" \ é` {
		t.Error(got)
	}
}

func ptr[T any](v T) *T { return &v }

func TestText(t *testing.T) {
	var plain, color bytes.Buffer
	Text(&plain, result("app", model.Pass, 0), false)
	const want = `PASS   app summary
       backup from 10 Mar 2026, 11:00 UTC, restore took 1 min 15 s, 1.2 GB
  pass   The app answers
         HTTP status 200.
`
	if plain.String() != want {
		t.Errorf("got\n%s", plain.String())
	}
	Text(&color, result("app", model.Pass, 0), true)
	if !strings.Contains(color.String(), "\x1b[1;32mPASS \x1b[0m") {
		t.Errorf("%q", color.String())
	}
}

func TestHeadline(t *testing.T) {
	passed := ptr(result("a", model.Pass, 0))
	yes := State{Last: passed, LastPass: passed}
	no := State{Last: ptr(result("a", model.Fail, 0))}
	for want, s := range map[string][]State{
		"No drills are set up yet.":                       nil,
		"Your app would come back.":                       {yes},
		"It is not proven that your app would come back.": {no},
		"All 2 apps would come back.":                     {yes, yes},
		"1 of 2 apps would come back.":                    {yes, no},
		"None of your 2 apps is proven to come back.":     {no, no},
	} {
		if got := headline(s); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

func TestHTML(t *testing.T) {
	dir := t.TempDir()
	for i := range 14 {
		must(t, Append(dir, result("good", model.Pass, time.Duration(i)*24*time.Hour)))
	}
	r := nastyResult()
	r.Drill = nasty
	must(t, Append(dir, r))
	s, err := Status(&model.Config{StateDir: dir, Drills: []model.Drill{{Name: "good"}, {Name: nasty}, {Name: "new"}}}, now)
	must(t, err)
	var b bytes.Buffer
	must(t, HTML(&b, s, now))
	html := b.String()
	for _, want := range []string{"1 of 3 apps would come back.", "Yes", "Not known", "1 min 15 s for 1.2 GB", "Older drills not shown: 4.", "&lt;script&gt;", "prefers-color-scheme: dark", "Failed", "Passed"} {
		if !strings.Contains(html, want) {
			t.Errorf("no %q", want)
		}
	}
	for _, bad := range []string{"<script", "http://", "https://", "url(", "<link", "<img", "src=", "\x1b", "\u202e", "ZgotmplZ", "%!"} {
		if strings.Contains(html, bad) {
			t.Errorf("found %q", bad)
		}
	}
	must(t, HTML(&b, nil, now))
}

// TestWriteSample writes a page of made-up data when asked, to look at the design.
func TestWriteSample(t *testing.T) {
	out := os.Getenv("UNDISASTER_SAMPLE")
	if out == "" {
		t.Skip("UNDISASTER_SAMPLE is not set")
	}
	dir := t.TempDir()
	const day = 24 * time.Hour
	add := func(drill string, age time.Duration, restore float64, size int64, summary string, checks ...model.CheckResult) {
		st := model.Pass
		for _, c := range checks {
			st = model.Worst(st, c.Status)
		}
		if summary == "" {
			summary = fmt.Sprintf("%s came back: restored and checked in %s.", drill, seconds(restore+48))
		}
		must(t, Append(dir, model.Result{Drill: drill, Status: st, Summary: summary, Started: now.Add(-age), Seconds: restore + 48,
			RestoreSeconds: restore, RestoredBytes: size, Snapshot: model.Snapshot{ID: "4f1c09ab", Time: now.Add(-age - 5*time.Hour)}, Checks: checks}))
	}
	ck := func(st model.Status, name, detail string) model.CheckResult {
		return model.CheckResult{Name: name, Status: st, Detail: detail}
	}
	vault := []model.CheckResult{
		ck(model.Pass, "The newest backup is recent", "The newest backup is 5 h old; the limit is 26 h."),
		ck(model.Pass, "The backup restores", "Restored 48.2 MB in 6.1s."),
		ck(model.Pass, "The vault database is intact and has logins in it", "The database is intact. The query returned 412; at least 1 was expected."),
		ck(model.Pass, "The login page opens", "The app answered with HTTP status 200 and the expected text."),
	}
	for i := 11; i >= 0; i-- {
		add("vaultwarden", time.Duration(i)*7*day+8*time.Hour, 6.1+float64(i%3), 48_200_000, "", vault...)
	}
	photos := func(st model.Status, detail string) []model.CheckResult {
		return []model.CheckResult{
			ck(model.Pass, "The newest backup is recent", "The newest backup is 5 h old; the limit is 26 h."),
			ck(model.Pass, "The backup restores", "Restored 212.4 GB in 38m12s."),
			ck(model.Pass, "The database dump loads", ""),
			ck(st, "Every photo the database lists is in the backup", detail),
			ck(model.Pass, "The app answers", "The app answered with HTTP status 200."),
		}
	}
	const lost = `3 of 18,204 files the database lists are missing: "library/2026/03/IMG_2041.jpg", "library/2026/03/IMG_2042.jpg", "library/2026/03/IMG_2043.jpg".`
	add("photos", 21*day, 2201, 209_800_000_000, "", photos(model.Pass, "All 18,022 files the database lists are in the backup.")...)
	add("photos", 14*day, 2240, 211_000_000_000, "", photos(model.Pass, "All 18,117 files the database lists are in the backup.")...)
	add("photos", 6*time.Hour, 2292, 212_400_000_000, "photos would not fully come back: "+lost, photos(model.Fail, lost)...)
	add("wiki", 41*day, 19, 1_300_000_000, "", ck(model.Pass, "The backup restores", "Restored 1.3 GB in 19s."), ck(model.Pass, "The front page opens", "The app answered with HTTP status 200."))
	const full = "The restore needs 1.4 GB plus some room to work, and only 0.9 GB is free. Set work_dir to a larger disk."
	add("wiki", 2*day, 0, 0, "wiki could not be tested: "+full, ck(model.Error, "There is room to restore", full))
	week := model.Duration(7*day + 12*time.Hour)
	s, err := Status(&model.Config{StateDir: dir, Drills: []model.Drill{{Name: "vaultwarden", Every: week}, {Name: "photos", Every: week}, {Name: "wiki", Every: week}, {Name: "recipes", Every: week}}}, now)
	must(t, err)
	var b bytes.Buffer
	must(t, HTML(&b, s, now))
	must(t, os.WriteFile(out, b.Bytes(), 0o644))
	StatusText(os.Stdout, s, now)
}

func TestChangedSettings(t *testing.T) {
	with := func(r model.Result, fp string) model.Result { r.Fingerprint = fp; return r }
	for _, tc := range []struct {
		name    string
		results []model.Result
		word    string
		overdue bool
		changed bool
	}{
		{"pass with other settings", []model.Result{with(result("d", model.Pass, time.Hour), "old")}, "Not known", true, true},
		{"fail with other settings", []model.Result{with(result("d", model.Fail, time.Hour), "old")}, "Not known", true, true},
		{"result from before fingerprints", []model.Result{result("d", model.Pass, time.Hour)}, "Not known", true, true},
		{"tested again", []model.Result{with(result("d", model.Pass, 2*time.Hour), "old"), with(result("d", model.Pass, time.Hour), "new")}, "Yes", false, false},
		{"old pass, new error", []model.Result{with(result("d", model.Pass, 2*time.Hour), "old"), with(result("d", model.Error, time.Hour), "new")}, "Not known", true, false},
		{"settings put back", []model.Result{with(result("d", model.Pass, 2*time.Hour), "new"), with(result("d", model.Fail, time.Hour), "old")}, "Yes", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, r := range tc.results {
				must(t, Append(dir, r))
			}
			states, err := Status(&model.Config{StateDir: dir, Drills: []model.Drill{{Name: "d", Fingerprint: "new", Every: model.Duration(24 * time.Hour)}}}, now)
			must(t, err)
			s := states[0]
			if answerFor(s).Word != tc.word || s.Overdue != tc.overdue || s.Changed != tc.changed || len(s.History) != len(tc.results) {
				t.Errorf("%q %+v", answerFor(s).Word, s)
			}
			if s.LastPass != nil && s.LastPass.Fingerprint != "new" {
				t.Error("a pass with other settings counts as proof")
			}
			var text, html bytes.Buffer
			StatusText(&text, states, now)
			must(t, HTML(&html, states, now))
			if got := strings.Contains(text.String(), "with earlier settings"); got != tc.changed {
				t.Error(text.String())
			}
			old := 0
			for _, r := range tc.results {
				if r.Fingerprint != "new" {
					old++
				}
			}
			if got := strings.Count(html.String(), "Made with earlier settings"); got != old {
				t.Errorf("%d results marked, want %d", got, old)
			}
			if s.Last == nil && (!strings.Contains(text.String(), "settings of this drill changed") || !strings.Contains(html.String(), "settings of this drill changed")) {
				t.Error("does not say that the settings changed")
			}
		})
	}
}

// fill writes n short lines without the cost of n fsyncs.
func fill(t *testing.T, dir string, n int) string {
	t.Helper()
	file, err := historyFile(dir, "app")
	must(t, err)
	must(t, os.MkdirAll(filepath.Dir(file), 0o700))
	var b bytes.Buffer
	for i := range n {
		must(t, json.NewEncoder(&b).Encode(model.Result{Drill: "app", RunID: fmt.Sprint(i), Status: model.Pass}))
	}
	must(t, os.WriteFile(file, b.Bytes(), 0o600))
	return file
}

func TestTrim(t *testing.T) {
	for _, tc := range []struct{ before, after int }{{1198, 1199}, {1199, 1200}, {1200, 1000}, {5000, 1000}} {
		dir := t.TempDir()
		file := fill(t, dir, tc.before)
		must(t, os.WriteFile(file+".tmp", []byte("left by a crash"), 0o600))
		must(t, Append(dir, result("app", model.Fail, 0)))
		h, err := History(dir, "app")
		must(t, err)
		if len(h) != tc.after || h[len(h)-1].Status != model.Fail || h[0].RunID != fmt.Sprint(tc.before+1-tc.after) {
			t.Errorf("%d lines: %d left, first %s", tc.before, len(h), h[0].RunID)
		}
		info, err := os.Stat(file)
		must(t, err)
		if info.Mode().Perm() != 0o600 {
			t.Errorf("mode %v", info.Mode())
		}
	}
}

// A process that waited for the lock during a trim must not write to the replaced file.
func TestTrimWhileOthersAppend(t *testing.T) {
	dir := t.TempDir()
	file := fill(t, dir, trimAbove+1)
	f, err := openLocked(file)
	must(t, err)
	var wg sync.WaitGroup
	for range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := Append(dir, result("app", model.Fail, 0)); err != nil {
				t.Error(err)
			}
		}()
	}
	time.Sleep(200 * time.Millisecond) // until they wait for the lock
	must(t, trim(f, file))
	must(t, Append(dir, result("app", model.Fail, 0))) // goes to the new file
	must(t, f.Close())
	wg.Wait()
	h, err := History(dir, "app")
	must(t, err)
	fails := 0
	for _, r := range h {
		if r.Status == model.Fail {
			fails++
		}
	}
	if fails != 41 {
		t.Errorf("%d of 41 results survived", fails)
	}
}

func TestStatusKeepsSizeAndSample(t *testing.T) {
	dir := t.TempDir()
	add := func(status model.Status, fingerprint, backup string, seed int64) {
		r := result("d", status, time.Hour)
		r.Fingerprint, r.Backup, r.SampleSeed = fingerprint, backup, seed
		must(t, Append(dir, r))
	}
	look := func(backup string) State {
		s, err := Status(&model.Config{StateDir: dir, Drills: []model.Drill{{Name: "d", Fingerprint: "new", Backup: backup}}}, now)
		must(t, err)
		return s[0]
	}
	add(model.Pass, "old", "b", 5)
	if s := look("b"); s.Compare == nil || s.LastPass != nil || !s.Changed || s.Seed != 0 {
		t.Errorf("another recipe on the same backup: %+v", s)
	}
	if s := look("c"); s.Compare != nil {
		t.Errorf("another backup: %+v", s)
	}
	add(model.Fail, "new", "b", 7)
	add(model.Error, "new", "b", 0)
	add(model.Error, "new", "b", 7)
	if s := look("b"); s.Seed != 7 {
		t.Errorf("after a failure: %d", s.Seed)
	}
	add(model.Pass, "new", "b", 7)
	if s := look("b"); s.Seed != 0 {
		t.Errorf("after a pass: %d", s.Seed)
	}
}
