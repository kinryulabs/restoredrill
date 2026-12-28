package notify

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/url"
	"os"
	"regexp"
	"strings"
	"unicode/utf16"

	"github.com/kinryulabs/undisaster/internal/model"
)

// File names from a backup must not mention people, format the message or become links.
// Discord, Slack and Telegram leave text alone inside a code block, so it goes there.

var telegramAPI = "https://api.telegram.org" // a variable for tests

func discord(ctx context.Context, n model.Notify, r model.Result) error {
	u, err := withToken(n.Discord, n.TokenFile)
	if err != nil {
		return err
	}
	q := u.Query()
	q.Set("wait", "true") // otherwise a message that was not kept is no error
	u.RawQuery = q.Encode()
	head := icon(r) + " **" + title(r) + ":** `" + noTicks(drillName(r)) + "`\n```\n"
	const tail = "\n```"
	body := shorten(noTicks(message(r)), 2000-width(head)-width(tail), utf16.RuneLen)
	return postJSON(ctx, u.String(), map[string]any{
		"content":          head + body + tail,
		"allowed_mentions": map[string]any{"parse": []string{}},
		"flags":            1 << 2, // SUPPRESS_EMBEDS: no link previews
	}, map[string]string{
		// Discord asks for this form and may block others.
		"User-Agent": "DiscordBot (https://github.com/kinryulabs/undisaster, 1)",
	})
}

func slack(ctx context.Context, n model.Notify, r model.Result) error {
	u, err := withToken(n.Slack, n.TokenFile)
	if err != nil {
		return err
	}
	escape := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace
	return postJSON(ctx, u.String(), map[string]any{
		"text":         icon(r) + " *" + title(r) + ":* `" + escape(noTicks(drillName(r))) + "`\n```\n" + escape(noTicks(message(r))) + "\n```",
		"parse":        "none",
		"link_names":   false,
		"unfurl_links": false,
		"unfurl_media": false,
	}, nil)
}

var telegramToken = regexp.MustCompile(`^[0-9]+:[A-Za-z0-9_-]+$`)

func telegram(ctx context.Context, n model.Notify, r model.Result) error {
	token, err := readToken(n.TokenFile)
	if err != nil {
		return err
	}
	if !telegramToken.MatchString(token) {
		return errors.New("token_file does not hold a bot token, which looks like 123456:ABC-def")
	}
	// No parse_mode, so that nothing in the text is markup. Offsets count UTF-16 units.
	first := icon(r) + " " + title(r) + ": " + drillName(r)
	body := message(r) // well within the 4096 characters Telegram takes
	return postJSON(ctx, telegramAPI+"/bot"+token+"/sendMessage", map[string]any{
		"chat_id": n.Telegram,
		"text":    first + "\n" + body,
		"entities": []map[string]any{
			{"type": "bold", "offset": 0, "length": width(first)},
			{"type": "pre", "offset": width(first) + 1, "length": width(body)},
		},
		"link_preview_options": map[string]any{"is_disabled": true},
	}, nil)
}

func gotify(ctx context.Context, n model.Notify, r model.Result) error {
	token, err := readToken(n.TokenFile)
	if err != nil {
		return err
	}
	u, err := url.Parse(n.Gotify)
	if err != nil {
		return errors.New("the address is not a valid URL")
	}
	priority := 5
	switch r.Status {
	case model.Pass:
		priority = 2
	case model.Fail:
		priority = 8
	}
	return postJSON(ctx, u.JoinPath("message").String(), map[string]any{
		"title":    title(r) + ": " + drillName(r),
		"message":  noLinks(message(r)),
		"priority": priority,
		"extras":   map[string]any{"client::display": map[string]any{"contentType": "text/plain"}},
	}, map[string]string{"X-Gotify-Key": token})
}

func postJSON(ctx context.Context, address string, v any, headers map[string]string) error {
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	h := map[string]string{"Content-Type": "application/json"}
	for k, v := range headers {
		h[k] = v
	}
	return post(ctx, address, body, h)
}

// withToken adds the last part of an address, which is its secret, from a file.
func withToken(address, file string) (*url.URL, error) {
	u, err := url.Parse(address)
	if err != nil {
		return nil, errors.New("the address is not a valid URL")
	}
	if file == "" {
		return u, nil
	}
	token, err := readToken(file)
	if err != nil {
		return nil, err
	}
	return u.JoinPath(url.PathEscape(token)), nil
}

func readToken(file string) (string, error) {
	s, err := readSecret(file, "token_file")
	if err != nil {
		return "", err
	}
	s = strings.TrimSpace(s)
	if strings.ContainsFunc(s, func(r rune) bool { return r <= ' ' || r > '~' || r == '/' }) {
		return "", errors.New("token_file must hold only the token")
	}
	return s, nil
}

// readSecret returns what is in a file, without the line end. Its errors do not name the
// file, as no error here names anything from the config.
func readSecret(file, setting string) (string, error) {
	b, err := os.ReadFile(file)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "", errors.New(setting + " does not exist")
	case errors.Is(err, fs.ErrPermission):
		return "", errors.New(setting + " may not be read by this user")
	case err != nil:
		return "", errors.New(setting + " cannot be read")
	}
	s := strings.TrimRight(string(b), "\r\n")
	if strings.TrimSpace(s) == "" {
		return "", errors.New(setting + " is empty")
	}
	return s, nil
}

func icon(r model.Result) string {
	switch r.Status {
	case model.Fail:
		return "❌"
	case model.Error:
		return "⚠️"
	}
	return "✅"
}

func drillName(r model.Result) string {
	return shorten(oneLine(r.Drill), 100, utf16.RuneLen)
}

func noTicks(s string) string { return strings.ReplaceAll(s, "`", "'") }

// noLinks is for where nothing can stop an app from making a link out of an address.
func noLinks(s string) string {
	s = bareWeb.ReplaceAllString(strings.ReplaceAll(s, "://", "[:]//"), "$1[.]")
	return strings.ReplaceAll(bareHost.ReplaceAllString(s, "[.]$1"), "@", "[at]")
}

// bareHost is the dot in evil.example.com, but not the one in photo.jpg or 1.5.
var bareHost = regexp.MustCompile(`(?i)\.([a-z][a-z0-9-]*\.[a-z])`)
var bareWeb = regexp.MustCompile(`(?i)\b(www)\.`)

// width is the length in UTF-16 units, which is never less than in characters.
func width(s string) int { return len(utf16.Encode([]rune(s))) }
