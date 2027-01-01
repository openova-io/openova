package storefront

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"
)

// imapServer answers as an IMAP server with the mails in box: UID -> recipient
// and text. It keeps every command it got. A password other than "pw" is refused.
type imapServer struct {
	box  map[int][2]string
	got  []string
	fail string // the command whose answer is NO
}

func (s *imapServer) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	r := bufio.NewReader(conn)
	_, _ = fmt.Fprint(conn, "* OK IMAP4rev2 ready\r\n")
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		s.got = append(s.got, line)
		tag, cmd, _ := strings.Cut(line, " ")
		switch {
		case s.fail != "" && strings.HasPrefix(cmd, s.fail):
			_, _ = fmt.Fprintf(conn, "%s NO refused\r\n", tag)
		case strings.HasPrefix(cmd, "LOGIN ") && !strings.HasSuffix(cmd, `"pw"`):
			_, _ = fmt.Fprintf(conn, "%s NO [AUTHENTICATIONFAILED] invalid credentials\r\n", tag)
		case strings.HasPrefix(cmd, "UID SEARCH TO "):
			uids := []string{}
			for uid := 1; uid <= len(s.box); uid++ {
				if m := s.box[uid]; strings.Contains(cmd, `TO "`+m[0]+`"`) {
					uids = append(uids, fmt.Sprint(uid))
				}
			}
			_, _ = fmt.Fprintf(conn, "* SEARCH %s\r\n%s OK done\r\n", strings.Join(uids, " "), tag)
		case strings.HasPrefix(cmd, "UID FETCH "):
			var uid int
			_, _ = fmt.Sscanf(cmd, "UID FETCH %d", &uid)
			text := s.box[uid][1]
			_, _ = fmt.Fprintf(conn, "* 1 FETCH (UID %d BODY[TEXT] {%d}\r\n%s)\r\n%s OK done\r\n", uid, len(text), text, tag)
		case cmd == "LOGOUT":
			_, _ = fmt.Fprintf(conn, "* BYE\r\n%s OK bye\r\n", tag)
			return
		default:
			_, _ = fmt.Fprintf(conn, "%s OK done\r\n", tag)
		}
	}
}

func (s *imapServer) mailbox(password string) Mailbox {
	return Mailbox{Addr: "imap.test:993", User: "gate", Password: password,
		Dial: func(context.Context, string) (net.Conn, error) {
			client, server := net.Pipe()
			go s.serve(server)
			return client, nil
		}}
}

func TestMailboxReadsTheNewestCode(t *testing.T) {
	s := &imapServer{box: map[int][2]string{
		1: {"gate+a@mail.test", "Your sign-in code: 111111\r\n"},
		2: {"gate+b@mail.test", "Your sign-in code: 222222\r\n"},
		3: {"gate+a@mail.test", "Your sign-in code: 333333\r\n"},
	}}
	code, err := s.mailbox("pw").Code(context.Background(), "gate+a@mail.test")
	if err != nil || code != "333333" {
		t.Fatalf("code %q err %v, want 333333", code, err)
	}
	want := []string{`a1 LOGIN "gate" "pw"`, "a2 EXAMINE INBOX", `a3 UID SEARCH TO "gate+a@mail.test" SUBJECT "sign-in code"`,
		"a4 UID FETCH 3 BODY.PEEK[TEXT]", "a5 LOGOUT"}
	if strings.Join(s.got, "\n") != strings.Join(want, "\n") {
		t.Errorf("commands:\n%s\nwant (read-only, nothing marked seen):\n%s", strings.Join(s.got, "\n"), strings.Join(want, "\n"))
	}
}

func TestMailboxFailures(t *testing.T) {
	ctx := context.Background()
	s := &imapServer{box: map[int][2]string{1: {"gate+a@mail.test", "Hello, no code here"}}}
	if _, err := s.mailbox("pw").Code(ctx, "gate+z@mail.test"); !errors.Is(err, ErrNoMail) {
		t.Errorf("no mail to the address: want ErrNoMail, got %v", err)
	}
	if _, err := s.mailbox("wrong").Code(ctx, "gate+a@mail.test"); err == nil || !strings.Contains(err.Error(), "LOGIN: NO [AUTHENTICATIONFAILED]") || strings.Contains(err.Error(), "wrong") {
		t.Errorf("a refused login: want the server's answer without the password, got %v", err)
	}
	if _, err := s.mailbox("pw").Code(ctx, "gate+a@mail.test"); err == nil || !strings.Contains(err.Error(), "holds no six-digit code") {
		t.Errorf("a mail without a code: got %v", err)
	}
	s.fail = "EXAMINE"
	if _, err := s.mailbox("pw").Code(ctx, "gate+a@mail.test"); err == nil || !strings.Contains(err.Error(), "EXAMINE INBOX: NO refused") {
		t.Errorf("a refused EXAMINE: got %v", err)
	}
}

