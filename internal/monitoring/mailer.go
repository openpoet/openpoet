package monitoring

import (
	"bufio"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"mime"
	"net"
	"net/smtp"
	"os"
	"strconv"
	"strings"
	"time"
)

// SMTPSender sends plain-text mail through the SMTP account described in a
// KEY=value file (SMTP_HOST, SMTP_PORT, SMTP_USER, SMTP_PASS, optional
// SMTP_FROM). The file is read on every send, so a rotated password is
// picked up without a restart, and it must be readable by the owner only.
// The password is never logged.
type SMTPSender struct {
	ConfigPath string
	To         string
	From       string // optional; defaults to To
	Timeout    time.Duration
}

type smtpConfig struct {
	host, user, pass, from string
	port                   int
}

func (s *SMTPSender) load() (smtpConfig, error) {
	var c smtpConfig
	st, err := os.Stat(s.ConfigPath)
	if err != nil {
		return c, fmt.Errorf("smtp config: %w", err)
	}
	if st.Mode().Perm()&0o077 != 0 {
		return c, fmt.Errorf("smtp config %s must not be readable by group or others (chmod 600)", s.ConfigPath)
	}
	f, err := os.Open(s.ConfigPath)
	if err != nil {
		return c, fmt.Errorf("smtp config: %w", err)
	}
	defer f.Close()
	vals := map[string]string{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		vals[strings.TrimSpace(k)] = v
	}
	c.host, c.user, c.pass = vals["SMTP_HOST"], vals["SMTP_USER"], vals["SMTP_PASS"]
	if c.host == "" || c.user == "" || c.pass == "" {
		return c, fmt.Errorf("smtp config %s lacks SMTP_HOST, SMTP_USER or SMTP_PASS", s.ConfigPath)
	}
	c.port = 465
	if p := strings.TrimSpace(vals["SMTP_PORT"]); p != "" {
		if n, err := strconv.Atoi(p); err == nil && n > 0 {
			c.port = n
		}
	}
	c.from = s.From
	if c.from == "" {
		c.from = s.To
	}
	return c, nil
}

// Send delivers one message.
func (s *SMTPSender) Send(subject, body string) error {
	if strings.TrimSpace(s.To) == "" {
		return fmt.Errorf("no alert recipient configured")
	}
	c, err := s.load()
	if err != nil {
		return err
	}
	timeout := s.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	addr := net.JoinHostPort(c.host, strconv.Itoa(c.port))
	dialer := &net.Dialer{Timeout: timeout}
	var conn net.Conn
	if c.port == 465 {
		conn, err = tls.DialWithDialer(dialer, "tcp", addr, &tls.Config{ServerName: c.host})
	} else {
		conn, err = dialer.Dial("tcp", addr)
	}
	if err != nil {
		return fmt.Errorf("smtp dial %s: %w", addr, err)
	}
	_ = conn.SetDeadline(time.Now().Add(timeout))
	client, err := smtp.NewClient(conn, c.host)
	if err != nil {
		conn.Close()
		return fmt.Errorf("smtp hello: %w", err)
	}
	defer client.Close()
	if c.port != 465 {
		if ok, _ := client.Extension("STARTTLS"); ok {
			if err := client.StartTLS(&tls.Config{ServerName: c.host}); err != nil {
				return fmt.Errorf("smtp starttls: %w", err)
			}
		}
	}
	if err := client.Auth(smtp.PlainAuth("", c.user, c.pass, c.host)); err != nil {
		return fmt.Errorf("smtp auth: %w", err)
	}
	if err := client.Mail(c.from); err != nil {
		return fmt.Errorf("smtp MAIL FROM: %w", err)
	}
	if err := client.Rcpt(s.To); err != nil {
		return fmt.Errorf("smtp RCPT TO: %w", err)
	}
	w, err := client.Data()
	if err != nil {
		return fmt.Errorf("smtp DATA: %w", err)
	}
	if _, err := w.Write(BuildMessage(c.from, s.To, subject, body, time.Now())); err != nil {
		return fmt.Errorf("smtp write: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("smtp end of DATA: %w", err)
	}
	return client.Quit()
}

// BuildMessage renders a UTF-8 plain-text message with an encoded subject.
func BuildMessage(from, to, subject, body string, now time.Time) []byte {
	var idb [12]byte
	_, _ = rand.Read(idb[:])
	domain := "openpoet.local"
	if _, d, ok := strings.Cut(from, "@"); ok && d != "" {
		domain = d
	}
	var b strings.Builder
	fmt.Fprintf(&b, "From: %s\r\n", from)
	fmt.Fprintf(&b, "To: %s\r\n", to)
	fmt.Fprintf(&b, "Subject: %s\r\n", mime.QEncoding.Encode("utf-8", subject))
	fmt.Fprintf(&b, "Date: %s\r\n", now.Format(time.RFC1123Z))
	fmt.Fprintf(&b, "Message-ID: <%s@%s>\r\n", hex.EncodeToString(idb[:]), domain)
	b.WriteString("MIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: 8bit\r\n\r\n")
	// Dot-stuffing is left to net/smtp's DATA writer.
	for _, line := range strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n") {
		b.WriteString(line + "\r\n")
	}
	return []byte(b.String())
}
