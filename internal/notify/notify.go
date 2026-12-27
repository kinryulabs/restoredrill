// Package notify tells people how a drill went.
package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/kinryulabs/undisaster/internal/model"
)

var timeout = 15 * time.Second // a variable for tests

// Following a redirect would turn the POST into a GET and lose the message without
// an error, so a redirect counts as a failure.
var client = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// Send delivers r to every target that wants it, all at once, and joins the errors.
// Errors name targets by position only: addresses and commands often hold tokens.
func Send(ctx context.Context, ns []model.Notify, r model.Result) error {
	body, err := json.Marshal(r)
	if err != nil {
		return err
	}
	type target struct {
		label string
		send  func(context.Context) error
	}
	var targets []target
	var errs []error
	for i, n := range ns {
		if n.Ping != "" {
			continue
		}
		switch n.On {
		case "", "failure":
			if r.Status == model.Pass {
				continue
			}
		case "always":
		default:
			errs = append(errs, fmt.Errorf("notification %d: \"on\" must be failure or always", i+1))
			continue
		}
		add := func(kind string, send func(context.Context) error) {
			targets = append(targets, target{fmt.Sprintf("notification %d (%s)", i+1, kind), send})
		}
		if n.Webhook != "" {
			add("webhook", func(ctx context.Context) error {
				return post(ctx, n.Webhook, body, map[string]string{"Content-Type": "application/json"})
			})
		}
		if n.Ntfy != "" {
			add("ntfy", func(ctx context.Context) error { return post(ctx, n.Ntfy, []byte(message(r)), ntfyHeaders(r)) })
		}
		if len(n.Command) > 0 {
			add("command", func(ctx context.Context) error { return run(ctx, n.Command, body) })
		}
		if n.Webhook == "" && n.Ntfy == "" && len(n.Command) == 0 {
			errs = append(errs, fmt.Errorf("notification %d: no webhook, ntfy or command is set", i+1))
		}
	}

	results := make([]error, len(targets))
	var wg sync.WaitGroup
	for i, t := range targets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			if err := t.send(ctx); err != nil {
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					err = errors.New("took too long")
				} else if ctx.Err() != nil {
					err = errors.New("was stopped")
				}
				results[i] = fmt.Errorf("%s: %w", t.label, err)
			}
		}()
	}
	wg.Wait()
	return errors.Join(append(errs, results...)...)
}

// Ping tells every ping target that a whole run has ended, and whether all was well.
func Ping(ctx context.Context, ns []model.Notify, ok bool) error {
	var errs []error
	for i, n := range ns {
		if n.Ping == "" {
			continue
		}
		tctx, cancel := context.WithTimeout(ctx, timeout)
		address, err := pingAddress(n.Ping, ok)
		if err == nil {
			err = send(tctx, http.MethodGet, address, nil, nil)
		}
		cancel()
		if err != nil {
			errs = append(errs, fmt.Errorf("notification %d (ping): %w", i+1, err))
		}
	}
	return errors.Join(errs...)
}

// pingAddress is where to report. healthchecks.io and those like it take failures at
// /fail; Uptime Kuma's push monitors take a status.
func pingAddress(raw string, ok bool) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("the address is not a valid URL")
	}
	kuma := strings.Contains(u.Path, "/api/push/")
	switch {
	case kuma:
		q := u.Query()
		q.Set("status", map[bool]string{true: "up", false: "down"}[ok])
		q.Set("msg", map[bool]string{true: "OK", false: "a drill did not pass"}[ok])
		u.RawQuery = q.Encode()
	case !ok:
		u = u.JoinPath("fail")
	}
	return u.String(), nil
}

func post(ctx context.Context, address string, body []byte, headers map[string]string) error {
	return send(ctx, http.MethodPost, address, body, headers)
}

func send(ctx context.Context, method, address string, body []byte, headers map[string]string) error {
	// The errors of net/http contain the URL, so none of them is passed on.
	req, err := http.NewRequestWithContext(ctx, method, address, bytes.NewReader(body))
	if err != nil {
		return errors.New("the address is not a valid URL")
	}
	if (req.URL.Scheme != "http" && req.URL.Scheme != "https") || req.URL.Host == "" {
		return errors.New("the address must start with http:// or https://")
	}
	req.Header.Set("User-Agent", "undisaster")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("could not connect")
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("the server answered with HTTP status %d", resp.StatusCode)
	}
	return nil
}

func run(ctx context.Context, argv []string, stdin []byte) error {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stdin = bytes.NewReader(stdin)
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &exit):
		return errors.New(exit.String()) // "exit status 1"
	}
	return errors.New("could not be run")
}

func ntfyHeaders(r model.Result) map[string]string {
	title, tag, priority := "Backup drill passed", "white_check_mark", "default"
	switch r.Status {
	case model.Fail:
		title, tag, priority = "Backup would not come back", "x", "high"
	case model.Error:
		title, tag = "Backup drill could not be carried out", "warning"
	}
	// ntfy decodes RFC 2047, which header values need beyond ASCII.
	title = mime.QEncoding.Encode("utf-8", oneLine(title+": "+r.Drill))
	return map[string]string{"Title": title, "Tags": tag, "Priority": priority, "Content-Type": "text/plain; charset=utf-8"}
}

func message(r model.Result) string {
	var b strings.Builder
	b.WriteString(oneLine(r.Summary))
	for _, c := range r.Checks {
		if c.Status != model.Pass {
			fmt.Fprintf(&b, "\n%s: %s: %s", c.Status, oneLine(c.Name), oneLine(c.Detail))
		}
	}
	// ntfy turns messages over 4 KB into attachments.
	s := b.String()
	if len(s) > 3500 {
		s = strings.ToValidUTF8(s[:3500], "") + "…"
	}
	return s
}

func oneLine(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(s, "?"))
}
