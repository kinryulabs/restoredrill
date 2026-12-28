package notify

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"io"
	"math/big"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kinryulabs/undisaster/internal/model"
)

// mailServer speaks just enough SMTP. Its answers can be changed by command.
type mailServer struct {
	addr     string
	implicit bool              // TLS from the start
	features []string          // announced after EHLO
	answers  map[string]string // by the start of a line, in place of the usual answer
	cert     tls.Certificate

	mu    sync.Mutex
	lines []string // what clients sent, with "tls:" before what came encrypted
	data  string
}

func (m *mailServer) start(t *testing.T) *mailServer {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		DNSNames: []string{"localhost"}, IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, ca, ca, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	m.cert = tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	old := roots
	roots = x509.NewCertPool()
	roots.AddCert(parsed)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	t.Cleanup(func() { roots = old; l.Close(); wg.Wait() })
	m.addr = "localhost:" + l.Addr().(*net.TCPAddr).AddrPort().String()[len("127.0.0.1:"):]
	wg.Go(func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			wg.Go(func() { m.serve(c) })
		}
	})
	return m
}

func (m *mailServer) serve(c net.Conn) {
	defer func() { c.Close() }()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	secure := ""
	upgrade := func() {
		c = tls.Server(c, &tls.Config{Certificates: []tls.Certificate{m.cert}})
		secure = "tls:"
	}
	if m.implicit {
		upgrade()
	}
	in := bufio.NewReader(c)
	say := func(s string) { _, _ = io.WriteString(c, s+"\r\n") }
	say("220 hello")
	for {
		line, err := in.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimSpace(line)
		m.mu.Lock()
		m.lines = append(m.lines, secure+line)
		m.mu.Unlock()
		answer := "250 ok"
		for start, a := range m.answers {
			if strings.HasPrefix(line, start) {
				answer = a
			}
		}
		switch verb, _, _ := strings.Cut(line, " "); {
		case answer != "250 ok":
			say(answer)
		case verb == "EHLO":
			say("250-hello")
			for _, f := range m.features {
				say("250-" + f)
			}
			say("250 8BITMIME")
		case verb == "STARTTLS":
			say("220 go")
			upgrade()
			in = bufio.NewReader(c)
		case strings.HasPrefix(line, "AUTH PLAIN"):
			say("235 welcome")
		case line == "AUTH LOGIN":
			var got []string
			for _, q := range []string{"Username:", "Password:"} {
				say("334 " + base64.StdEncoding.EncodeToString([]byte(q)))
				l, _ := in.ReadString('\n')
				b, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(l))
				got = append(got, string(b))
			}
			m.mu.Lock()
			m.lines = append(m.lines, secure+strings.Join(got, "/"))
			m.mu.Unlock()
			say("235 welcome")
		case verb == "DATA":
			say("354 go")
			var b strings.Builder
			for {
				l, err := in.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
				b.WriteString(strings.TrimPrefix(l, "."))
			}
			m.mu.Lock()
			m.data = b.String()
			m.mu.Unlock()
			say("250 queued")
		case verb == "QUIT":
			say("221 bye")
			return
		default:
			say(answer)
		}
	}
}

// seen is what the server was sent.
func (m *mailServer) seen() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return strings.Join(m.lines, "\n")
}

func (m *mailServer) send(t *testing.T, password string, r model.Result) error {
	t.Helper()
	n := model.Notify{Email: "Me <me@example.org>, you@example.org", From: "Backups <backup@example.org>", SMTP: m.addr}
	if password != "" {
		n.User, n.PasswordFile = "us3r", secret(t, password+"\n")
	}
	return Send(context.Background(), []model.Notify{n}, r)
}

func TestEmail(t *testing.T) {
	m := (&mailServer{features: []string{"STARTTLS", "AUTH PLAIN LOGIN"}}).start(t)
	r := nastyResult(model.Fail)
	r.Drill = strings.Repeat("é", 200)
	r.Checks = append(r.Checks, model.CheckResult{Name: "Long", Status: model.Fail, Detail: "\n.\nMAIL FROM:<x> " + strings.Repeat("y", 2000)})
	if err := m.send(t, "pass word", r); err != nil {
		t.Fatal(err)
	}
	want := "EHLO localhost\nSTARTTLS\ntls:EHLO localhost\ntls:AUTH PLAIN " +
		base64.StdEncoding.EncodeToString([]byte("\x00us3r\x00pass word")) +
		"\ntls:MAIL FROM:<backup@example.org> BODY=8BITMIME\ntls:RCPT TO:<me@example.org>\ntls:RCPT TO:<you@example.org>\ntls:DATA\ntls:QUIT"
	if got := m.seen(); got != want {
		t.Errorf("got\n%s", got)
	}
	for _, l := range strings.Split(m.data, "\r\n") {
		if len(l) > 100 || strings.ContainsAny(l, "\r\n") {
			t.Errorf("a line of %d bytes: %q", len(l), l)
		}
	}
	msg, err := mail.ReadMessage(strings.NewReader(m.data))
	if err != nil {
		t.Fatal(err)
	}
	subject, err := new(mime.WordDecoder).DecodeHeader(msg.Header.Get("Subject"))
	if err != nil || subject != "Backup would not come back: "+strings.Repeat("é", 99)+"…" {
		t.Errorf("%q %v", subject, err)
	}
	if to, err := msg.Header.AddressList("To"); err != nil || len(to) != 2 {
		t.Error(to, err)
	}
	if _, err := msg.Header.Date(); err != nil {
		t.Error(err)
	}
	if id := msg.Header.Get("Message-ID"); !strings.HasSuffix(id, "@example.org>") {
		t.Error(id)
	}
	body, err := io.ReadAll(quotedprintable.NewReader(msg.Body))
	if got := strings.ReplaceAll(string(body), "\r\n", "\n"); err != nil || got != noLinks(message(r))+"\n" {
		t.Errorf("%v %q", err, got)
	}
}

