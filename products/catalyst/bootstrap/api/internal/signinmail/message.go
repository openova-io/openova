// message.go sends a sign-in code: over SMTP to the server that Resolve names,
// or through a notification service (notice.go), when MAIL_MODE is "parent" or
// this API is a registered caller of one (notifycallers.IsCaller).
package signinmail

import (
	"context"
	"errors"
	"fmt"
	"mime/quotedprintable"
	"net/smtp"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/openova-io/openova/core/controllers/pkg/mailsettings"
	servicemail "github.com/openova-io/openova/core/services/shared/mailsettings"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handoverjwt"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/notifycallers"
)

// CodeTTL is how long a sign-in code is valid.
const CodeTTL = 10 * time.Minute

// Message assembles the full RFC 5322 message (headers + RFC
// 2046 multipart/alternative body) for a sign-in-code mail. Factored
// out of Send so tests can assert on the wire format
// without an SMTP dial.
func Message(from, to, subject, plain, html, boundary string) string {
	headers := strings.Join([]string{
		// RFC 5322 §3.6.1: Date is a REQUIRED originator field; Stalwart
		// relays as-is, so its absence breaks client sorting/threading
		// and feeds spam scoring (#5104 facet C).
		"Date: " + time.Now().Format(time.RFC1123Z),
		"From: OpenOva Platform <" + from + ">",
		"To: " + to,
		"Subject: " + subject,
		// RFC 5322 §3.6.4: the composer names the message, under the domain
		// of the sender. A message without the field is scored as spam, and a
		// server that adds one uses its own host name.
		"Message-ID: <" + uuid.NewString() + "@" + domainOf(from) + ">",
		// RFC 3834: no vacation answer to a code.
		"Auto-Submitted: auto-generated",
		"MIME-Version: 1.0",
		"Content-Type: multipart/alternative; boundary=\"" + boundary + "\"",
	}, "\r\n")
	body := strings.Join([]string{
		"",
		"--" + boundary,
		"Content-Type: text/plain; charset=utf-8",
		"Content-Transfer-Encoding: quoted-printable",
		"",
		quoted(plain),
		"--" + boundary,
		"Content-Type: text/html; charset=utf-8",
		"Content-Transfer-Encoding: quoted-printable",
		"",
		quoted(html),
		"--" + boundary + "--",
		"",
	}, "\r\n")
	return headers + "\r\n" + body
}

// quoted encodes a part as quoted-printable (RFC 2045 §6.7): the page holds
// characters outside ASCII, which a part declared 7bit must not.
func quoted(text string) string {
	var out strings.Builder
	w := quotedprintable.NewWriter(&out)
	// A strings.Builder never fails a write.
	_, _ = w.Write([]byte(text))
	_ = w.Close()
	return out.String()
}

// Subject is the subject line of the sign-in mail. It never holds the code: a
// sign-in code is a credential, and mail servers log subjects (ADR-0044).
const Subject = "Your OpenOva sign-in code"

// CodeFontSize is the size the HTML body sets the code in: the normal type of
// the notification service's sign-in notice, not a display size.
const CodeFontSize = "18px"

// Compose builds the whole sign-in mail for one code. The code stands in both
// bodies and in no header. loginURL is the page the text names, empty for none.
func Compose(from, to, pin, loginURL, boundary string) string {
	return Message(from, to, Subject, PlainText(pin, loginURL), HTML(pin, loginURL), boundary)
}

// Send sends a multipart MIME email (text + HTML) with the 6-digit code in
// its body: brand mark, the code in normal type, expiration notice. The
// plaintext alternative covers email clients that block HTML.
//
// Per founder rule on #688: NO magic-link URL (no token, no auto-login
// query string). The login URL is shown only as informational text so
// the operator pastes the code into the on-screen 6-box input.
func Send(to, pin string) error {
	return send(to, pin, LoginURL(), "")
}

