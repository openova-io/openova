// Package mail is the channel adapter that hands a message to the mail server
// of this Sovereign over SMTP submission (ADR-0044 N6, N12).
package mail

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	netmail "net/mail"
	"net/smtp"
	"net/textproto"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/openova-io/openova/core/services/notification/internal/channel"
	"github.com/openova-io/openova/core/services/notification/internal/clock"
	"github.com/openova-io/openova/core/services/notification/internal/dkim"
	"github.com/openova-io/openova/core/services/notification/internal/notice"
)

const (
	// attemptLimit is shorter than the lease of a delivery row, so that no
	// second replica starts the same attempt while this one runs.
	attemptLimit = 8 * time.Second
	portTLS      = "465" // TLS from the first byte; every other port uses STARTTLS
)

// noticeIDForm keeps the notice id one plain word in the envelope sender and
// in the Message-ID.
var noticeIDForm = regexp.MustCompile(`^[0-9A-Za-z]{1,64}$`)

// Config is where and as whom the adapter submits.
type Config struct {
	Host string
	Port string
	From netmail.Address // no-reply@notify.<domain>; see ParseSender

	// BounceDomain gives every notice an envelope sender of its own,
	// <notice id>@<BounceDomain>, so that a later bounce names its notice.
	// Empty: the envelope sender is the address of From. A mail server may let
	// a login send only as its own address, and refuses any other sender;
	// addresses per notice need a sender domain of the service's own there,
	// which is the next step for such a Sovereign.
	BounceDomain string

	UserFile     string // mounted files, read at each connection
	PasswordFile string
}

// ParseSender reads the sender of the configuration: a bare address, or
// "Name <address>". The error does not repeat the value.
func ParseSender(s string) (netmail.Address, error) {
	s = strings.TrimSpace(s)
	if bare, ok := bareAddress(s); ok {
		return netmail.Address{Address: bare}, nil
	}
	wrong := errors.New(`mail: the sender is neither an address nor "Name <address>"`)
	if strings.ContainsFunc(s, unicode.IsControl) || !strings.HasSuffix(s, ">") {
		return netmail.Address{}, wrong
	}
	parsed, err := netmail.ParseAddress(s)
	if err != nil || oneLine(parsed.Name) == "" {
		return netmail.Address{}, wrong
	}
	bare, ok := bareAddress(parsed.Address)
	if !ok {
		return netmail.Address{}, wrong
	}
	return netmail.Address{Name: oneLine(parsed.Name), Address: bare}, nil
}

// domain is the service's own name towards the mail server and the right side
// of each Message-ID.
func (c Config) domain() string {
	if c.BounceDomain != "" {
		return c.BounceDomain
	}
	return c.From.Address[strings.LastIndex(c.From.Address, "@")+1:]
}

// Domains are the domains this service itself sends as, each of them once: the
// address for returned mail has the sender's own domain as a rule.
func (c Config) Domains() []string {
	from, returned := c.From.Address[strings.LastIndex(c.From.Address, "@")+1:], c.domain()
	if strings.EqualFold(from, returned) {
		return []string{from}
	}
	return []string{from, returned}
}

// envelopeSender is the address a bounce of this message goes to.
func (c Config) envelopeSender(messageID string) string {
	if c.BounceDomain != "" {
		return messageID
	}
	return c.From.Address
}

// Senders knows which products send from a domain of their own.
type Senders interface {
	// Sender returns that domain with its key, or nil: the mail then leaves
	// from the sender of the configuration.
	Sender(ctx context.Context, callerID, account string) (*dkim.Signer, error)
}

// Channel is the adapter.
type Channel struct {
	cfg     Config
	render  channel.Renderer
	senders Senders
	clock   clock.Clock
	breaker *breaker
	roots   *x509.CertPool // nil = the system's; set by the tests
}

var _ channel.Channel = (*Channel)(nil)

