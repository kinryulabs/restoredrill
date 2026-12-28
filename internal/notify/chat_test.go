package notify

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/kinryulabs/undisaster/internal/model"
)

const nasty = "@everyone <!channel> <@U1> *b* `x` ``` [a](https://evil.example.org) & \u202egpj.exe"

func nastyResult(st model.Status) model.Result {
	return model.Result{Drill: "vault", Status: st, Summary: "vault would not come back.",
		Checks: []model.CheckResult{{Name: "Files", Status: st, Detail: nasty}}}
}

func secret(t *testing.T, text string) string {
	t.Helper()
	f := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(f, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

// sendOne sends r to n and returns the one request it made, with its body as JSON.
func sendOne(t *testing.T, s *server, n model.Notify, r model.Result) (*http.Request, map[string]any) {
	t.Helper()
	n.On = "always"
	if err := Send(context.Background(), []model.Notify{n}, r); err != nil {
		t.Fatal(err)
	}
	if len(s.reqs) != 1 {
		t.Fatalf("%d requests", len(s.reqs))
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(s.body[0]), &body); err != nil {
		t.Fatal(err)
	}
	if req := s.reqs[0]; req.Method != "POST" || req.Header.Get("Content-Type") != "application/json" {
		t.Error(req.Method, req.Header)
	}
	return s.reqs[0], body
}

// fenced returns what is inside the one code block, which must end the text.
func fenced(t *testing.T, text string) string {
	t.Helper()
	parts := strings.Split(text, "```")
	if len(parts) != 3 || parts[2] != "" {
		t.Fatalf("not one code block at the end: %q", text)
	}
	if strings.Contains(parts[1], "`") {
		t.Errorf("a backtick in the block: %q", text)
	}
	return parts[1]
}

func TestDiscord(t *testing.T) {
	s := newServer(t, nil)
	req, body := sendOne(t, s, model.Notify{Discord: s.URL + "/api/webhooks/1?thread_id=7", TokenFile: secret(t, "tok3n\n")}, nastyResult(model.Fail))
	if req.URL.Path != "/api/webhooks/1/tok3n" || req.URL.Query().Get("wait") != "true" || req.URL.Query().Get("thread_id") != "7" {
		t.Error(req.URL)
	}
	text := body["content"].(string)
	if !strings.HasPrefix(text, "❌ **Backup would not come back:** `vault`\n```\nvault would not come back.\nfail: Files: @everyone") {
		t.Errorf("%q", text)
	}
	fenced(t, text)
	if strings.Contains(text, "\u202e") {
		t.Error("text can run backwards")
	}
	if parse, ok := body["allowed_mentions"].(map[string]any)["parse"].([]any); !ok || len(parse) != 0 {
		t.Error("mentions are allowed:", body["allowed_mentions"])
	}
	if body["flags"] != 4.0 {
		t.Error("link previews are on")
	}
}

func TestSlack(t *testing.T) {
	s := newServer(t, nil)
	req, body := sendOne(t, s, model.Notify{Slack: s.URL + "/services/T/B/tok3n"}, nastyResult(model.Error))
	if req.URL.Path != "/services/T/B/tok3n" {
		t.Error(req.URL)
	}
	text := body["text"].(string)
	if !strings.HasPrefix(text, "⚠️ *Backup drill could not be carried out:* `vault`\n```\n") {
		t.Errorf("%q", text)
	}
	if in := fenced(t, text); strings.ContainsAny(in, "<>") || !strings.Contains(in, "&lt;!channel&gt; &lt;@U1&gt;") || !strings.Contains(in, ") &amp; ") {
		t.Errorf("not escaped: %q", in)
	}
	if body["parse"] != "none" || body["link_names"] != false || body["unfurl_links"] != false || body["unfurl_media"] != false {
		t.Error(body)
	}
}

func TestTelegram(t *testing.T) {
	s := newServer(t, nil)
	defer func(a string) { telegramAPI = a }(telegramAPI)
	telegramAPI = s.URL
	r := nastyResult(model.Error)
	r.Summary = "😀 " + r.Summary
	req, body := sendOne(t, s, model.Notify{Telegram: "-100123", TokenFile: secret(t, "123:t-o_k\r\n")}, r)
	if req.URL.Path != "/bot123:t-o_k/sendMessage" || body["chat_id"] != "-100123" {
		t.Error(req.URL, body["chat_id"])
	}
	if _, ok := body["parse_mode"]; ok {
		t.Error("the text is parsed as markup")
	}
	units := utf16.Encode([]rune(body["text"].(string)))
	var parts []string
	for _, e := range body["entities"].([]any) {
		e := e.(map[string]any)
		from := int(e["offset"].(float64))
		parts = append(parts, e["type"].(string)+"="+string(utf16.Decode(units[from:from+int(e["length"].(float64))])))
	}
	if len(parts) != 2 || parts[0] != "bold=⚠️ Backup drill could not be carried out: vault" || parts[1] != "pre="+message(r) {
		t.Errorf("%q", parts)
	}
	if body["link_preview_options"].(map[string]any)["is_disabled"] != true {
		t.Error("link previews are on")
	}
}

func TestGotify(t *testing.T) {
	for st, priority := range map[model.Status]float64{model.Pass: 2, model.Error: 5, model.Fail: 8} {
		s := newServer(t, nil)
		r := nastyResult(st)
		if st == model.Pass {
			r.Checks[0].Status = model.Fail // or it is left out
		}
		req, body := sendOne(t, s, model.Notify{Gotify: s.URL + "/sub/", TokenFile: secret(t, "Atok3n")}, r)
		if req.URL.String() != "/sub/message" || req.Header.Get("X-Gotify-Key") != "Atok3n" {
			t.Error(req.URL, req.Header)
		}
		if body["priority"] != priority || !strings.HasSuffix(body["title"].(string), ": vault") {
			t.Error(body)
		}
		if m := body["message"].(string); strings.Contains(m, "://") || !strings.Contains(m, "https[:]//evil") {
			t.Errorf("a link: %q", m)
		}
		if body["extras"].(map[string]any)["client::display"].(map[string]any)["contentType"] != "text/plain" {
			t.Error("shown as markup")
		}
	}
}

func TestNtfyToken(t *testing.T) {
	s := newServer(t, nil)
	if err := Send(context.Background(), []model.Notify{{Ntfy: s.URL + "/t", TokenFile: secret(t, "tk_1")}, {Ntfy: s.URL + "/open"}}, res(model.Fail)); err != nil {
		t.Fatal(err)
	}
	for _, r := range s.reqs {
		if want := map[string]string{"/t": "Bearer tk_1", "/open": ""}[r.URL.Path]; r.Header.Get("Authorization") != want {
			t.Error(r.URL, r.Header)
		}
	}
}

// Discord takes 2000 characters and Telegram 4096. Characters that need two UTF-16
// units are the worst case.
func TestLimits(t *testing.T) {
	r := res(model.Fail)
	r.Drill, r.Summary = strings.Repeat("😀", 3000), strings.Repeat("a", 1500)+strings.Repeat("😀", 3000)
	defer func(a string) { telegramAPI = a }(telegramAPI)
	s, tg := newServer(t, nil), newServer(t, nil)
	telegramAPI = tg.URL
	_, body := sendOne(t, s, model.Notify{Discord: s.URL}, r)
	text := body["content"].(string)
	if n := width(text); n > 2000 || n < 1990 {
		t.Errorf("discord: %d units", n)
	}
	if !strings.HasSuffix(fenced(t, text), "…\n") {
		t.Error("the cut is not marked")
	}
	_, body = sendOne(t, tg, model.Notify{Telegram: "1", TokenFile: secret(t, "1:a")}, r)
	if n := width(body["text"].(string)); n > 4096 {
		t.Errorf("telegram: %d units", n)
	}
	for _, tc := range [][2]string{{"abc", "abc"}, {"abcd", "ab…"}, {"", ""}} {
		if got := shorten(tc[0], 3, utf16.RuneLen); got != tc[1] {
			t.Errorf("%q became %q", tc[0], got)
		}
	}
}

func TestChatErrorsArePrivate(t *testing.T) {
	defer func(a string) { telegramAPI = a }(telegramAPI)
	refuses := newServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(400)
		_, _ = w.Write([]byte("tok3n is wrong"))
	})
	moved := newServer(t, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/tok3n", 301) })
	telegramAPI = refuses.URL
	bad := secret(t, "tok3n and more")
	err := Send(context.Background(), []model.Notify{
		{Discord: refuses.URL + "/tok3n"},
		{Slack: moved.URL, TokenFile: secret(t, "tok3n")},
		{Telegram: "1", TokenFile: secret(t, "1:tok3n")},
		{Telegram: "1", TokenFile: secret(t, "tok3n")},
		{Gotify: refuses.URL, TokenFile: "/nonexistent/tok3n"},
		{Gotify: refuses.URL, TokenFile: secret(t, "\n")},
		{Slack: refuses.URL, TokenFile: bad},
		{Discord: "https://tok3n:%zz"},
	}, res(model.Fail))
	if err == nil {
		t.Fatal("no error")
	}
	if want := []string{
		"notification 1 (discord): the server answered with HTTP status 400",
		"notification 2 (slack): the server answered with HTTP status 301",
		"notification 3 (telegram): the server answered with HTTP status 400",
		"notification 4 (telegram): token_file does not hold a bot token, which looks like 123456:ABC-def",
		"notification 5 (gotify): token_file does not exist",
		"notification 6 (gotify): token_file is empty",
		"notification 7 (slack): token_file must hold only the token",
		"notification 8 (discord): the address is not a valid URL",
	}; !slices.Equal(strings.Split(err.Error(), "\n"), want) {
		t.Errorf("got\n%s", err)
	}
}

func TestPingAddress(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		ok   bool
		want string
	}{
		{"https://hc.example.org/id", true, "https://hc.example.org/id"},
		{"https://hc.example.org/id", false, "https://hc.example.org/id/fail"},
		{"https://hc.example.org/id/", false, "https://hc.example.org/id/fail"},
		{"https://hc.example.org/id?create=1", false, "https://hc.example.org/id/fail?create=1"},
		{"https://kuma.example.org/api/push/t?status=up&msg=OK&ping=", true, "https://kuma.example.org/api/push/t?msg=OK&ping=&status=up"},
		{"https://kuma.example.org/api/push/t?status=up&msg=OK&ping=", false, "https://kuma.example.org/api/push/t?msg=a+drill+did+not+pass&ping=&status=down"},
		{"https://kuma.example.org/sub/api/push/t", false, "https://kuma.example.org/sub/api/push/t?msg=a+drill+did+not+pass&status=down"},
	} {
		if got, err := pingAddress(tc.raw, tc.ok); err != nil || got != tc.want {
			t.Errorf("%s, %v: %s %v", tc.raw, tc.ok, got, err)
		}
	}
	if _, err := pingAddress("https://tok3n:%zz", true); err == nil || strings.Contains(err.Error(), "tok3n") {
		t.Error(err)
	}
}

