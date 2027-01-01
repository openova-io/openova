package mailsettings

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/smtp"
	"strings"
)

// ErrNoTLS says that the mail server offers no encryption, so that nobody can
// check whom the mail would go to.
var ErrNoTLS = errors.New("the mail server offers no STARTTLS: no mail is sent to a server whose certificate cannot be checked")

// CertificateName returns the name the certificate of the mail server must
// carry. It is the name that is dialled, with one exception: a server dialled
// by its Service name inside the cluster shows the certificate of its public
// mail name, because no public authority signs a Service name. That name is
// mail.<domain of the sender>, on the parent as on every Sovereign.
func CertificateName(host, from string) string {
	if strings.HasSuffix(host, ".svc.cluster.local") {
		return "mail." + SenderDomain(from)
	}
	return host
}

// SendMail submits one message. It takes the place of net/smtp's function of
// the same name, which greets every server as "localhost", checks the
// certificate against a Service name no certificate carries, and sends in the
// clear when the server offers no encryption. A refusal of the server stays a
// *textproto.Error in the chain of the returned error.
func SendMail(addr string, auth smtp.Auth, from string, to []string, msg []byte) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("mail server address: %w", err)
	}
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		return fmt.Errorf("smtp dial: %w", err)
	}
	return submit(conn, host, nil, auth, from, to, msg)
}

// submit speaks SMTP on conn and closes it. roots nil means the system's
// authorities.
func submit(conn net.Conn, host string, roots *x509.CertPool, auth smtp.Auth, from string, to []string, msg []byte) error {
	c, err := smtp.NewClient(conn, host)
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("smtp greeting: %w", err)
	}
	defer func() { _ = c.Close() }()
	if err := c.Hello(SenderDomain(from)); err != nil {
		return fmt.Errorf("smtp ehlo: %w", err)
	}
	if offered, _ := c.Extension("STARTTLS"); offered {
		name := CertificateName(host, from)
		if err := c.StartTLS(&tls.Config{ServerName: name, RootCAs: roots, MinVersion: tls.VersionTLS12}); err != nil {
			var untrusted *tls.CertificateVerificationError
			if errors.As(err, &untrusted) {
				return fmt.Errorf("the mail server %s is refused, its certificate does not prove the name %s: %w", host, name, err)
			}
			return fmt.Errorf("smtp starttls: %w", err)
		}
	} else if !ownMachine(host) {
		return fmt.Errorf("%s: %w", host, ErrNoTLS)
	}
	if auth != nil {
		if err := c.Auth(auth); err != nil {
			return fmt.Errorf("smtp auth: %w", err)
		}
	}
	if err := c.Mail(from); err != nil {
		return fmt.Errorf("smtp mail: %w", err)
	}
	for _, one := range to {
		if err := c.Rcpt(one); err != nil {
			return fmt.Errorf("smtp rcpt: %w", err)
		}
	}
	w, err := c.Data()
	if err != nil {
		return fmt.Errorf("smtp data: %w", err)
	}
	if _, err := w.Write(msg); err != nil {
		return fmt.Errorf("smtp write: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("smtp close data: %w", err)
	}
	// The server has the message: how the connection ends changes nothing, and
	// an error here would make the caller send it a second time.
	_ = c.Quit()
	return nil
}

// ownMachine names the hosts whose connection never leaves the machine, as
// net/smtp's PlainAuth does: a developer's mail catcher needs no certificate.
func ownMachine(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}
