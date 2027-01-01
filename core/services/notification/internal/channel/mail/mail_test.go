package mail

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/http/httptest"
	netmail "net/mail"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/notification/internal/channel"
	"github.com/openova-io/openova/core/services/notification/internal/notice"
)

const (
	noticeID  = "01J00000000000000000000001"
	recipient = "owner@example.org"
	from      = "no-reply@notify.example.org"
	bounce    = "notify.example.org"
	secret    = "placeholder-value-in-the-message"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }

func (c *fakeClock) advance(d time.Duration) { c.mu.Lock(); defer c.mu.Unlock(); c.now = c.now.Add(d) }

// server is a mail server that needs STARTTLS and a login, and answers what a
// test tells it to.
type server struct {
	listener net.Listener
	tls      *tls.Config
	roots    *x509.CertPool

	mu       sync.Mutex
	replies  map[string]string // by verb; "" = the normal answer; "drop" = hang up
	noTLS    bool
	reports  bool // offers delivery reports, to a session that is logged in
	sessions int
	commands []string
	login    string
	message  string
}

func newServer(t *testing.T) *server {
	t.Helper()
	certificate := httptest.NewTLSServer(nil) // only for its self-signed certificate
	t.Cleanup(certificate.Close)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &server{
		listener: listener,
		tls:      &tls.Config{MinVersion: tls.VersionTLS12, Certificates: certificate.TLS.Certificates},
		roots:    x509.NewCertPool(),
		replies:  map[string]string{},
	}
	s.roots.AddCert(certificate.Certificate())
	var open sync.WaitGroup
	open.Add(1)
	go func() {
		defer open.Done()
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			open.Add(1)
			go func() { defer open.Done(); s.serve(conn); _ = conn.Close() }()
		}
	}()
	t.Cleanup(func() { _ = listener.Close(); open.Wait() })
	return s
}

func (s *server) answer(verb, reply string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.replies[verb] = reply
}

func (s *server) serve(conn net.Conn) {
	s.mu.Lock()
	s.sessions++
	s.mu.Unlock()
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	in, encrypted, loggedIn := bufio.NewReader(conn), false, false
	say := func(line string) { _, _ = io.WriteString(conn, line+"\r\n") }
	say("220 ready")
	for {
		line, err := in.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		verb := strings.ToUpper(strings.FieldsFunc(line+" ", func(r rune) bool { return r == ' ' || r == ':' })[0])
		s.mu.Lock()
		s.commands = append(s.commands, line)
		reply, noTLS := s.replies[verb], s.noTLS
		s.mu.Unlock()
		if reply == "drop" {
			return
		}
		if reply != "" {
			say(reply)
			continue
		}
		switch verb {
		case "EHLO":
			switch {
			case encrypted:
				s.mu.Lock()
				reports := s.reports && loggedIn
				s.mu.Unlock()
				if reports {
					say("250-here\r\n250-DSN\r\n250-8BITMIME\r\n250 AUTH PLAIN")
				} else {
					say("250-here\r\n250-8BITMIME\r\n250 AUTH PLAIN")
				}
			case noTLS:
				say("250-here\r\n250 AUTH PLAIN")
			default:
				say("250-here\r\n250 STARTTLS")
			}
		case "STARTTLS":
			say("220 go")
			secured := tls.Server(conn, s.tls)
			if secured.Handshake() != nil {
				return
			}
			conn, in, encrypted = secured, bufio.NewReader(secured), true
		case "AUTH":
			raw, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(line, "AUTH PLAIN "))
			s.mu.Lock()
			s.login = string(raw)
			s.mu.Unlock()
			loggedIn = true
			say("235 ok")
		case "DATA":
			say("354 go")
			var text strings.Builder
			for {
				line, err := in.ReadString('\n')
				if err != nil {
					return
				}
				if line == ".\r\n" {
					break
				}
				text.WriteString(strings.TrimPrefix(line, "."))
			}
			s.mu.Lock()
			s.message = text.String()
			end := s.replies["END"]
			s.mu.Unlock()
			if end == "" {
				end = "250 queued"
			}
			say(end)
		case "QUIT":
			say("221 bye")
			return
		default:
			say("250 ok")
		}
	}
}

func (s *server) seen() (commands []string, message string, sessions int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.commands...), s.message, s.sessions
}

type fixedText channel.Rendered

func (f fixedText) Render(string, channel.Message) (channel.Rendered, error) {
	return channel.Rendered(f), nil
}

