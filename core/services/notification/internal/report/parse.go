package report

import (
	"bufio"
	"encoding/base64"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/mail"
	"net/textproto"
	"strings"

	"github.com/openova-io/openova/core/services/notification/internal/notice"
	"github.com/openova-io/openova/core/services/notification/internal/store"
)

var (
	errNoReport = errors.New("not a delivery report")
	errNoNews   = errors.New("the report proves no delivery and no failure")
)

// parse reads a delivery report (RFC 3464 inside RFC 6522). One notice has one
// recipient, so the first group that names an action is the answer. Nothing of
// the message is repeated in an error: it holds the recipient's address.
func parse(message io.Reader) (store.Reported, error) {
	m, err := mail.ReadMessage(message)
	if err != nil {
		return store.Reported{}, errNoReport
	}
	kind, params, err := mime.ParseMediaType(m.Header.Get("Content-Type"))
	if err != nil || kind != "multipart/report" || params["boundary"] == "" {
		return store.Reported{}, errNoReport
	}
	parts := multipart.NewReader(m.Body, params["boundary"])
	for {
		part, err := parts.NextPart() // decodes quoted-printable
		if err != nil {
			return store.Reported{}, errNoReport
		}
		kind, _, err := mime.ParseMediaType(part.Header.Get("Content-Type"))
		if err != nil || (kind != "message/delivery-status" && kind != "message/global-delivery-status") {
			continue
		}
		var body io.Reader = part
		if strings.EqualFold(strings.TrimSpace(part.Header.Get("Content-Transfer-Encoding")), "base64") {
			body = base64.NewDecoder(base64.StdEncoding, part)
		}
		return status(body)
	}
}

func status(body io.Reader) (store.Reported, error) {
	groups := textproto.NewReader(bufio.NewReader(body))
	for {
		group, err := groups.ReadMIMEHeader()
		if action := word(group.Get("Action")); action != "" {
			return reported(action, word(group.Get("Status")), group.Get("Diagnostic-Code"))
		}
		if err != nil {
			return store.Reported{}, errNoReport
		}
	}
}

// word is the value of a field without the comment that may follow it.
func word(field string) string {
	field, _, _ = strings.Cut(strings.TrimSpace(field), " ")
	return strings.ToLower(field)
}

func reported(action, code, diagnostic string) (store.Reported, error) {
	switch action {
	case "delivered":
		return store.Reported{State: notice.Delivered}, nil
	case "delayed":
		return store.Reported{State: notice.Sent, Delivery: notice.Waiting}, nil
	case "failed":
		return store.Reported{State: notice.Failed, Reason: reason(code, diagnostic)}, nil
	case "relayed", "expanded":
		return store.Reported{}, errNoNews
	}
	return store.Reported{}, errNoReport
}

// reason follows the subject of the status code (RFC 3463): .1 is the address,
// .2 the mailbox. A server that answers without such a code is reported as 5.0.0
// or 5.5.0; its reply code (RFC 5321) then says whether it refused the mailbox. A
// server that never answered is 5.0.0 too, without a reply code. Every other
// subject, and a temporary fault that lasted too long, says nothing about the
// recipient.
func reason(code, diagnostic string) notice.Reason {
	if strings.HasPrefix(code, "5.1.") || strings.HasPrefix(code, "5.2.") {
		return notice.RecipientRefused
	}
	if kind, reply, _ := strings.Cut(diagnostic, ";"); (code == "5.0.0" || code == "5.5.0") && strings.EqualFold(strings.TrimSpace(kind), "smtp") {
		switch word(reply) {
		case "550", "551", "552", "553":
			return notice.RecipientRefused
		}
	}
	return notice.ChannelUnavailable
}
