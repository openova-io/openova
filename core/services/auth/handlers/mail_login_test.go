package handlers

import (
	"bufio"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"net/mail"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/services/shared/mailsettings"
)

// The installation's mail login may arrive after this process has started: it
// is read on every send, and the server's certificate is then verified.
func TestMailLoginComesFromTheMountedDirectory(t *testing.T) {
	dir := t.TempDir()
	h := &Handler{SMTPSettingsDir: dir, SMTPHost: "env.example.test", SMTPPort: "587"}

	if _, _, err := h.mailLogin(); !errors.Is(err, mailsettings.ErrNotReady) {
		t.Fatalf("no login yet: got %v, want ErrNotReady", err)
	}
	if err := h.sendCodeEmail("to@example.test", "123456"); !errors.Is(err, mailsettings.ErrNotReady) {
		t.Fatalf("a send without a login: got %v, want ErrNotReady", err)
	}

	for k, v := range map[string]string{
		"smtp-host": "mail.example.test",
		"smtp-port": "587",
		"smtp-from": "noreply@example.test",
		"smtp-user": "noreply",
		"smtp-pass": "test-only",
	} {
		if err := os.WriteFile(filepath.Join(dir, k), []byte(v), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	login, tlsConfig, err := h.mailLogin()
	if err != nil {
		t.Fatal(err)
	}
	if login.Host != "mail.example.test" || login.From != "noreply@example.test" || login.User != "noreply" {
		t.Fatalf("login = %s from %s as %s, want the mounted one", login.Host, login.From, login.User)
	}
	if tlsConfig.InsecureSkipVerify || tlsConfig.ServerName != "mail.example.test" {
		t.Fatalf("certificate: skip=%v name=%q, want verified against the dialled host", tlsConfig.InsecureSkipVerify, tlsConfig.ServerName)
	}
}

func TestMailLoginWithoutADirectoryIsTheEnvironment(t *testing.T) {
	h := &Handler{SMTPHost: "env.example.test", SMTPPort: "587", FromEmail: "noreply@example.test", SMTPUser: "u", SMTPPass: "test-only"}
	login, _, err := h.mailLogin()
	if err != nil {
		t.Fatal(err)
	}
	if login.Host != h.SMTPHost || login.Port != h.SMTPPort || login.From != h.FromEmail || login.User != h.SMTPUser || login.Password != h.SMTPPass {
		t.Fatal("the login differs from the environment's")
	}
}

// Without the directory the host may be an outside relay: its certificate is
// verified. Only a cluster-internal Service name is not.
func TestARelaysCertificateIsVerified(t *testing.T) {
	for host, skip := range map[string]bool{
		"relay.example.test":                 false,
		"mail.example.svc.cluster.local":     true,
		"svc.cluster.local.example.test":     false,
		"mail.svc.cluster.local.example.com": false,
	} {
		_, tlsConfig, err := (&Handler{SMTPHost: host}).mailLogin()
		if err != nil {
			t.Fatal(err)
		}
		if tlsConfig.InsecureSkipVerify != skip || tlsConfig.ServerName != host {
			t.Errorf("%s: skip=%v name=%q, want skip=%v", host, tlsConfig.InsecureSkipVerify, tlsConfig.ServerName, skip)
		}
	}
}

// What a receiving server judges carries the sender's own domain: the greeting
// and the Message-ID; date and MIME headers are there.
func TestTheSignInMailCarriesTheSendersDomain(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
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
			switch {
			case strings.HasPrefix(line, "EHLO "):
				greeting <- strings.TrimSpace(strings.TrimPrefix(line, "EHLO "))
			case strings.HasPrefix(line, "DATA"):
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
	h := &Handler{SMTPHost: host, SMTPPort: port, FromEmail: "noreply@example.test"}
	// The server answers QUIT with 250, not 221; the mail is delivered before.
	if err := h.sendCodeEmail("to@example.com", "123456"); err != nil && !strings.HasPrefix(err.Error(), "250") {
		t.Fatal(err)
	}
	if got := <-greeting; got != "example.test" {
		t.Errorf("greeting = %q, want the sender's domain", got)
	}
	parsed, err := mail.ReadMessage(strings.NewReader(<-message))
	if err != nil {
		t.Fatal(err)
	}
	if id := parsed.Header.Get("Message-ID"); !strings.HasSuffix(id, "@example.test>") {
		t.Errorf("Message-ID = %q, want one in the sender's domain", id)
	}
	if _, err := parsed.Header.Date(); err != nil {
		t.Errorf("Date: %v", err)
	}
	for name, want := range map[string]string{
		"From": "noreply@example.test", "To": "to@example.com", "MIME-Version": "1.0",
		"Content-Type": "text/plain; charset=UTF-8", "Auto-Submitted": "auto-generated",
	} {
		if got := parsed.Header.Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if body, _ := io.ReadAll(parsed.Body); string(body) != "Your login code: 123456\r\n" {
		t.Errorf("body = %q", body)
	}
}

// A mail server whose certificate no trusted authority signed gets neither
// the login nor the code: the send stops at the certificate.
func TestAWrongCertificateStopsTheSendBeforeTheLogin(t *testing.T) {
	web := httptest.NewTLSServer(nil) // only for its self-signed certificate
	cert := web.TLS.Certificates[0]
	web.Close()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	seen := make(chan []string, 1)
	go func() {
		var lines []string
		defer func() { seen <- lines }()
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = fmt.Fprint(conn, "220 mail\r\n")
		in := bufio.NewScanner(conn)
		for in.Scan() {
			lines = append(lines, in.Text())
			if !strings.HasPrefix(in.Text(), "STARTTLS") {
				_, _ = fmt.Fprint(conn, "250-mail\r\n250-AUTH PLAIN\r\n250 STARTTLS\r\n")
				continue
			}
			_, _ = fmt.Fprint(conn, "220 go\r\n")
			secure := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{cert}}) //nolint:gosec // G402: a server of this test
			for in = bufio.NewScanner(secure); in.Scan(); {
				lines = append(lines, in.Text())
				_, _ = fmt.Fprint(secure, "250 ok\r\n")
			}
			return
		}
	}()

	dir := t.TempDir()
	host, port, _ := net.SplitHostPort(ln.Addr().String())
	for k, v := range map[string]string{
		"smtp-host": host, "smtp-port": port, "smtp-from": "noreply@example.test",
		"smtp-user": "noreply", "smtp-pass": "test-only",
	} {
		if err := os.WriteFile(filepath.Join(dir, k), []byte(v), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	err = (&Handler{SMTPSettingsDir: dir}).sendCodeEmail("to@example.test", "123456")
	var bad *tls.CertificateVerificationError
	if !errors.As(err, &bad) {
		t.Fatalf("send: got %v, want a certificate error", err)
	}
	if got := <-seen; len(got) != 2 || got[1] != "STARTTLS" {
		t.Fatalf("the server read %q, want nothing after STARTTLS", got)
	}
}