func TestPing(t *testing.T) {
	good := newServer(t, nil)
	broken := newServer(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(404) })
	moved := newServer(t, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, good.URL, 302) })
	closed := httptest.NewServer(nil)
	closed.Close()
	ns := []model.Notify{
		{Webhook: good.URL + "/not-a-ping"},
		{Ping: broken.URL + "/tok3n"},
		{Ping: moved.URL + "/tok3n"},
		{Ping: closed.URL + "/tok3n"},
		{Ping: good.URL + "/id"},
	}
	err := Ping(context.Background(), ns, false)
	if err == nil {
		t.Fatal("no error")
	}
	if want := []string{
		"notification 2 (ping): the server answered with HTTP status 404",
		"notification 3 (ping): the server answered with HTTP status 302",
		"notification 4 (ping): could not connect",
	}; !slices.Equal(strings.Split(err.Error(), "\n"), want) {
		t.Errorf("got\n%s", err)
	}
	if err := Ping(context.Background(), ns[4:], true); err != nil {
		t.Error(err)
	}
	var paths []string
	for _, r := range good.reqs {
		paths = append(paths, r.Method+" "+r.URL.Path)
	}
	if !slices.Equal(paths, []string{"GET /id/fail", "GET /id"}) {
		t.Error(paths)
	}
	// Results are not for ping targets.
	if err := Send(context.Background(), ns[4:], res(model.Fail)); err != nil || len(good.reqs) != 2 {
		t.Error(err, len(good.reqs))
	}
}
