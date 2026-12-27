package engine

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kinryulabs/undisaster/internal/model"
)

const (
	maxBody            = 1 << 20
	defaultHTTPTimeout = 60 * time.Second
	httpMargin         = 500 * time.Millisecond // to bring the answer back out
	statusPrefix       = "undisaster-status "
)

var headerRe = regexp.MustCompile("^[A-Za-z0-9!#$%&'*+.^_`|~-]+$")

// HTTP implements model.Engine. Redirects are not followed, the body is cut at
// 1 MiB, and certificates are not verified: a restored app's certificate never
// matches its service name. Status and Contains are left to the caller.
func (c *cli) HTTP(ctx context.Context, runID string, p model.HTTPProbe) (int, string, error) {
	if _, err := curlConfig(p, 0); err != nil {
		return 0, "", err
	}
	id, err := c.helper(ctx, runID)
	if err != nil {
		return 0, "", fmt.Errorf("http probe helper: %w: %w", model.ErrEngine, err)
	}
	// Counted from here, since the first probe also starts the helper. Curl gives up
	// by itself: killing the client would leave it running in the helper.
	timeout := defaultHTTPTimeout
	if d, ok := ctx.Deadline(); ok {
		timeout = time.Until(d) - httpMargin
	}
	conf, err := curlConfig(p, timeout)
	if err != nil {
		return 0, "", err
	}
	script := fmt.Sprintf("curl -q -K - | head -c %d", maxBody)
	out, errOut, err := c.runBoth(ctx, nil, []byte(conf), execArgs(id, []string{"sh", "-c", script}, true)...)
	if ctx.Err() != nil {
		return 0, "", ctx.Err()
	}
	status, perr := parseStatus(errOut, len(out))
	if perr != nil {
		if errors.Is(perr, errNoStatus) {
			c.mu.Lock()
			delete(c.helpers, runID)
			c.mu.Unlock()
			return 0, "", fmt.Errorf("http probe: %w: %w: %v %s", model.ErrEngine, perr, err, tail(errOut, stderrTail))
		}
		return 0, "", perr
	}
	return status, out, nil
}

// curlConfig is fed to curl on stdin, which keeps the URL and headers out of the
// process list.
func curlConfig(p model.HTTPProbe, timeout time.Duration) (string, error) {
	u, err := url.Parse(p.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", errors.New("http probe: the URL must look like http://service:port/path")
	}
	secs := max(timeout.Seconds(), 0.5)
	var b strings.Builder
	b.WriteString("silent\ninsecure\ngloboff\nnoproxy = \"*\"\nproto = \"=http,https\"\nconnect-timeout = 10\n")
	fmt.Fprintf(&b, "max-time = %.1f\n", secs)
	fmt.Fprintf(&b, "write-out = \"%%{stderr}\\n%s%%{http_code} %%{exitcode} %%{errormsg}\"\n", statusPrefix)
	q, err := curlQuote(p.URL)
	if err != nil {
		return "", errors.New("http probe: the URL contains a control character")
	}
	b.WriteString("url = " + q + "\n")
	names := make([]string, 0, len(p.Headers))
	for k := range p.Headers {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		// Also rules out "@", which would make curl read a file.
		if !headerRe.MatchString(k) {
			return "", fmt.Errorf("http probe: bad header name %q", k)
		}
		line := k + ": " + p.Headers[k]
		if strings.TrimSpace(p.Headers[k]) == "" {
			line = k + ";" // curl's form for an empty header
		}
		q, err := curlQuote(line)
		if err != nil {
			return "", fmt.Errorf("http probe: header %s contains a control character", k)
		}
		b.WriteString("header = " + q + "\n")
	}
	return b.String(), nil
}

func curlQuote(s string) (string, error) {
	for _, r := range s {
		if (r < 0x20 && r != '\t') || r == 0x7f {
			return "", errors.New("control character")
		}
	}
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\t", `\t`).Replace(s) + `"`, nil
}

var errNoStatus = errors.New("the helper gave no result")

func parseStatus(stderr string, bodyLen int) (int, error) {
	i := strings.LastIndex(stderr, statusPrefix)
	if i < 0 {
		return 0, errNoStatus
	}
	f := strings.SplitN(strings.TrimSpace(stderr[i+len(statusPrefix):]), " ", 3)
	if len(f) < 2 {
		return 0, errNoStatus
	}
	status, err1 := strconv.Atoi(f[0])
	exit, err2 := strconv.Atoi(f[1])
	if err1 != nil || err2 != nil {
		return 0, errNoStatus
	}
	// 23 is a write error: head closed the pipe because the body hit the limit.
	if status > 0 && (exit == 0 || (exit == 23 && bodyLen >= maxBody)) {
		return status, nil
	}
	msg := "no answer"
	if len(f) == 3 {
		msg = tail(f[2], 200)
	}
	return 0, fmt.Errorf("http probe: %s (curl %d)", msg, exit)
}

// helper returns the run's probe container, starting it on first use.
func (c *cli) helper(ctx context.Context, runID string) (string, error) {
	if !runIDRe.MatchString(runID) {
		return "", fmt.Errorf("bad run ID %q", runID)
	}
	defer c.lockRun(runID)()
	c.mu.Lock()
	id := c.helpers[runID]
	c.mu.Unlock()
	if id != "" {
		return id, nil
	}
	keep := func(id string) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.helpers[runID] = id
	}
	name := c.helperName(runID)
	if up, err := c.Running(ctx, name); err == nil && up {
		keep(name)
		return name, nil
	}
	// An earlier probe may have run out of time while creating it.
	if err := c.remove(ctx, "container", name, runID); err != nil {
		return "", err
	}
	if err := c.ensureNetwork(ctx, runID); err != nil {
		return "", err
	}
	ref, err := c.localImage(ctx, helperImage)
	if err != nil {
		return "", err
	}
	id, err = c.launch(ctx, runID, c.helperArgs(runID, ref), nil, nil)
	if err != nil {
		return "", err
	}
	keep(id)
	return id, nil
}

func (c *cli) helperArgs(runID, ref string) []string {
	return append(c.createArgs(runID, c.helperName(runID), "undisaster-probe"),
		"--read-only", "--entrypoint=sleep", ref, "2147483647")
}