// New returns the adapter.
func New(cfg Config, render channel.Renderer, senders Senders, c clock.Clock) *Channel {
	return &Channel{cfg: cfg, render: render, senders: senders, clock: c, breaker: &breaker{clock: c}}
}

// Name is "mail".
func (*Channel) Name() string { return "mail" }

// Carries says whether the recipient has a mail address.
func (*Channel) Carries(to notice.Recipient) bool { return strings.TrimSpace(to.Mail) != "" }

// Render makes the text from the catalogue. The text names the domain of the
// visible sender as the one who operates the service.
func (c *Channel) Render(_ context.Context, m channel.Message) (channel.Rendered, error) {
	m.Operator = c.cfg.From.Address[strings.LastIndex(c.cfg.From.Address, "@")+1:]
	if m.Texts != nil {
		return m.Texts.Render(c.Name(), m)
	}
	return c.render.Render(c.Name(), m)
}

// Send submits the message once. Sent means that the mail server took it.
func (c *Channel) Send(ctx context.Context, m channel.Message, r channel.Rendered) (channel.Result, error) {
	to, ok := bareAddress(m.Request.To.Mail)
	if !ok {
		return channel.Result{}, &channel.Refusal{Reason: notice.RecipientRefused}
	}
	if !noticeIDForm.MatchString(m.NoticeID) {
		return channel.Result{}, errors.New("mail: the notice id cannot stand in a message id")
	}
	if _, ok := bareAddress(c.cfg.From.Address); !ok {
		return channel.Result{}, errors.New("mail: the sender address in the configuration is not an address")
	}
	// Only a product's own notice may carry a product's domain. The envelope
	// sender and the Message-ID stay the service's own, so a bounce comes back
	// here; the signature is what ties the mail to the domain in From.
	var signer *dkim.Signer
	if m.Texts != nil {
		var err error
		if signer, err = c.senders.Sender(ctx, m.CallerID, m.Account); err != nil {
			return channel.Result{}, fmt.Errorf("mail: the sender domain of the product cannot be read: %w", err)
		}
	}
	messageID := m.NoticeID + "@" + c.cfg.domain()
	body, err := c.compose(messageID, to, m, r, signer)
	if err != nil {
		return channel.Result{}, err
	}

	if wait := c.breaker.enter(); wait > 0 {
		return channel.Result{}, &channel.Later{After: wait}
	}
	attempt, cancel := context.WithTimeout(ctx, attemptLimit)
	defer cancel()
	serverAnswered, err := c.submit(attempt, c.cfg.envelopeSender(messageID), to, body)
	if !serverAnswered && errors.Is(ctx.Err(), context.Canceled) {
		c.breaker.abandon()
	} else {
		c.breaker.leave(serverAnswered)
	}
	if err != nil {
		return channel.Result{}, err
	}
	return channel.Result{State: notice.Sent, ProviderRef: messageID}, nil
}

// submit reports besides the error whether the server did its part: a refused
// recipient is an answer, a lost connection or a refused login is not.
func (c *Channel) submit(ctx context.Context, sender, to string, body []byte) (serverAnswered bool, err error) {
	client, err := c.connect(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = client.Close() }()
	defer context.AfterFunc(ctx, func() { _ = client.Close() })()

	reports := c.cfg.BounceDomain != "" && offersReports(client, c.cfg.domain())
	if err := client.Mail(sender); err != nil {
		return answered(err), stageError("the sender", err)
	}
	if !ascii(to) {
		if ok, _ := client.Extension("SMTPUTF8"); !ok {
			return true, &channel.Refusal{Reason: notice.RecipientRefused}
		}
	}
	if err := addRecipient(client, to, reports); err != nil {
		if permanent(err) {
			return true, &channel.Refusal{Reason: notice.RecipientRefused}
		}
		return answered(err), stageError("the recipient", err)
	}
	data, err := client.Data()
	if err != nil {
		return answered(err), stageError("the message", err)
	}
	if _, err := data.Write(body); err != nil {
		return false, stageError("the message", err)
	}
	if err := data.Close(); err != nil {
		if permanent(err) {
			return true, &channel.Refusal{Reason: notice.ChannelUnavailable}
		}
		return answered(err), stageError("the message", err)
	}
	// The server has the message; how the connection ends changes nothing.
	_ = client.Quit()
	return true, nil
}

