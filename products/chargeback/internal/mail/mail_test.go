package mail

import (
	"bufio"
	"context"
	"fmt"
	"mime"
	"net"
	netmail "net/mail"
	"strconv"
	"strings"
	"testing"
)

// serve answers one connection on host without STARTTLS and returns the lines
// it read.
func serve(t *testing.T, host string) (port int, seen <-chan []string) {
	t.Helper()
	ln, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	lines := make(chan []string, 1)
	go func() {
		var got []string
		defer func() { lines <- got }()
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = fmt.Fprint(conn, "220 mail\r\n")
		data := false
		for in := bufio.NewScanner(conn); in.Scan(); {
			line := in.Text()
			got = append(got, line)
			switch {
			case data && line != ".":
				continue
			case line == "DATA":
				data = true
				_, _ = fmt.Fprint(conn, "354 go\r\n")
				continue
			case line == "QUIT":
				_, _ = fmt.Fprint(conn, "221 bye\r\n")
				return
			}
			data = false
			_, _ = fmt.Fprint(conn, "250 ok\r\n")
		}
	}()
	_, p, _ := net.SplitHostPort(ln.Addr().String())
	port, _ = strconv.Atoi(p)
	return port, lines
}

func TestTheGreetingAndTheSubjectOnTheWire(t *testing.T) {
	const subject = "Budget of Café Zürich reached"
	port, seen := serve(t, "127.0.0.1")
	s := New(Options{Host: "127.0.0.1", Port: port, From: "billing@example.test"})
	if err := s.Send(context.Background(), "to@example.com", subject, "body"); err != nil {
		t.Fatal(err)
	}
	lines := <-seen
	if lines[0] != "EHLO example.test" {
		t.Errorf("greeting = %q, want the sender's domain", lines[0])
	}
	_, message, _ := strings.Cut(strings.Join(lines, "\r\n"), "DATA\r\n")
	parsed, err := netmail.ReadMessage(strings.NewReader(message))
	if err != nil {
		t.Fatal(err)
	}
	raw := parsed.Header.Get("Subject")
	if got, err := new(mime.WordDecoder).DecodeHeader(raw); err != nil || got != subject || raw == subject {
		t.Errorf("Subject = %q, read as %q (%v), want %q encoded", raw, got, err, subject)
	}
}

// 127.0.0.2 stands for a server elsewhere: it is none of the names of the own
// machine.
func TestAServerWithoutEncryptionGetsNoMail(t *testing.T) {
	port, seen := serve(t, "127.0.0.2")
	s := New(Options{Host: "127.0.0.2", Port: port, From: "billing@example.test"})
	err := s.Send(context.Background(), "to@example.com", "x", "body")
	if err == nil || !strings.Contains(err.Error(), "offers no STARTTLS") {
		t.Fatalf("got %v, want the refusal", err)
	}
	if lines := <-seen; len(lines) != 1 {
		t.Fatalf("the server read %q, want the greeting alone", lines)
	}
}
