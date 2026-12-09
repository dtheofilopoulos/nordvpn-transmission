package main

import (
	"bufio"
	"net"
	"strings"
	"testing"
)

// fakeSMTP accepts one message without TLS and returns what it received.
func fakeSMTP(t *testing.T) (port int, got chan string) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	got = make(chan string, 1)
	go func() {
		defer ln.Close()
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		r := bufio.NewReader(c)
		w := func(s string) { c.Write([]byte(s + "\r\n")) }
		w("220 fake")
		var data strings.Builder
		inData := false
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				got <- data.String()
				return
			}
			l := strings.TrimRight(line, "\r\n")
			if inData {
				if l == "." {
					inData = false
					w("250 queued")
					continue
				}
				data.WriteString(l + "\n")
				continue
			}
			switch cmd := strings.ToUpper(strings.SplitN(l, " ", 2)[0]); cmd {
			case "EHLO":
				w("250-fake\r\n250 8BITMIME")
			case "MAIL", "RCPT":
				data.WriteString(l + "\n")
				w("250 ok")
			case "DATA":
				inData = true
				w("354 go")
			case "QUIT":
				w("221 bye")
				got <- data.String()
				return
			default:
				w("502 no")
			}
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port, got
}

func TestSendMail(t *testing.T) {
	port, got := fakeSMTP(t)
	m := MailConfig{To: "abc123@pomail.net", Host: "127.0.0.1", Port: port, From: "nas@example.com"}
	if err := sendMail(m, "", "VPN back on 🇬🇷", "Transmission is protected again.\n.dot line"); err != nil {
		t.Fatal(err)
	}
	s := <-got
	for _, want := range []string{"MAIL FROM:<nas@example.com>", "RCPT TO:<abc123@pomail.net>", "Subject: =?utf-8?q?VPN_back_on_", "Transmission is protected again.", "\n..dot line"} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q in\n%s", want, s)
		}
	}
}

func TestMailNoPasswordInClear(t *testing.T) {
	port, _ := fakeSMTP(t)
	m := MailConfig{To: "a@pomail.net", Host: "127.0.0.1", Port: port, User: "me@example.com"}
	err := sendMail(m, "secret", "t", "b")
	if err == nil || !strings.Contains(err.Error(), "password wasn't sent") {
		t.Fatal(err)
	}
}

func TestMailValid(t *testing.T) {
	ok := MailConfig{To: "u@pomail.net", Host: "smtp.gmail.com", Port: 587}
	if err := ok.valid(); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []MailConfig{
		{To: "nope", Host: "smtp.gmail.com", Port: 587},
		{To: "u@x.net", Host: "bad host", Port: 587},
		{To: "u@x.net", Host: "smtp.x.net", Port: 0},
		{To: "u@x.net\r\nBcc: z@x", Host: "smtp.x.net", Port: 587},
	} {
		if bad.valid() == nil {
			t.Error("accepted", bad)
		}
	}
	if (MailConfig{User: "me@gmail.com"}).sender() != "me@gmail.com" {
		t.Error("sender")
	}
}