// SendStorefront sends the code of a customer who signs in at the storefront,
// on the way Send takes. Its text names no page: the customer enters the code
// where they asked for it, which is never the login page of the console. Its
// codes count against the storefront's own allowance at the notification
// service, so a crowd there leaves the console's alone.
func SendStorefront(to, pin string) error {
	return send(to, pin, "", "storefront")
}

// send sends the code. loginURL is the page the mail server's text names,
// empty for none; a notice has the text of the notification service and counts
// there against allowance (sendPinNotice).
func send(to, pin, loginURL, allowance string) error {
	if len(pin) != 6 {
		return errors.New("sign-in mail: pin must be 6 digits")
	}
	mail, notice := wayOf(context.Background(), to)
	if notice {
		return sendPinNotice(to, pin, allowance)
	}
	if mail.Refused != nil {
		return fmt.Errorf("sign-in mail: refused: %w", mail.Refused)
	}
	from := mail.From

	// RFC 2046 multipart/alternative — clients render HTML when they
	// support it, fall back to plain otherwise. Boundary is a UUID so it
	// can never collide with body content.
	boundary := strings.ReplaceAll(uuid.NewString(), "-", "")
	msg := Compose(from, to, pin, loginURL, boundary)

	var authMethod smtp.Auth
	if mail.User != "" && mail.Pass != "" {
		authMethod = smtp.PlainAuth("", mail.User, mail.Pass, mail.Host)
	}

	return servicemail.SendMail(mail.Addr(), authMethod, from, []string{to}, []byte(msg))
}

// wayOf says whether the notification service carries a code to this address,
// and names the mail server for the case that it does not.
func wayOf(ctx context.Context, to string) (mail Settings, notice bool) {
	// A registered caller of a notification service sends the code there,
	// whatever the mail mode; a code the service refused is an error, never a
	// mail over SMTP. Only a mailbox on this Sovereign's own mail server stays
	// with that server: the service cannot reach it.
	if notifycallers.IsCaller(os.Getenv) && !onOwnMailServer(ctx, to) {
		return Settings{}, true
	}
	// The Sovereign's own mail server, read live (see Resolve).
	mail = Resolve(ctx)
	// MAIL_MODE parent: this Sovereign submits no mail over SMTP; its
	// notification service carries the code (ADR-0044).
	return mail, errors.Is(mail.Refused, mailsettings.ErrParent)
}

// LoginURL returns the console login URL the PIN email body
// should direct the operator to, on the console origin of
// handoverjwt.OwnIssuer(): chroot mode (SOVEREIGN_FQDN set) sends tenant users
// to THEIR Sovereign, `https://console.<fqdn>/login`, where the PIN unlocks the
// workspace they signed up for; mothership mode (SOVEREIGN_FQDN unset) keeps
// `/sovereign/login`, operator sign-in on Catalyst-Zero.
//
// TBD-A68 (#1994, 2026-05-19): pre-fix the URL was hardcoded to
// the mothership's `/sovereign/login` regardless of which deployment
// mode the catalyst-api ran in, which sent every Sovereign tenant
// straight back to the mothership login form and made PIN sign-in a
// dead end on franchised Sovereigns.
func LoginURL() string {
	if strings.TrimSpace(os.Getenv("SOVEREIGN_FQDN")) != "" {
		return handoverjwt.OwnIssuer() + "/login"
	}
	return handoverjwt.OwnIssuer() + "/sovereign/login"
}

// PlainText is the text/plain alternative — terse, copy-friendly,
// single-shot copy of the 6-digit code. An empty loginURL names no page.
func PlainText(pin, loginURL string) string {
	where := "Enter it at " + loginURL
	if loginURL == "" {
		where = "Enter it on the page where you asked for it."
	}
	return "Your OpenOva sign-in code is:\r\n\r\n" +
		"  " + pin + "\r\n\r\n" +
		where + "\r\n" +
		"This code expires in 10 minutes.\r\n\r\n" +
		"If you didn't request this, you can ignore this email."
}

