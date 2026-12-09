package main

// Notifications by email, for example to a Pushover address
// (yourkey@pomail.net): Pushover shows the subject as the title and the text
// as the message. Any mail server works; the password is kept where only
// root can read it, never in config.json.

import (
	"bytes"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/mail"
	"net/smtp"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type MailConfig struct {
	To   string `json:"mail_to,omitempty"`
	Host string `json:"smtp_host,omitempty"`
	Port int    `json:"smtp_port,omitempty"`
	User string `json:"smtp_user,omitempty"`
	From string `json:"smtp_from,omitempty"`
}

func mailPasswordPath() string { return filepath.Join(rootDir, "smtp-password") }

func mailPassword() string {
	b, err := os.ReadFile(mailPasswordPath())
	if err != nil {
		return ""
	}
	return strings.TrimRight(string(b), "\r\n")
}

func saveMailPassword(p string) error {
	_ = os.MkdirAll(rootDir, 0700)
	if p == "" {
		_ = os.Remove(mailPasswordPath())
		return nil
	}
	return writeFileAtomic(mailPasswordPath(), []byte(p+"\n"), 0600, 0, 0)
}

var hostRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$`)

func checkMailAddress(a string) (string, error) {
	m, err := mail.ParseAddress(strings.TrimSpace(a))
	if err != nil || !strings.Contains(m.Address, "@") || strings.ContainsAny(m.Address, "\r\n") {
		return "", fmt.Errorf("%q isn't an email address", strings.TrimSpace(a))
	}
	return m.Address, nil
}

func (m MailConfig) valid() error {
	if _, err := checkMailAddress(m.To); err != nil {
		return err
	}
	if !hostRe.MatchString(m.Host) {
		return errors.New("enter the mail server's name, like smtp.gmail.com")
	}
	if m.Port < 1 || m.Port > 65535 {
		return errors.New("enter the mail server's port: usually 587, or 465")
	}
	if m.From != "" {
		if _, err := checkMailAddress(m.From); err != nil {
			return err
		}
	}
	if len(m.User) > 200 || strings.ContainsAny(m.User, "\r\n") {
		return errors.New("that username is too long")
	}
	return nil
}

func (m MailConfig) sender() string {
	if m.From != "" {
		return m.From
	}
	if strings.Contains(m.User, "@") {
		return m.User
	}
	return "nordvpn-transmission@" + firstOf(hostname(), "synology")
}

func hostname() string {
	h, _ := os.Hostname()
	if !hostRe.MatchString(h) {
		return ""
	}
	return h
}

// buildMail: a plain UTF-8 text message.
func buildMail(from, to, subject, body string) []byte {
	id := make([]byte, 12)
	_, _ = rand.Read(id)
	dom := from[strings.LastIndexByte(from, '@')+1:]
	var b bytes.Buffer
	fmt.Fprintf(&b, "From: %s\r\n", mime.QEncoding.Encode("utf-8", "NordVPN Transmission")+" <"+from+">")
	fmt.Fprintf(&b, "To: <%s>\r\n", to)
	fmt.Fprintf(&b, "Subject: %s\r\n", mime.QEncoding.Encode("utf-8", subject))
	fmt.Fprintf(&b, "Date: %s\r\n", time.Now().Format(time.RFC1123Z))
	fmt.Fprintf(&b, "Message-ID: <%s@%s>\r\n", hex.EncodeToString(id), dom)
	b.WriteString("MIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: 8bit\r\n\r\n")
	// Lines starting with a dot are escaped by the SMTP client.
	for _, line := range strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n") {
		b.WriteString(line + "\r\n")
	}
	return b.Bytes()
}

// sendMail: implicit TLS on port 465, STARTTLS elsewhere when offered (and
// required before a password is sent).
func sendMail(m MailConfig, pass, subject, body string) error {
	if err := m.valid(); err != nil {
		return err
	}
	to, _ := checkMailAddress(m.To)
	from := m.sender()
	addr := net.JoinHostPort(m.Host, strconv.Itoa(m.Port))
	tlsCfg := &tls.Config{ServerName: m.Host, MinVersion: tls.VersionTLS12}
	d := &net.Dialer{Timeout: 10 * time.Second}
	var conn net.Conn
	var err error
	if m.Port == 465 {
		conn, err = tls.DialWithDialer(d, "tcp", addr, tlsCfg)
	} else {
		conn, err = d.Dial("tcp", addr)
	}
	if err != nil {
		return fmt.Errorf("couldn't reach the mail server %s: %v", addr, err)
	}
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second)) // within the DSM window's 25 s
	c, err := smtp.NewClient(conn, m.Host)
	if err != nil {
		conn.Close()
		return fmt.Errorf("mail server: %v", err)
	}
	defer c.Close()
	if err := c.Hello(firstOf(hostname(), "localhost")); err != nil {
		return fmt.Errorf("mail server: %v", err)
	}
	_, isTLS := conn.(*tls.Conn)
	if !isTLS {
		if ok, _ := c.Extension("STARTTLS"); ok {
			if err := c.StartTLS(tlsCfg); err != nil {
				return fmt.Errorf("mail server: secure connection failed: %v", err)
			}
			isTLS = true
		}
	}
	if m.User != "" {
		if !isTLS {
			return errors.New("the mail server doesn't offer a secure connection, so the password wasn't sent")
		}
		if err := c.Auth(smtp.PlainAuth("", m.User, pass, m.Host)); err != nil {
			return fmt.Errorf("the mail server didn't accept the username and password: %v", err)
		}
	}
	if err := c.Mail(from); err != nil {
		return fmt.Errorf("mail server refused the sender %s: %v", from, err)
	}
	if err := c.Rcpt(to); err != nil {
		return fmt.Errorf("mail server refused %s: %v", to, err)
	}
	w, err := c.Data()
	if err != nil {
		return fmt.Errorf("mail server: %v", err)
	}
	if _, err := w.Write(buildMail(from, to, subject, body)); err != nil {
		return fmt.Errorf("mail server: %v", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("mail server: %v", err)
	}
	_ = c.Quit()
	return nil
}