func TestEmailLogin(t *testing.T) {
	m := (&mailServer{features: []string{"STARTTLS", "AUTH LOGIN"}}).start(t)
	if err := m.send(t, "p4ss", res(model.Fail)); err != nil {
		t.Fatal(err)
	}
	if got := m.seen(); !strings.Contains(got, "\ntls:us3r/p4ss\n") {
		t.Errorf("got\n%s", got)
	}
}

// Port 465 cannot be had in a test, so another stands in for it.
func TestEmailImplicitTLS(t *testing.T) {
	m := (&mailServer{implicit: true, features: []string{"AUTH PLAIN"}}).start(t)
	defer func(p string) { tlsPort = p }(tlsPort)
	_, tlsPort, _ = net.SplitHostPort(m.addr)
	if err := m.send(t, "p4ss", res(model.Fail)); err != nil {
		t.Fatal(err)
	}
	if got := m.seen(); !strings.HasPrefix(got, "tls:EHLO localhost\ntls:AUTH PLAIN ") {
		t.Errorf("got\n%s", got)
	}
	roots = x509.NewCertPool()
	if err := m.send(t, "p4ss", res(model.Fail)); err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Error(err)
	}
}

// Without a password, a mail server on this machine is used as it is.
func TestEmailWithoutPassword(t *testing.T) {
	m := (&mailServer{features: []string{"STARTTLS", "AUTH PLAIN"}}).start(t)
	roots = x509.NewCertPool()
	if err := m.send(t, "", res(model.Fail)); err != nil {
		t.Fatal(err)
	}
	if got := m.seen(); strings.Contains(got, "AUTH") || strings.Contains(got, "tls:") || !strings.Contains(m.data, "Subject: ") {
		t.Errorf("got\n%s", got)
	}
}

func TestEmailPasswordNeedsTLS(t *testing.T) {
	plain := (&mailServer{features: []string{"AUTH PLAIN LOGIN"}}).start(t)
	if err := plain.send(t, "p4ss", res(model.Fail)); err == nil || !strings.Contains(err.Error(), "offers no encryption") {
		t.Error(err)
	}
	stranger := (&mailServer{features: []string{"STARTTLS", "AUTH PLAIN LOGIN"}}).start(t)
	roots = x509.NewCertPool()
	if err := stranger.send(t, "p4ss", res(model.Fail)); err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Error(err)
	}
	for _, m := range []*mailServer{plain, stranger} {
		if got := m.seen(); strings.Contains(got, "AUTH") || strings.Contains(got, "MAIL") {
			t.Errorf("got\n%s", got)
		}
	}
}

func TestEmailErrors(t *testing.T) {
	tls := []string{"STARTTLS", "AUTH PLAIN"}
	for _, tc := range []struct {
		features []string
		answers  map[string]string
		want     string
		sent     bool
	}{
		{tls, map[string]string{"AUTH": "535 us3r at tok3n is unknown"}, "refused user and password (code 535)", false},
		{tls, map[string]string{"STARTTLS": "454 tok3n"}, "no encrypted connection", false},
		{[]string{"STARTTLS", "AUTH XOAUTH2"}, nil, "offers no login by password", false},
		{tls, map[string]string{"MAIL": "550 tok3n"}, "refused the sender (code 550)", false},
		{tls, map[string]string{"RCPT": "550 tok3n"}, "refused a recipient (code 550)", false},
		{tls, map[string]string{"RCPT TO:<me@": "550 tok3n"}, "refused a recipient (code 550)", true},
		{tls, map[string]string{"DATA": "554 tok3n"}, "refused the message (code 554)", false},
	} {
		m := (&mailServer{features: tc.features, answers: tc.answers}).start(t)
		err := m.send(t, "p4ss", res(model.Fail))
		if err == nil || !strings.HasPrefix(err.Error(), "notification 1 (email): ") || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: %v", tc.answers, err)
			continue
		}
		for _, private := range []string{"tok3n", "example.org", "us3r", "p4ss", "localhost", "127.0.0.1"} {
			if strings.Contains(err.Error(), private) {
				t.Errorf("shows %q: %v", private, err)
			}
		}
		if sent := m.data != ""; sent != tc.sent {
			t.Errorf("%v: sent is %v", tc.answers, sent)
		}
	}
}

func TestEmailTimeout(t *testing.T) {
	defer func(d time.Duration) { timeout = d }(timeout)
	timeout = 100 * time.Millisecond
	l, err := net.Listen("tcp", "127.0.0.1:0") // connects, and never says a word
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	began := time.Now()
	err = (&mailServer{addr: l.Addr().String()}).send(t, "", res(model.Fail))
	if err == nil || !strings.Contains(err.Error(), "took too long") || time.Since(began) > 5*time.Second {
		t.Error(err, time.Since(began))
	}
}