// HTML renders the polished verification-code email. Inline
// styles only — no <style> blocks, no external assets — Gmail and
// Outlook web both strip <head>/<style>. Width pinned at 480px so the
// card looks correct in narrow webmail panes and on phones.
//
// Visual pattern (Apple iCloud / Stripe):
//   - White card on neutral background
//   - Brand mark + "OpenOva" wordmark at the top
//   - Headline "Your sign-in code"
//   - The 6-digit code in normal type (CodeFontSize), as the notification
//     service's sign-in notice shows it (ADR-0044)
//   - Expiration line + ignore-if-not-you safety line below
//   - Footer credit line
//
// An empty loginURL names no page.
func HTML(pin, loginURL string) string {
	const (
		bg      = "#f5f6f8"
		card    = "#ffffff"
		border  = "#e3e6eb"
		textPri = "#0b0d12"
		textSec = "#5f6470"
		brand   = "#3357ff"
		codeBg  = "#f0f3ff"
		codeFg  = "#0b0d12"
	)
	// Display host = the URL stripped of scheme + path so the visible
	// hyperlink text reads `console.<fqdn>` (or the mothership's own host on
	// the mothership) rather than the full URL.
	loginHost := loginURL
	loginHost = strings.TrimPrefix(loginHost, "https://")
	loginHost = strings.TrimPrefix(loginHost, "http://")
	if i := strings.Index(loginHost, "/"); i >= 0 {
		loginHost = loginHost[:i]
	}
	where := `at <a href="` + loginURL + `" style="color:` + brand + `;text-decoration:none;font-weight:500;">` + loginHost + `</a>`
	if loginURL == "" {
		where = "on the page where you asked for it"
	}
	return `<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Your OpenOva sign-in code</title></head>
<body style="margin:0;padding:32px 16px;background:` + bg + `;font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,Helvetica,Arial,sans-serif;color:` + textPri + `;">
  <table role="presentation" align="center" cellspacing="0" cellpadding="0" border="0" width="480" style="max-width:480px;margin:0 auto;">
    <tr><td style="padding:0 0 20px 0;text-align:center;">
      <span style="display:inline-flex;align-items:center;gap:8px;font-size:14px;font-weight:600;color:` + textPri + `;letter-spacing:-0.01em;">
        <span style="display:inline-block;width:22px;height:22px;border-radius:6px;background:` + brand + `;line-height:22px;color:#fff;font-weight:700;">∞</span>
        OpenOva
      </span>
    </td></tr>
    <tr><td style="background:` + card + `;border:1px solid ` + border + `;border-radius:14px;padding:32px 32px 28px 32px;">
      <h1 style="margin:0 0 6px 0;font-size:20px;font-weight:600;letter-spacing:-0.01em;color:` + textPri + `;">Your sign-in code</h1>
      <p style="margin:0 0 24px 0;font-size:14px;line-height:1.55;color:` + textSec + `;">Enter this 6-digit code ` + where + ` to finish signing in.</p>
      <p style="margin:0;padding:12px 16px;background:` + codeBg + `;border:1px solid ` + border + `;border-radius:6px;font-size:` + CodeFontSize + `;line-height:26px;color:` + codeFg + `;">Your sign-in code: <strong>` + pin + `</strong></p>
      <p style="margin:18px 0 0 0;font-size:13px;line-height:1.5;color:` + textSec + `;">This code expires in 10 minutes. If you didn't request this, you can safely ignore this email — your account stays secure.</p>
    </td></tr>
    <tr><td style="padding:18px 0 0 0;text-align:center;font-size:12px;color:#8e94a3;">
      Sent by OpenOva Platform · <a href="https://openova.io" style="color:#8e94a3;text-decoration:underline;">openova.io</a>
    </td></tr>
  </table>
</body>
</html>`
}
