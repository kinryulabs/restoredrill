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

	got, err := Others(all, now)
	if err != nil || len(got) != 2 || got[0].Drill.Name != "nas: photos" || got[0].Overdue || got[0].LastPass != got[0].Last || !got[1].Overdue {
		t.Fatalf("%v %+v", err, got)
	}
	var page, text bytes.Buffer
	if err := HTML(&page, got, now); err != nil || strings.Contains(page.String(), "<b>mail") || !strings.Contains(page.String(), "nas: photos") {
		t.Error(err, page.String())
	}
	StatusText(&text, got, now)

	// The machine has sent nothing since: what looked fine then no longer is.
	if got, _ = Others(all, now.Add(10*24*time.Hour)); !got[0].Overdue {
		t.Error("a machine that went silent still counts as proven")
	}
	// Its clock was wrong.
	if got, _ = Others(all, now.Add(-48*time.Hour)); !got[0].Overdue || got[0].LastPass != nil {
		t.Error("a pass from the future counts")
	}

	put("nas.json", data[:len(data)/2])
	if _, err := Others(all, now); err == nil {
		t.Error("a file that was cut off is accepted")
	}
	put("nas.json", []byte(`[{"drill":"x"}]`))
	if _, err := Others(all, now); err == nil {
		t.Error("a file without every_seconds is accepted")
	}
	if _, err := Others([]string{filepath.Join(dir, "absent.json")}, now); err == nil {
		t.Error("a missing file goes unnoticed")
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