// offersReports greets the server again and says whether it writes delivery
// reports (RFC 3461). A mail server may offer them only to a session that is
// logged in, and smtp.Client does not read the extensions again after the login.
// A server that refuses the second greeting is not asked for reports.
func offersReports(client *smtp.Client, domain string) bool {
	id, err := client.Text.Cmd("EHLO %s", domain)
	if err != nil {
		return false
	}
	client.Text.StartResponse(id)
	defer client.Text.EndResponse(id)
	_, answer, err := client.Text.ReadResponse(250)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(strings.Split(answer, "\n")[1:], func(line string) bool {
		return strings.EqualFold(strings.TrimSpace(line), "DSN")
	})
}

// addRecipient names the recipient and asks for the reports of the delivery,
// where they come back to the notice. A server that does not offer them still
// returns a mail that failed.
func addRecipient(client *smtp.Client, to string, reports bool) error {
	if !reports || strings.ContainsAny(to, "\r\n") {
		return client.Rcpt(to)
	}
	id, err := client.Text.Cmd("RCPT TO:<%s> NOTIFY=SUCCESS,FAILURE,DELAY", to)
	if err != nil {
		return err
	}
	client.Text.StartResponse(id)
	defer client.Text.EndResponse(id)
	_, _, err = client.Text.ReadResponse(25)
	return err
}

// connect returns a client that is encrypted and logged in, or an error. The
// login never goes over a plain connection.
func (c *Channel) connect(ctx context.Context) (_ *smtp.Client, err error) {
	user, err := secretFile(c.cfg.UserFile)
	if err != nil {
		return nil, err
	}
	password, err := secretFile(c.cfg.PasswordFile)
	if err != nil {
		return nil, err
	}

	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort(c.cfg.Host, c.cfg.Port))
	if err != nil {
		return nil, fmt.Errorf("mail: the mail server is not reached: %w", err)
	}
	defer func() {
		if err != nil {
			_ = conn.Close()
		}
	}()
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			return nil, fmt.Errorf("mail: the mail server is not reached: %w", err)
		}
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	security := &tls.Config{ServerName: c.cfg.Host, RootCAs: c.roots, MinVersion: tls.VersionTLS12}
	implicit := c.cfg.Port == portTLS
	if implicit {
		secured := tls.Client(conn, security)
		if err := secured.HandshakeContext(ctx); err != nil {
			return nil, fmt.Errorf("mail: no encrypted connection to the mail server: %w", err)
		}
		conn = secured
	}
	client, err := smtp.NewClient(conn, c.cfg.Host)
	if err != nil {
		return nil, stageError("the greeting", err)
	}
	if err := client.Hello(c.cfg.domain()); err != nil {
		return nil, stageError("the greeting", err)
	}
	if !implicit {
		if ok, _ := client.Extension("STARTTLS"); !ok {
			return nil, errors.New("mail: the mail server offers no STARTTLS; the login is not sent in the clear")
		}
		if err := client.StartTLS(security); err != nil {
			return nil, stageError("STARTTLS", err)
		}
	}
	if err := client.Auth(smtp.PlainAuth("", user, password, c.cfg.Host)); err != nil {
		return nil, stageError("the login", err)
	}
	return client, nil
}

