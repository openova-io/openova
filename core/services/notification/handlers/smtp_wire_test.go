package handlers

import (
	"bufio"
	"fmt"
	"mime"
	"net"
	"net/mail"
	"strings"
	"testing"
)

// What leaves the service, read by a mail server: the greeting carries the
// domain of the sender, and a subject with letters outside ASCII is ASCII on
// the wire and arrives as it was written. A line break in a subject starts no
// header.
func TestANotificationOnTheWire(t *testing.T) {
	for _, subject := range []string{"Payment confirmation", "Café Zürich is ready", "Ready\r\nBcc: other@example.com"} {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		greeting, message := make(chan string, 1), make(chan string, 1)
		go func() {
			defer close(greeting)
			defer close(message)
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			_, _ = fmt.Fprint(conn, "220 mail\r\n")
			for in := bufio.NewReader(conn); ; {
				line, err := in.ReadString('\n')
				if err != nil {
					return
				}
				if name, ok := strings.CutPrefix(line, "EHLO "); ok {
					greeting <- strings.TrimSpace(name)
				}
				if strings.HasPrefix(line, "DATA") {
					_, _ = fmt.Fprint(conn, "354 go\r\n")
					var body strings.Builder
					for {
						if line, err = in.ReadString('\n'); err != nil || line == ".\r\n" {
							break
						}
						body.WriteString(line)
					}
					message <- body.String()
				}
				_, _ = fmt.Fprint(conn, "250 ok\r\n")
			}
		}()

		host, port, _ := net.SplitHostPort(ln.Addr().String())
		if err := NewMailer(host, port, "noreply@example.test").Send("to@example.com", subject, "<p>body</p>"); err != nil {
			t.Fatalf("%q: %v", subject, err)
		}
		if got := <-greeting; got != "example.test" {
			t.Errorf("greeting = %q, want the sender's domain", got)
		}
		parsed, err := mail.ReadMessage(strings.NewReader(<-message))
		if err != nil {
			t.Fatalf("%q: %v", subject, err)
		}
		raw := parsed.Header.Get("Subject")
		if strings.ContainsFunc(raw, func(r rune) bool { return r > 126 }) {
			t.Errorf("Subject on the wire = %q, want ASCII", raw)
		}
		if got, err := new(mime.WordDecoder).DecodeHeader(raw); err != nil || got != subject {
			t.Errorf("Subject read by the receiver = %q (%v), want %q", got, err, subject)
		}
		if bcc := parsed.Header.Get("Bcc"); bcc != "" {
			t.Errorf("a subject wrote the header Bcc: %s", bcc)
		}
		_ = ln.Close()
	}
}
