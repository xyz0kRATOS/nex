package notify

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"strconv"
	"strings"
	"time"

	"github.com/xyz0kRATOS/nex/internal/config"
)

// sendEmail delivers ev over SMTP. smtp_tls "starttls" (default) upgrades
// the connection and fails if the server can't; "tls" connects with
// implicit TLS (port 465); "none" sends in plaintext, where net/smtp refuses
// to send a password unless the server is on localhost.
func sendEmail(ctx context.Context, ch config.ChannelConfig, ev Event, now time.Time) error {
	mode := ch.SMTPTLS
	if mode == "" {
		mode = "starttls"
	}
	port := ch.SMTPPort
	if port == 0 {
		port = map[string]int{"starttls": 587, "tls": 465, "none": 25}[mode]
	}
	from, err := mail.ParseAddress(ch.From)
	if err != nil {
		return &permanentError{errors.New("invalid from address")}
	}
	var rcpts []string
	for _, t := range ch.To {
		a, err := mail.ParseAddress(t)
		if err != nil {
			return &permanentError{fmt.Errorf("invalid recipient %q", t)}
		}
		rcpts = append(rcpts, a.Address)
	}

	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(ch.SMTPHost, strconv.Itoa(port)))
	if err != nil {
		return fmt.Errorf("smtp connect: %w", err)
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	tlsCfg := &tls.Config{ServerName: ch.SMTPHost, MinVersion: tls.VersionTLS12}
	if mode == "tls" {
		conn = tls.Client(conn, tlsCfg)
	}
	c, err := smtp.NewClient(conn, ch.SMTPHost)
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("smtp: %w", err)
	}
	defer c.Close()
	if mode == "starttls" {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return &permanentError{errors.New("smtp server does not offer STARTTLS (set smtp_tls: tls or none)")}
		}
		if err := c.StartTLS(tlsCfg); err != nil {
			return fmt.Errorf("smtp starttls: %w", err)
		}
	}
	if ch.Username != "" {
		if err := c.Auth(smtp.PlainAuth("", ch.Username, ch.Password, ch.SMTPHost)); err != nil {
			return &permanentError{fmt.Errorf("smtp auth: %w", err)}
		}
	}
	if err := c.Mail(from.Address); err != nil {
		return fmt.Errorf("smtp MAIL FROM: %w", err)
	}
	for _, r := range rcpts {
		if err := c.Rcpt(r); err != nil {
			return fmt.Errorf("smtp RCPT TO: %w", err)
		}
	}
	w, err := c.Data()
	if err != nil {
		return fmt.Errorf("smtp DATA: %w", err)
	}
	if _, err := w.Write(emailMessage(from, ch.To, ev, now)); err != nil {
		return fmt.Errorf("smtp write: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("smtp: %w", err)
	}
	return c.Quit()
}

// headerSafe removes line breaks so values can't inject headers.
func headerSafe(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' {
			return ' '
		}
		return r
	}, s)
}

// emailMessage renders a plain-text RFC 5322 message.
func emailMessage(from *mail.Address, to []string, ev Event, now time.Time) []byte {
	var id [12]byte
	_, _ = rand.Read(id[:])
	host := "nex"
	if _, h, ok := strings.Cut(from.Address, "@"); ok {
		host = h
	}
	var b bytes.Buffer
	hdr := func(k, v string) { b.WriteString(k + ": " + headerSafe(v) + "\r\n") }
	hdr("From", from.String())
	hdr("To", strings.Join(to, ", "))
	hdr("Subject", mime.QEncoding.Encode("utf-8", headerSafe("[nex] "+truncate(ev.heading(), 200))))
	hdr("Date", now.Format(time.RFC1123Z))
	hdr("Message-ID", "<"+hex.EncodeToString(id[:])+"@"+host+">")
	hdr("MIME-Version", "1.0")
	hdr("Content-Type", "text/plain; charset=utf-8")
	hdr("Content-Transfer-Encoding", "quoted-printable")
	hdr("Auto-Submitted", "auto-generated")
	b.WriteString("\r\n")

	var text strings.Builder
	text.WriteString(ev.heading() + "\n\n")
	if ev.Summary != "" {
		text.WriteString(ev.Summary + "\n\n")
	}
	for _, f := range fields(ev) {
		text.WriteString(f.Name + ": " + f.Value + "\n")
	}
	text.WriteString("Time: " + ev.Time.UTC().Format(time.RFC3339) + "\n")
	if ev.URL != "" {
		text.WriteString("\nOpen in nex: " + ev.URL + "\n")
	}
	qp := quotedprintable.NewWriter(&b)
	_, _ = qp.Write([]byte(strings.ReplaceAll(text.String(), "\n", "\r\n")))
	_ = qp.Close()
	return b.Bytes()
}