// Through a port forward the reader dials a local address: the certificate is
// checked against ServerName. The test's certificate is for mail.sov.test and
// signed by no known authority, so a dial past the name check fails on that.
func TestMailboxChecksTheCertificateAgainstServerName(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{"mail.sov.test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{MinVersion: tls.VersionTLS12,
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		for c, err := ln.Accept(); err == nil; c, err = ln.Accept() {
			_ = c.(*tls.Conn).Handshake()
			_ = c.Close()
		}
	}()
	var unknown x509.UnknownAuthorityError
	var name x509.HostnameError
	for serverName, want := range map[string]any{"mail.sov.test": &unknown, "": &name, "other.sov.test": &name} {
		_, err := Mailbox{Addr: ln.Addr().String(), ServerName: serverName, User: "gate", Password: "pw"}.Code(context.Background(), "gate+a@sov.test")
		if !errors.As(err, want) {
			t.Errorf("ServerName %q: got %v, want %T", serverName, err, want)
		}
	}
}

func TestCodeFrom(t *testing.T) {
	for body, want := range map[string]string{
		"Your sign-in code: 123456\r\n": "123456",
		"<h2 style=\"font-size:22px;\">Your sign-in code</h2><span style=\"color:#3b82f6;\">=\r\n654321</span>": "654321",
		"Your OpenOva sign-in code is:\r\n\r\n  123456\r\n":                                                     "123456",
		"Your sign-in code: 12345\r\n":                                                                          "",
		"color:#123456; nothing else":                                                                           "",
	} {
		if got := CodeFrom(body); got != want {
			t.Errorf("CodeFrom(%q) = %q, want %q", body, got, want)
		}
	}
}

// Every new sign-in mail is returned, the newest first, with its text: whose it
// is, is the caller's to judge.
func TestMailboxReturnsEveryNewSignInMail(t *testing.T) {
	ctx := context.Background()
	s := &imapServer{box: map[int][2]string{
		1: {"owner@mail.test", "Your OpenOva sign-in code is:\r\n\r\n  111111\r\n"},
		2: {"owner@mail.test", "Your sign-in code: 222222\r\nEnter it at https://console.a.te=\r\nst/login\r\n"},
		3: {"another@mail.test", "Your sign-in code: 333333\r\n"},
		4: {"owner@mail.test", "no code\r\n"},
	}}
	newest, mails, err := s.mailbox("pw").SignInMails(ctx, "OTP", "owner@mail.test", 1)
	if err != nil || newest != 4 || len(mails) != 2 {
		t.Fatalf("newest %d, %d mails, %v", newest, len(mails), err)
	}
	if mails[0].UID != 4 || mails[0].Code != "" || mails[1].Code != "222222" || !strings.Contains(mails[1].Text, "https://console.a.test/login") {
		t.Errorf("mails: %+v", mails)
	}
	if newest, mails, err = s.mailbox("pw").SignInMails(ctx, "OTP", "owner@mail.test", ^uint64(0)); newest != 4 || len(mails) != 0 || err != nil {
		t.Errorf("the highest UID alone: %d, %d mails, %v", newest, len(mails), err)
	}
	for i := 5; i < 40; i++ {
		s.box[i] = [2]string{"owner@mail.test", "Your sign-in code: 444444\r\n"}
	}
	if newest, mails, err = s.mailbox("pw").SignInMails(ctx, "OTP", "owner@mail.test", 4); newest != 39 || len(mails) != signInMailsRead || mails[0].UID != 39 || err != nil {
		t.Errorf("many: %d, %d mails, %v", newest, len(mails), err)
	}
	s.fail = "UID FETCH"
	if _, _, err = s.mailbox("pw").SignInMails(ctx, "OTP", "owner@mail.test", 4); err == nil || strings.Contains(err.Error(), "owner@") {
		t.Errorf("a refused FETCH: %v", err)
	}
}

func TestMailboxFindsAMailByItsSender(t *testing.T) {
	s := &imapServer{box: map[int][2]string{1: {"gate+a@mail.test", "Hello"}}}
	for address, want := range map[string]bool{"gate+a@mail.test": true, "gate+b@mail.test": false} {
		s.got = nil
		got, err := s.mailbox("pw").Holds(context.Background(), address, "Gate Shop", "Notice")
		if err != nil || got != want {
			t.Errorf("%s: %v, %v; want %v", address, got, err, want)
		}
		commands := []string{`a1 LOGIN "gate" "pw"`, "a2 EXAMINE INBOX",
			`a3 UID SEARCH TO "` + address + `" FROM "Gate Shop" SUBJECT "Notice"`, "a4 LOGOUT"}
		if strings.Join(s.got, "\n") != strings.Join(commands, "\n") {
			t.Errorf("commands:\n%s\nwant:\n%s", strings.Join(s.got, "\n"), strings.Join(commands, "\n"))
		}
	}
	if _, err := s.mailbox("wrong").Holds(context.Background(), "gate+a@mail.test", "x", "y"); err == nil {
		t.Error("a refused login is no answer")
	}
}
