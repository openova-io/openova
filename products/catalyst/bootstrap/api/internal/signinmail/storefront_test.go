package signinmail

import (
	"io"
	"mime/quotedprintable"
	"net"
	"net/textproto"
	"strings"
	"testing"

	"k8s.io/client-go/kubernetes/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/notifycallers"
)

// takingMailServer takes one message and gives it to the channel.
func takingMailServer(t *testing.T) (host, port string, taken <-chan string) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	out := make(chan string, 1)
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		c := textproto.NewConn(conn)
		_ = c.PrintfLine("220 mail.example.test")
		for {
			line, err := c.ReadLine()
			if err != nil {
				return
			}
			switch verb, _, _ := strings.Cut(line, " "); strings.ToUpper(verb) {
			case "EHLO":
				_ = c.PrintfLine("250-mail.example.test\r\n250 AUTH PLAIN")
			case "AUTH":
				_ = c.PrintfLine("235 welcome")
			case "DATA":
				_ = c.PrintfLine("354 go on")
				text, err := io.ReadAll(c.DotReader())
				if err != nil {
					return
				}
				out <- string(text)
				_ = c.PrintfLine("250 taken")
			case "QUIT":
				_ = c.PrintfLine("221 bye")
				return
			default:
				_ = c.PrintfLine("250 ok")
			}
		}
	}()
	host, port, err = net.SplitHostPort(l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return host, port, out
}

// On an installation without a notification service the Sovereign's own mail
// server carries both codes. The mail of a storefront customer names no page of
// the console: they enter the code where they asked for it.
func TestSendStorefront_NamesNoConsolePage(t *testing.T) {
	const console = "console.t1.example.test"
	for name, c := range map[string]struct {
		send func(to, pin string) error
		page bool
	}{
		"console":    {Send, true},
		"storefront": {SendStorefront, false},
	} {
		t.Run(name, func(t *testing.T) {
			host, port, taken := takingMailServer(t)
			t.Setenv(notifycallers.EnvURL, "")
			t.Setenv("SOVEREIGN_FQDN", "t1.example.test")
			withClient(t, fake.NewSimpleClientset(mailSecret(map[string]string{
				"smtp-host": host, "smtp-port": port, "smtp-from": "noreply@t1.example.test",
				"smtp-user": "noreply", "smtp-pass": "generated-in-cluster",
			})), nil)

			if err := c.send("customer@example.org", "481516"); err != nil {
				t.Fatalf("send: %v", err)
			}
			mail := <-taken
			decoded, err := io.ReadAll(quotedprintable.NewReader(strings.NewReader(mail)))
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{"Message-ID: <", "Content-Transfer-Encoding: quoted-printable", "481516"} {
				if !strings.Contains(mail, want) {
					t.Errorf("the mail has no %q", want)
				}
			}
			if got := strings.Contains(string(decoded), console); got != c.page {
				t.Errorf("the mail names the console: %v, want %v", got, c.page)
			}
			if got := strings.Count(string(decoded), "on the page where you asked for it"); (got == 2) == c.page {
				t.Errorf("%d of the 2 parts say where the code was asked for", got)
			}
		})
	}
}
