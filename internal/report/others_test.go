package report

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kinryulabs/undisaster/internal/model"
)

func TestOthers(t *testing.T) {
	now := time.Date(2026, 5, 10, 12, 0, 0, 0, time.UTC)
	pass := model.Result{Drill: "photos", Status: model.Pass, Started: now.Add(-24 * time.Hour), RestoreSeconds: 60, Fingerprint: "f"}
	own := State{Drill: model.Drill{Name: "photos", Every: model.Duration(7 * 24 * time.Hour), Fingerprint: "f"}, Last: &pass, LastPass: &pass}
	never := State{Drill: model.Drill{Name: "<b>mail", Every: model.Duration(time.Hour)}, Overdue: true, Changed: true}
	data, err := json.Marshal(Rows([]State{own, never}))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	put := func(name string, data []byte) {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	put("nas.json", data)
	all := []string{filepath.Join(dir, "*.json")}

	got := Others(all, now)
	if len(got) != 2 || got[0].Drill.Name != "nas: photos" || got[0].Overdue || got[0].LastPass != got[0].Last || !got[1].Overdue {
		t.Fatalf("%+v", got)
	}
	var page, text bytes.Buffer
	if err := HTML(&page, got, now); err != nil || strings.Contains(page.String(), "<b>mail") || !strings.Contains(page.String(), "nas: photos") {
		t.Error(err, page.String())
	}
	StatusText(&text, got, now)

	// The machine has sent nothing since: what looked fine then no longer is.
	if got = Others(all, now.Add(10*24*time.Hour)); !got[0].Overdue {
		t.Error("a machine that went silent still counts as proven")
	}
	// Its clock was wrong.
	if got = Others(all, now.Add(-48*time.Hour)); !got[0].Overdue || got[0].LastPass != nil {
		t.Error("a pass from the future counts")
	}

	// What cannot be used must neither pass for proven nor hide the rest.
	put("ok.json", data)
	for name, text := range map[string]string{"cut off": string(data[:len(data)/2]), "older version": `[{"drill":"x"}]`, "not JSON": "hello", "twice": `[{"drill":"x","every_seconds":1},{"drill":"x","every_seconds":1}]`} {
		put("nas.json", []byte(text))
		got := Others(all, now)
		if len(got) != 3 || !got[0].Overdue || got[0].Problem == "" || got[1].Overdue {
			t.Errorf("%s: %+v", name, got)
		}
	}
	if got := Others([]string{filepath.Join(dir, "absent.json")}, now); len(got) != 1 || !got[0].Overdue {
		t.Error("a missing file goes unnoticed")
	}
	if err := os.Mkdir(filepath.Join(dir, "more"), 0o700); err != nil {
		t.Fatal(err)
	}
	put("more/ok.json", data)
	page.Reset()
	if err := Metrics(&page, Others([]string{filepath.Join(dir, "ok.json"), filepath.Join(dir, "more/*.json")}, now), now); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, line := range strings.Split(page.String(), "\n") {
		name, _, _ := strings.Cut(line, "} ")
		if strings.Contains(line, "{") && seen[name] {
			t.Errorf("the same metric twice: %s", line)
		}
		seen[name] = true
	}
}

func TestTrend(t *testing.T) {
	s := State{Drill: model.Drill{Fingerprint: "f"}}
	for i := range 40 {
		s.History = append(s.History, model.Result{Status: model.Pass, Fingerprint: "f", RestoreSeconds: float64(60 * (i + 1)), RestoredBytes: int64(i+1) * 1e9},
			model.Result{Status: model.Fail, Fingerprint: "f", RestoreSeconds: 1}, model.Result{Status: model.Pass, Fingerprint: "old", RestoreSeconds: 2})
	}
	if got := s.Trend(); !strings.HasPrefix(got, "Over 30 passes, from 11.0 GB to 40.0 GB of data, and from 11 min") {
		t.Error(got)
	}
	s.History = s.History[:6]
	if got := s.Trend(); got != "" {
		t.Error(got)
	}
}

// A machine that collects others is itself read by a third.
func TestOthersOfOthers(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	data, err := json.Marshal(append(Rows(Others([]string{"/nowhere/nas.json"}, now)), Row{Drill: "good", Every: 60, LastPass: &now}))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "hub.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	got := Others([]string{filepath.Join(dir, "hub.json")}, now)
	if len(got) != 2 || got[0].Problem == "" || !got[0].Overdue || got[1].Overdue {
		t.Errorf("%+v", got)
	}
}
