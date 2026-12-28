package notify

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"slices"
	"strings"
	"time"

	"github.com/kinryulabs/undisaster/internal/model"
)

// Variables for tests. No roots means those of the system.
var (
	roots   *x509.CertPool
	tlsPort = "465" // TLS from the start; STARTTLS on all others
)

// email sends r through a mail server. The password only ever goes over TLS with a
// certificate that was checked. Errors keep the server's words to themselves, since
// those often repeat an address.
func email(ctx context.Context, n model.Notify, r model.Result) error {
	from, err := mail.ParseAddress(n.From)
	if err != nil {
		return errors.New("from is not an email address")
	}
	to, err := mail.ParseAddressList(n.Email)
	if err != nil {
		return errors.New("email is not an email address")
	}
	host, port, err := net.SplitHostPort(n.SMTP)
	if err != nil {
		return errors.New("smtp must be a host and a port")
	}
	password := ""
	if n.User != "" {
		if password, err = readSecret(n.PasswordFile, "password_file"); err != nil {
			return err
		}
	}

	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", n.SMTP)
	if err != nil {
		return errors.New("could not connect")
	}
	defer conn.Close()
	// net/smtp knows no contexts. Closing the connection ends whatever it waits for.
	defer context.AfterFunc(ctx, func() { conn.Close() })()

	secure := &tls.Config{ServerName: host, RootCAs: roots, MinVersion: tls.VersionTLS12}
	if port == tlsPort {
		t := tls.Client(conn, secure)
		if err := t.HandshakeContext(ctx); err != nil {
			return noTLS(err)
		}
		conn = t
	}
	c, err := smtp.NewClient(conn, host)
	if err != nil {
		return refused("the connection", err)
	}
	if err := c.Hello("localhost"); err != nil {
		return refused("the greeting", err)
	}
	if port != tlsPort {
		offered, _ := c.Extension("STARTTLS")
		switch {
		case offered && (n.User != "" || !isLoopback(conn)):
			// The certificate of a mail server on this machine is rarely a valid one.
			if err := c.StartTLS(secure); err != nil {
				return noTLS(err)
			}
		case n.User != "":
			return errors.New("the mail server offers no encryption (STARTTLS), so the password was not sent")
		}
	}
	if n.User != "" {
		if _, encrypted := c.TLSConnectionState(); !encrypted {
			return errors.New("the connection is not encrypted, so the password was not sent")
		}
		if err := c.Auth(&login{user: n.User, password: password, host: host}); err != nil {
			return refused("user and password", err)
		}
	}

	if err := c.Mail(from.Address); err != nil {
		return refused("the sender", err)
	}
	// One dead address must not keep the news from the others.
	var bad error
	accepted := 0
	for _, a := range to {
		if err := c.Rcpt(a.Address); err != nil {
			bad = refused("a recipient", err)
			continue
		}
		accepted++
	}
	if accepted == 0 {
		return bad
	}
	w, err := c.Data()
	if err != nil {
		return refused("the message", err)
	}
	if _, err := w.Write(mailText(from, to, r, time.Now())); err != nil {
		return refused("the message", err)
	}
	if err := w.Close(); err != nil {
		return refused("the message", err)
	}
	_ = c.Quit() // the message is accepted by now
	return bad
}

func mailText(from *mail.Address, to []*mail.Address, r model.Result, now time.Time) []byte {
	var b strings.Builder
	header := func(name, value string) { fmt.Fprintf(&b, "%s: %s\r\n", name, value) }
	var names []string
	for _, a := range to {
		names = append(names, a.String())
	}
	header("From", from.String())
	header("To", strings.Join(names, ",\r\n "))
	subject := mime.QEncoding.Encode("utf-8", title(r)+": "+drillName(r))
	header("Subject", strings.ReplaceAll(subject, "?= =?", "?=\r\n =?")) // lines have a limit
	header("Date", now.Format(time.RFC1123Z))
	header("Message-ID", "<"+rand.Text()+from.Address[strings.LastIndexByte(from.Address, '@'):]+">")
	header("Auto-Submitted", "auto-generated")
	header("MIME-Version", "1.0")
	header("Content-Type", "text/plain; charset=utf-8")
	header("Content-Transfer-Encoding", "quoted-printable")
	b.WriteString("\r\n")
	q := quotedprintable.NewWriter(&b)
	_, _ = q.Write([]byte(noLinks(message(r)) + "\n"))
	_ = q.Close()
	return []byte(b.String())
}

func refused(what string, err error) error {
	var answer *textproto.Error
	if errors.As(err, &answer) {
		return fmt.Errorf("the mail server refused %s (code %d)", what, answer.Code)
	}
	if errors.Is(err, errNoLogin) {
		return errNoLogin
	}
	return errors.New("the connection to the mail server broke off")
}

func noTLS(err error) error {
	var cert *tls.CertificateVerificationError
	if errors.As(err, &cert) {
		return errors.New("the certificate of the mail server is not valid for the name in smtp")
	}
	return errors.New("no encrypted connection to the mail server could be made")
}

func isLoopback(c net.Conn) bool {
	a, ok := c.RemoteAddr().(*net.TCPAddr)
	return ok && a.IP.IsLoopback()
}

var errNoLogin = errors.New("the mail server offers no login by password (PLAIN or LOGIN)")

// login is PLAIN, or LOGIN for servers that have only that.
type login struct {
	user, password, host string
	plain                smtp.Auth
	step                 int
}

func (l *login) Start(s *smtp.ServerInfo) (string, []byte, error) {
	if !s.TLS {
		return "", nil, errors.New("not encrypted")
	}
	has := func(name string) bool {
		return slices.ContainsFunc(s.Auth, func(m string) bool { return strings.EqualFold(m, name) })
	}
	switch {
	case has("PLAIN"):
		l.plain = smtp.PlainAuth("", l.user, l.password, l.host)
		return l.plain.Start(s)
	case has("LOGIN"):
		return "LOGIN", nil, nil
	}
	return "", nil, errNoLogin
}

func (l *login) Next(fromServer []byte, more bool) ([]byte, error) {
	if l.plain != nil {
		return l.plain.Next(fromServer, more)
	}
	if !more {
		return nil, nil
	}
	l.step++
	switch l.step { // servers word their questions differently, but ask in this order
	case 1:
		return []byte(l.user), nil
	case 2:
		return []byte(l.password), nil
	}
	return nil, errors.New("unexpected question")
}