func adapter(t *testing.T, s *server) (*Channel, *fakeClock) {
	t.Helper()
	dir := t.TempDir()
	user, password := filepath.Join(dir, "user"), filepath.Join(dir, "password")
	for path, value := range map[string]string{user: "sender\n", password: "placeholder\n"} {
		if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	host, port, err := net.SplitHostPort(s.listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	now := &fakeClock{now: time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)}
	c := New(Config{Host: host, Port: port, From: netmail.Address{Address: from}, BounceDomain: bounce, UserFile: user, PasswordFile: password},
		fixedText{Subject: "subject"}, &products{}, now)
	c.roots = s.roots
	return c, now
}

func message() channel.Message {
	return channel.Message{NoticeID: noticeID, CallerName: "Example Cloud",
		Request: notice.Request{Notice: "sign-in-code", To: notice.Recipient{Mail: recipient}}}
}

func rendered() channel.Rendered {
	return channel.Rendered{Subject: "Your sign-in code – now", Text: "Text " + secret + "\n.\nend\n", HTML: "<p>" + secret + "</p>"}
}

func refusedFor(err error) notice.Reason {
	var refusal *channel.Refusal
	if errors.As(err, &refusal) {
		return refusal.Reason
	}
	return ""
}

func TestParseSender(t *testing.T) {
	for in, want := range map[string]netmail.Address{
		from:                                   {Address: from},
		"  " + from + " ":                      {Address: from},
		"Example Cloud <" + from + ">":         {Name: "Example Cloud", Address: from},
		`"Cloud, Example" <` + from + ">":      {Name: "Cloud, Example", Address: from},
		"=?utf-8?q?B=C3=BCro?= <" + from + ">": {Name: "Büro", Address: from},
	} {
		if got, err := ParseSender(in); err != nil || got != want {
			t.Errorf("%q gives %+v, %v", in, got, err)
		}
	}
	for _, in := range []string{
		"", "no-reply", "Example Cloud", "<" + from + ">", from + " (Example Cloud)", "Example Cloud " + from,
		from + ", " + recipient, "Example <" + from + ">, Other <" + recipient + ">",
		"Example <no-reply>", "Example\r\nBcc: x <" + from + ">", "Example <" + from + "> trailing",
	} {
		got, err := ParseSender(in)
		if err == nil || got != (netmail.Address{}) {
			t.Errorf("%q is accepted as %+v", in, got)
			continue
		}
		if in != "" && strings.Contains(err.Error(), in) {
			t.Errorf("the error repeats the setting: %v", err)
		}
	}
}

func TestSenderModes(t *testing.T) {
	for _, tc := range []struct {
		name, bounceDomain, displayName string
		envelope, hello, fromName       string
	}{
		{"an address per notice", "bounces.example.org", "", noticeID + "@bounces.example.org", "bounces.example.org", "Example Cloud"},
		{"an address per notice and a name", "bounces.example.org", "Platform", noticeID + "@bounces.example.org", "bounces.example.org", "Platform"},
		{"the sender's own address", "", "", from, "notify.example.org", "Example Cloud"},
		{"the sender's own address and a name", "", "Platform", from, "notify.example.org", "Platform"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newServer(t)
			c, _ := adapter(t, s)
			c.cfg.BounceDomain, c.cfg.From.Name = tc.bounceDomain, tc.displayName
			result, err := c.Send(context.Background(), message(), rendered())
			if err != nil || result.State != notice.Sent {
				t.Fatalf("got %+v, %v", result, err)
			}
			if want := noticeID + "@" + tc.hello; result.ProviderRef != want {
				t.Errorf("the reference is %q, want %q", result.ProviderRef, want)
			}
			commands, raw, _ := s.seen()
			var envelope, hello string
			for _, line := range commands {
				if rest, ok := strings.CutPrefix(line, "MAIL FROM:<"); ok {
					envelope, _, _ = strings.Cut(rest, ">")
				}
				if rest, ok := strings.CutPrefix(line, "EHLO "); ok {
					hello = rest
				}
			}
			if envelope != tc.envelope || hello != tc.hello {
				t.Errorf("the envelope sender is %q and the greeting %q", envelope, hello)
			}
			got, err := netmail.ReadMessage(strings.NewReader(raw))
			if err != nil {
				t.Fatal(err)
			}
			if a, err := got.Header.AddressList("From"); err != nil || len(a) != 1 || a[0].Address != from || a[0].Name != tc.fromName {
				t.Errorf("From is %v (%v)", a, err)
			}
			if id := got.Header.Get("Message-ID"); id != "<"+noticeID+"@"+tc.hello+">" {
				t.Errorf("Message-ID is %q", id)
			}
		})
	}
}

