package notify

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kinryulabs/restoredrill/internal/model"
)

type server struct {
	*httptest.Server
	mu   sync.Mutex
	reqs []*http.Request
	body []string
}

func newServer(t *testing.T, h http.HandlerFunc) *server {
	s := &server{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.reqs, s.body = append(s.reqs, r), append(s.body, string(b))
		s.mu.Unlock()
		if h != nil {
			h(w, r)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func res(st model.Status) model.Result {
	return model.Result{Drill: "photos é\n", Status: st, Summary: "photos would not fully come back.",
		Checks: []model.CheckResult{{Name: "Files", Status: st, Detail: "3 of 9 files\x1b are missing."}}}
}

func TestWhen(t *testing.T) {
	for _, tc := range []struct {
		on     string
		status model.Status
		want   int
	}{
		{"", model.Pass, 0}, {"", model.Fail, 1}, {"", model.Error, 1},
		{"failure", model.Pass, 0}, {"failure", model.Error, 1},
		{"always", model.Pass, 1}, {"always", model.Fail, 1},
	} {
		s := newServer(t, nil)
		if err := Send(context.Background(), []model.Notify{{On: tc.on, Webhook: s.URL}}, res(tc.status)); err != nil {
			t.Error(err)
		}
		if len(s.reqs) != tc.want {
			t.Errorf("on %q, %s: sent %d", tc.on, tc.status, len(s.reqs))
		}
	}
}

func TestPayloads(t *testing.T) {
	hook, ntfy := newServer(t, nil), newServer(t, nil)
	file := filepath.Join(t.TempDir(), "out")
	err := Send(context.Background(), []model.Notify{{Webhook: hook.URL}, {Ntfy: ntfy.URL + "/topic"}, {Command: []string{"sh", "-c", `cat > "$1"`, "sh", file}}}, res(model.Fail))
	if err != nil {
		t.Fatal(err)
	}
	fromCommand, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range []string{hook.body[0], string(fromCommand)} {
		var got model.Result
		if err := json.Unmarshal([]byte(b), &got); err != nil || got.Drill != "photos é\n" || len(got.Checks) != 1 {
			t.Errorf("%v %s", err, b)
		}
	}
	if r := hook.reqs[0]; r.Method != "POST" || r.Header.Get("Content-Type") != "application/json" {
		t.Error(r.Method, r.Header)
	}
	if got := ntfy.body[0]; got != "photos would not fully come back.\nfail: Files: 3 of 9 files  are missing." {
		t.Errorf("%q", got)
	}
	h := ntfy.reqs[0].Header
	if h.Get("Title") != "=?utf-8?q?Backup_would_not_come_back:_photos_=C3=A9_?=" || h.Get("Priority") != "high" {
		t.Error(h)
	}
}

func TestErrorsAreJoinedAndPrivate(t *testing.T) {
	broken := newServer(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(500) })
	moved := newServer(t, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/tok3n-elsewhere", 302) })
	closed := httptest.NewServer(nil)
	closed.Close()
	good := newServer(t, nil)
	err := Send(context.Background(), []model.Notify{
		{Webhook: broken.URL + "/tok3n"},
		{Webhook: moved.URL + "/tok3n"},
		{Webhook: closed.URL + "/tok3n"},
		{Webhook: "ht tp://tok3n"},
		{Ntfy: "tok3n/topic"},
		{Command: []string{"/nonexistent/tok3n"}},
		{Command: []string{"sh", "-c", "echo tok3n >&2; exit 3"}},
		{},
		{On: "tok3n", Webhook: good.URL},
		{Webhook: good.URL},
	}, res(model.Fail))
	if err == nil {
		t.Fatal("no error")
	}
	msg := err.Error()
	for _, want := range []string{
		"notification 1 (webhook): the server answered with HTTP status 500",
		"notification 2 (webhook): the server answered with HTTP status 302",
		"notification 3 (webhook): could not connect",
		"notification 4 (webhook): the address is not a valid URL",
		"notification 5 (ntfy): the address must start with",
		"notification 6 (command): could not be run",
		"notification 7 (command): exit status 3",
		"notification 8: no webhook",
		`notification 9: "on" must be`,
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("no %q in\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "tok3n") || strings.Contains(msg, "127.0.0.1") {
		t.Errorf("address shown:\n%s", msg)
	}
	if len(good.reqs) != 1 {
		t.Error("the working target was not reached")
	}
}

func TestTimeout(t *testing.T) {
	defer func(d time.Duration) { timeout = d }(timeout)
	timeout = 100 * time.Millisecond
	release := make(chan struct{})
	slow := newServer(t, func(http.ResponseWriter, *http.Request) { <-release })
	defer close(release)
	began := time.Now()
	err := Send(context.Background(), []model.Notify{{Webhook: slow.URL}, {Command: []string{"sleep", "20"}}}, res(model.Fail))
	if err == nil || strings.Count(err.Error(), "took too long") != 2 {
		t.Error(err)
	}
	if d := time.Since(began); d > 5*time.Second {
		t.Errorf("took %s", d)
	}
}

func TestLongMessage(t *testing.T) {
	r := res(model.Fail)
	r.Summary = strings.Repeat("é", 5000)
	if m := message(r); len(m) > 3510 || !strings.HasSuffix(m, "é…") {
		t.Errorf("%d bytes", len(m))
	}
}
