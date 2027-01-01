package mailsettings

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/smtp"
	"net/textproto"
	"slices"
	"strings"
	"testing"
	"time"
)

// certificate returns a self-signed certificate for name and the pool that
// trusts it.
func certificate(t *testing.T, name string) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), DNSNames: []string{name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pool
}

// mailServer answers one connection and sends every line it read, without the
// message, when the connection has ended. cert nil: it offers no STARTTLS.
func mailServer(t *testing.T, cert *tls.Certificate, rcpt string) (net.Conn, <-chan []string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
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
		secured := false
		in := bufio.NewReader(conn)
		for {
			line, err := in.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimRight(line, "\r\n")
			lines = append(lines, line)
			answer := "250 ok"
			switch {
			case strings.HasPrefix(line, "EHLO") && cert != nil && !secured:
				answer = "250-mail\r\n250 STARTTLS"
			case strings.HasPrefix(line, "EHLO"):
				answer = "250-mail\r\n250 AUTH PLAIN"
			case line == "STARTTLS":
				_, _ = fmt.Fprint(conn, "220 go\r\n")
				conn = tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{*cert}, MinVersion: tls.VersionTLS12})
				in, secured = bufio.NewReader(conn), true
				continue
			case strings.HasPrefix(line, "AUTH"):
				answer = "235 ok"
			case strings.HasPrefix(line, "RCPT"):
				answer = rcpt
			case line == "DATA":
				_, _ = fmt.Fprint(conn, "354 go\r\n")
				for line != ".\r\n" {
					if line, err = in.ReadString('\n'); err != nil {
						return
					}
				}
			case line == "QUIT":
				return // hangs up without an answer
			}
			_, _ = fmt.Fprint(conn, answer+"\r\n")
		}
	}()
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return conn, seen
}

const (
	service = "mail.example.svc.cluster.local"
	sender  = "noreply@example.test"
)

func send(conn net.Conn, host string, roots *x509.CertPool) error {
	return submit(conn, host, roots, smtp.PlainAuth("", "noreply", "test-only", host), sender,
		[]string{"to@example.com"}, []byte("Subject: x\r\n\r\nx\r\n"))
}

// A server dialled by its Service name proves its public mail name; a server
// dialled by a public name proves that one. Both are greeted with the domain
// of the sender, before and after the encryption starts.
func TestTheServerProvesItsNameAndIsGreetedWithTheSendersDomain(t *testing.T) {
	for host, name := range map[string]string{
		service:              "mail.example.test",
		"relay.example.test": "relay.example.test",
	} {
		cert, roots := certificate(t, name)
		conn, seen := mailServer(t, &cert, "250 ok")
		if err := send(conn, host, roots); err != nil {
			t.Fatalf("%s: %v", host, err)
		}
		got := <-seen
		if len(got) != 8 || !slices.Equal(got[:3], []string{"EHLO example.test", "STARTTLS", "EHLO example.test"}) || got[6] != "DATA" {
			t.Errorf("%s: the server read %q", host, got)
		}
	}
}

// A server that proves another name, or that nobody trusted signed for, gets
// neither the login nor the mail, and the error says why.
func TestAWrongCertificateIsRefusedWithAPlainError(t *testing.T) {
	right, _ := certificate(t, "mail.example.test")
	other, otherRoots := certificate(t, "other.example.test")
	for what, c := range map[string]struct {
		cert  tls.Certificate
		roots *x509.CertPool
	}{
		"another name":      {other, otherRoots},
		"an unknown signer": {right, otherRoots},
	} {
		conn, seen := mailServer(t, &c.cert, "250 ok")
		err := send(conn, service, c.roots)
		var untrusted *tls.CertificateVerificationError
		if !errors.As(err, &untrusted) || !strings.Contains(err.Error(), "does not prove the name mail.example.test") {
			t.Errorf("%s: got %v, want the refusal with the expected name", what, err)
		}
		if got := <-seen; len(got) != 2 || got[1] != "STARTTLS" {
			t.Errorf("%s: the server read %q, want nothing after STARTTLS", what, got)
		}
	}
}

func TestAServerWithoutEncryptionGetsNoMail(t *testing.T) {
	conn, seen := mailServer(t, nil, "250 ok")
	err := submit(conn, "relay.example.test", nil, nil, sender, []string{"to@example.com"}, []byte("x"))
	if !errors.Is(err, ErrNoTLS) {
		t.Fatalf("got %v, want ErrNoTLS", err)
	}
	if got := <-seen; len(got) != 1 {
		t.Fatalf("the server read %q, want the greeting alone", got)
	}
}

// The callers tell a refused address from a server that is busy by the code of
// the reply.
func TestARefusalOfTheServerKeepsItsCode(t *testing.T) {
	cert, roots := certificate(t, "mail.example.test")
	conn, _ := mailServer(t, &cert, "452 4.5.3 slow down")
	var reply *textproto.Error
	if err := send(conn, service, roots); !errors.As(err, &reply) || reply.Code != 452 {
		t.Fatalf("got %v, want the server's 452", err)
	}
}

func TestOnlyAServiceNameIsReplacedInTheCertificateCheck(t *testing.T) {
	for host, want := range map[string]string{
		service:                              "mail.example.test",
		"mail.example.test":                  "mail.example.test",
		"svc.cluster.local.example.test":     "svc.cluster.local.example.test",
		"mail.svc.cluster.local.example.com": "mail.svc.cluster.local.example.com",
	} {
		if got := CertificateName(host, sender); got != want {
			t.Errorf("CertificateName(%s) = %s, want %s", host, got, want)
		}
	}
}