// A server that writes delivery reports is asked for every one of them. Like the
// platform's mail server, the fake one offers them only after the login. Without a
// domain for bounces nobody would read them.
func TestAsksForDeliveryReports(t *testing.T) {
	for name, tc := range map[string]struct {
		reports bool
		bounce  string
		want    string
	}{
		"offered":                      {true, bounce, "RCPT TO:<" + recipient + "> NOTIFY=SUCCESS,FAILURE,DELAY"},
		"not offered":                  {false, bounce, "RCPT TO:<" + recipient + ">"},
		"offered, nobody to read them": {true, "", "RCPT TO:<" + recipient + ">"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newServer(t)
			s.reports = tc.reports
			c, _ := adapter(t, s)
			c.cfg.BounceDomain = tc.bounce
			if result, err := c.Send(context.Background(), message(), rendered()); err != nil || result.State != notice.Sent {
				t.Fatalf("got %+v, %v", result, err)
			}
			commands, _, _ := s.seen()
			if !strings.Contains("\n"+strings.Join(commands, "\n")+"\n", "\n"+tc.want+"\n") {
				t.Errorf("no %q in %q", tc.want, commands)
			}
		})
	}
}

func TestMailAgainstAFakeServer(t *testing.T) {
	t.Run("the message", func(t *testing.T) {
		s := newServer(t)
		c, _ := adapter(t, s)
		result, err := c.Send(context.Background(), message(), rendered())
		if err != nil || result.State != notice.Sent {
			t.Fatalf("got %+v, %v", result, err)
		}
		commands, raw, _ := s.seen()
		all := strings.Join(commands, "\n")
		for _, want := range []string{"MAIL FROM:<" + noticeID + "@" + bounce + ">", "RCPT TO:<" + recipient + ">"} {
			if !strings.Contains(all, want) {
				t.Errorf("the envelope has no %q", want)
			}
		}
		if s.login != "\x00sender\x00placeholder" {
			t.Error("the login is not the one of the two files")
		}
		got, err := netmail.ReadMessage(strings.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		if a, err := got.Header.AddressList("From"); err != nil || len(a) != 1 || a[0].Address != from || a[0].Name != "Example Cloud" {
			t.Errorf("From is %v (%v)", a, err)
		}
		if a, err := got.Header.AddressList("To"); err != nil || len(a) != 1 || a[0].Address != recipient {
			t.Errorf("To is wrong (%v)", err)
		}
		if s, err := new(mime.WordDecoder).DecodeHeader(got.Header.Get("Subject")); err != nil || s != "Your sign-in code – now" {
			t.Errorf("Subject is %q (%v)", s, err)
		}
		if at, err := got.Header.Date(); err != nil || !at.Equal(c.clock.Now()) {
			t.Errorf("Date is %v (%v)", at, err)
		}
		kind, params, err := mime.ParseMediaType(got.Header.Get("Content-Type"))
		if err != nil || kind != "multipart/alternative" {
			t.Fatalf("Content-Type is %q (%v)", kind, err)
		}
		parts, texts := multipart.NewReader(got.Body, params["boundary"]), []string{}
		for {
			part, err := parts.NextRawPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			text, err := io.ReadAll(quotedprintable.NewReader(part))
			if err != nil {
				t.Fatal(err)
			}
			texts = append(texts, strings.ReplaceAll(string(text), "\r\n", "\n"))
		}
		if want := rendered(); len(texts) != 2 || texts[0] != want.Text || texts[1] != want.HTML {
			t.Error("the two parts do not carry the rendered text")
		}
	})

	t.Run("refusals and temporary failures", func(t *testing.T) {
		for _, tc := range []struct {
			name, verb, reply string
			want              notice.Reason // "" = temporary
		}{
			{"recipient refused", "RCPT", "550 no such user", notice.RecipientRefused},
			{"recipient later", "RCPT", "451 later", ""},
			{"message refused", "END", "554 refused", notice.ChannelUnavailable},
			{"message later", "END", "452 later", ""},
			{"login refused", "AUTH", "535 no", ""},
			{"sender refused", "MAIL", "550 no", ""},
			{"server closes", "MAIL", "421 closing", ""},
			{"connection lost", "RCPT", "drop", ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s := newServer(t)
				s.answer(tc.verb, tc.reply)
				c, _ := adapter(t, s)
				result, err := c.Send(context.Background(), message(), rendered())
				if err == nil || result.State != "" {
					t.Fatalf("got %+v, %v", result, err)
				}
				if got := refusedFor(err); got != tc.want {
					t.Errorf("reason %q, want %q (%v)", got, tc.want, err)
				}
			})
		}
	})

	t.Run("no login without encryption", func(t *testing.T) {
		s := newServer(t)
		s.noTLS = true
		c, _ := adapter(t, s)
		if _, err := c.Send(context.Background(), message(), rendered()); err == nil {
			t.Fatal("sent over a plain connection")
		}
		if commands, _, _ := s.seen(); strings.Contains(strings.Join(commands, "\n"), "AUTH") {
			t.Error("the login went over a plain connection")
		}
	})

	t.Run("no login to a server with a foreign certificate", func(t *testing.T) {
		s := newServer(t)
		c, _ := adapter(t, s)
		c.roots = x509.NewCertPool()
		if _, err := c.Send(context.Background(), message(), rendered()); err == nil || s.login != "" {
			t.Fatalf("the certificate is not checked: %v", err)
		}
	})

	t.Run("a cancelled call ends", func(t *testing.T) {
		s := newServer(t)
		c, _ := adapter(t, s)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := c.Send(ctx, message(), rendered()); err == nil || refusedFor(err) != "" {
			t.Fatalf("got %v", err)
		}
		if c.breaker.failures != 0 {
			t.Error("a cancelled call counts against the server")
		}
	})

	t.Run("the breaker opens and closes", func(t *testing.T) {
		s := newServer(t)
		s.answer("MAIL", "421 closing")
		c, now := adapter(t, s)
		send := func() error { _, err := c.Send(context.Background(), message(), rendered()); return err }
		var later *channel.Later
		for i := 0; i < breakerLimit; i++ {
			if err := send(); err == nil || errors.As(err, &later) {
				t.Fatalf("attempt %d: got %v", i+1, err)
			}
		}
		if err := send(); !errors.As(err, &later) || later.After != breakerPause {
			t.Fatalf("the breaker is not open: %v", err)
		}
		if _, _, sessions := s.seen(); sessions != breakerLimit {
			t.Errorf("the open breaker let %d connections through", sessions-breakerLimit)
		}
		now.advance(breakerPause)
		if err := send(); err == nil || errors.As(err, new(*channel.Later)) {
			t.Fatalf("no attempt after the pause: %v", err)
		}
		if err := send(); !errors.As(err, new(*channel.Later)) {
			t.Fatalf("a failed attempt after the pause does not open it again: %v", err)
		}
		now.advance(breakerPause)
		s.answer("MAIL", "")
		if err := send(); err != nil {
			t.Fatalf("the attempt after the pause: %v", err)
		}
		if err := send(); err != nil {
			t.Fatalf("the breaker is not closed: %v", err)
		}
	})

	t.Run("a refused recipient does not open the breaker", func(t *testing.T) {
		s := newServer(t)
		s.answer("RCPT", "550 no such user")
		c, _ := adapter(t, s)
		for i := 0; i < breakerLimit+2; i++ {
			if _, err := c.Send(context.Background(), message(), rendered()); refusedFor(err) != notice.RecipientRefused {
				t.Fatalf("attempt %d: got %v", i+1, err)
			}
		}
	})
}