// compose writes the whole message. No value of a request can start a header:
// addresses are parsed, names and the subject are cleaned and encoded. The name
// in From is the configured one, or else the caller's; a product's own notice
// always names the product, and with a signer it leaves from the product's domain.
func (c *Channel) compose(messageID, to string, m channel.Message, r channel.Rendered, signer *dkim.Signer) ([]byte, error) {
	from, now := c.cfg.From, c.clock.Now().UTC()
	if signer != nil {
		from.Address = from.Address[:strings.LastIndex(from.Address, "@")+1] + signer.Domain
	}
	if from.Name == "" || m.Texts != nil {
		from.Name = oneLine(m.CallerName)
	}
	var out bytes.Buffer
	parts := multipart.NewWriter(&out)
	header := func(name, value string) { fmt.Fprintf(&out, "%s: %s\r\n", name, value) }
	header("From", from.String())
	header("To", (&netmail.Address{Address: to}).String())
	header("Subject", mime.QEncoding.Encode("utf-8", oneLine(r.Subject)))
	header("Date", now.Format(time.RFC1123Z))
	header("Message-ID", "<"+messageID+">")
	header("Auto-Submitted", "auto-generated")
	header("MIME-Version", "1.0")
	header("Content-Type", mime.FormatMediaType("multipart/alternative", map[string]string{"boundary": parts.Boundary()}))
	out.WriteString("\r\n")

	for _, part := range []struct{ kind, text string }{{"text/plain", r.Text}, {"text/html", r.HTML}} {
		if part.text == "" {
			continue
		}
		w, err := parts.CreatePart(textproto.MIMEHeader{
			"Content-Type":              {part.kind + "; charset=utf-8"},
			"Content-Transfer-Encoding": {"quoted-printable"},
		})
		if err != nil {
			return nil, fmt.Errorf("mail: %w", err)
		}
		text := quotedprintable.NewWriter(w)
		if _, err := io.WriteString(text, part.text); err != nil {
			return nil, fmt.Errorf("mail: %w", err)
		}
		if err := text.Close(); err != nil {
			return nil, fmt.Errorf("mail: %w", err)
		}
	}
	if err := parts.Close(); err != nil {
		return nil, fmt.Errorf("mail: %w", err)
	}
	if signer != nil {
		return signer.Sign(out.Bytes(), now)
	}
	return out.Bytes(), nil
}

// stageError never repeats the server's sentence: servers put the recipient
// into it, and some of them a piece of the message.
func stageError(stage string, err error) error {
	var reply *textproto.Error
	if errors.As(err, &reply) {
		return fmt.Errorf("mail: the mail server refused %s with status %d", stage, reply.Code)
	}
	var trust *tls.CertificateVerificationError
	if errors.As(err, &trust) {
		return fmt.Errorf("mail: the certificate of the mail server is not trusted: %w", trust.Err)
	}
	var network net.Error
	if errors.As(err, &network) && network.Timeout() {
		return fmt.Errorf("mail: the mail server did not answer in time at %s", stage)
	}
	return fmt.Errorf("mail: the connection to the mail server broke at %s", stage)
}

// answered says whether err is a reply of a server that goes on working. 421
// is its own word for "not now, for nobody".
func answered(err error) bool {
	var reply *textproto.Error
	return errors.As(err, &reply) && reply.Code != 421
}

func permanent(err error) bool {
	var reply *textproto.Error
	return errors.As(err, &reply) && reply.Code >= 500 && reply.Code <= 599
}

// bareAddress accepts one address and nothing around it.
func bareAddress(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if s == "" || strings.ContainsFunc(s, unicode.IsControl) {
		return "", false
	}
	parsed, err := netmail.ParseAddress(s)
	if err != nil || parsed.Address != s {
		return "", false
	}
	return s, true
}

// oneLine turns every control character and line separator into a space.
func oneLine(s string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return ' '
		}
		return r
	}, s))
}

func ascii(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool { return r > unicode.MaxASCII })
}

func secretFile(path string) (string, error) {
	raw, err := os.ReadFile(path) // #nosec G304 -- the path is the service's own configuration
	if err != nil {
		return "", fmt.Errorf("mail: the login of the mail server cannot be read: %w", err)
	}
	value := strings.TrimRight(string(raw), "\r\n")
	if value == "" {
		return "", errors.New("mail: the login of the mail server is empty")
	}
	return value, nil
}