func TestBreakerLetsOneTrialThrough(t *testing.T) {
	now := &fakeClock{now: time.Unix(1000, 0)}
	b := &breaker{clock: now}
	for i := 0; i < breakerLimit; i++ {
		b.leave(false)
	}
	now.advance(breakerPause)
	if b.enter() != 0 {
		t.Fatal("no trial after the pause")
	}
	if b.enter() == 0 {
		t.Fatal("a second trial at the same time")
	}
	b.abandon()
	if b.enter() != 0 {
		t.Fatal("an abandoned trial blocks the next one")
	}
}

func TestHeaderInjection(t *testing.T) {
	const extra = "Bcc: other@example.org"
	t.Run("address", func(t *testing.T) {
		s := newServer(t)
		c, _ := adapter(t, s)
		for _, address := range []string{
			recipient + "\r\n" + extra, recipient + "\n" + extra, recipient + ", other@example.org",
			"Name <" + recipient + ">", "<" + recipient + ">", recipient + "> SIZE=1", "", "no-address",
		} {
			m := message()
			m.Request.To.Mail = address
			if _, err := c.Send(context.Background(), m, rendered()); refusedFor(err) != notice.RecipientRefused {
				t.Errorf("%q is not refused: %v", address, err)
			}
		}
		if _, _, sessions := s.seen(); sessions != 0 {
			t.Error("a bad address reached the server")
		}
	})
	t.Run("notice id", func(t *testing.T) {
		s := newServer(t)
		c, _ := adapter(t, s)
		m := message()
		m.NoticeID = noticeID + "\r\n" + extra
		if _, err := c.Send(context.Background(), m, rendered()); err == nil {
			t.Error("a line break in the notice id is accepted")
		}
	})
	t.Run("name and subject", func(t *testing.T) {
		for _, lineBreak := range []string{"\r\n", "\n", "\r", "\u2028", "\u0085"} {
			s := newServer(t)
			c, _ := adapter(t, s)
			m, r := message(), rendered()
			m.CallerName = "Example" + lineBreak + extra
			r.Subject = "Subject" + lineBreak + extra
			if _, err := c.Send(context.Background(), m, r); err != nil {
				t.Fatal(err)
			}
			_, raw, _ := s.seen()
			got, err := netmail.ReadMessage(strings.NewReader(raw))
			if err != nil {
				t.Fatal(err)
			}
			if got.Header.Get("Bcc") != "" {
				t.Errorf("%q made a header", lineBreak)
			}
			if a, err := got.Header.AddressList("From"); err != nil || len(a) != 1 || a[0].Address != from {
				t.Errorf("%q changed the sender (%v)", lineBreak, err)
			}
		}
	})
}

func TestErrorsNameNoAddress(t *testing.T) {
	for _, code := range []string{"421", "451", "550"} {
		for _, verb := range []string{"EHLO", "STARTTLS", "AUTH", "MAIL", "RCPT", "DATA", "END"} {
			s := newServer(t)
			s.answer(verb, code+" <"+recipient+"> "+secret+" placeholder")
			c, _ := adapter(t, s)
			_, err := c.Send(context.Background(), message(), rendered())
			if err == nil {
				t.Errorf("%s at %s: no error", code, verb)
				continue
			}
			for _, word := range []string{recipient, "owner", secret, "placeholder"} {
				if strings.Contains(err.Error(), word) {
					t.Errorf("%s at %s: the error repeats the server's sentence", code, verb)
				}
			}
		}
	}
	// An answer that is no SMTP line at all.
	s := newServer(t)
	s.answer("RCPT", recipient+" "+secret)
	c, _ := adapter(t, s)
	_, err := c.Send(context.Background(), message(), rendered())
	if err == nil || bytes.ContainsAny([]byte(err.Error()), "@") || strings.Contains(err.Error(), secret) {
		t.Error("a malformed answer is repeated in the error")
	}
}

// operatorText shows which operator the channel hands to the catalogue.
type operatorText struct{}

func (operatorText) Render(_ string, m channel.Message) (channel.Rendered, error) {
	return channel.Rendered{Text: m.Operator}, nil
}

func TestRenderNamesTheDomainOfTheVisibleSender(t *testing.T) {
	c := New(Config{
		From:         netmail.Address{Address: "no-reply@notify.example.com"},
		BounceDomain: "bounce.example.com",
	}, operatorText{}, nil, nil)
	got, err := c.Render(context.Background(), message())
	if err != nil || got.Text != "notify.example.com" {
		t.Fatalf("got %q, %v", got.Text, err)
	}
}

func TestRenderAsksForTheMailText(t *testing.T) {
	s := newServer(t)
	c, _ := adapter(t, s)
	got, err := c.Render(context.Background(), message())
	if err != nil || got.Subject != "subject" || c.Name() != "mail" {
		t.Fatalf("got %+v, %v", got, err)
	}
	if !c.Carries(notice.Recipient{Mail: recipient}) || c.Carries(notice.Recipient{Phone: "1"}) {
		t.Error("the channel carries mail addresses only")
	}
}

type productText struct{}

func (productText) Render(string, channel.Message) (channel.Rendered, error) {
	return channel.Rendered{Subject: "of the product"}, nil
}

// The mail of a product names the product, also where the Sovereign has a name
// for its own mail.
func TestMailOfAProductCarriesItsName(t *testing.T) {
	s := newServer(t)
	c, _ := adapter(t, s)
	c.cfg.From.Name = "Platform"
	m := message()
	m.CallerName, m.Texts = "Acme Shop", productText{}
	if page, err := c.Render(context.Background(), m); err != nil || page.Subject != "of the product" {
		t.Errorf("rendered %q, %v", page.Subject, err)
	}
	if _, err := c.Send(context.Background(), m, rendered()); err != nil {
		t.Fatal(err)
	}
	_, raw, _ := s.seen()
	got, err := netmail.ReadMessage(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if a, err := got.Header.AddressList("From"); err != nil || len(a) != 1 || a[0].Address != from || a[0].Name != "Acme Shop" {
		t.Errorf("From is %v (%v)", a, err)
	}
}
