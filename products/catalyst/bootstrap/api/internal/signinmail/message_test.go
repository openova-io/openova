package signinmail

import (
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"strings"
	"testing"
	"time"
)

// TestPinEmailMessage_HasRFC5322DateHeader guards #5104 facet C: the
// live funnel walk proved sign-in-code mails arrive with NO Date
// header (msg.get('Date') == None on IMAP fetch) — Stalwart relays the
// message as-composed, so the composer must stamp the mandatory RFC
// 5322 Date originator field itself.
func TestPinEmailMessage_HasRFC5322DateHeader(t *testing.T) {
	msg := Message(
		"noreply@openova.io", "user@example.com",
		"Your OpenOva sign-in code: 123456",
		"plain body", "<p>html body</p>", "deadbeefboundary",
	)

	parsed, err := mail.ReadMessage(strings.NewReader(msg))
	if err != nil {
		t.Fatalf("composed message does not parse as RFC 5322: %v", err)
	}
	if _, err := parsed.Header.Date(); err != nil {
		t.Errorf("Date header missing or unparseable: %v (got %q)", err, parsed.Header.Get("Date"))
	}
	// The multipart contract must survive the refactor.
	if ct := parsed.Header.Get("Content-Type"); !strings.Contains(ct, "multipart/alternative") || !strings.Contains(ct, "deadbeefboundary") {
		t.Errorf("Content-Type lost multipart contract: %q", ct)
	}
}

// TestMessage_IdentifiesItself: each message carries its own Message-ID under
// the sender's domain and says that a program wrote it.
func TestMessage_IdentifiesItself(t *testing.T) {
	seen := map[string]bool{}
	for range 2 {
		parsed, err := mail.ReadMessage(strings.NewReader(Message(
			"noreply@sender.example.test", "user@example.com",
			"Your OpenOva sign-in code: 123456", "plain", "<p>html</p>", "deadbeefboundary")))
		if err != nil {
			t.Fatal(err)
		}
		id := parsed.Header.Get("Message-ID")
		left, ok := strings.CutSuffix(id, "@sender.example.test>")
		if !ok || len(left) < 2 || left[0] != '<' {
			t.Errorf("Message-ID = %q, want <unique>@ the sender's domain", id)
		}
		if seen[id] {
			t.Errorf("two messages share the Message-ID %q", id)
		}
		seen[id] = true
		if got := parsed.Header.Get("Auto-Submitted"); got != "auto-generated" {
			t.Errorf("Auto-Submitted = %q", got)
		}
	}
}

// TestMessage_PartsMatchTheirDeclaredEncoding: the message is ASCII on the
// wire in lines a mail server accepts, and both parts decode to the real texts.
func TestMessage_PartsMatchTheirDeclaredEncoding(t *testing.T) {
	const link = "https://console.example.test/login"
	plain, html := PlainText("123456", link), HTML("123456", link)
	msg := Message("noreply@sender.example.test", "user@example.com",
		"Your OpenOva sign-in code: 123456", plain, html, "deadbeefboundary")
	for i := range len(msg) {
		if msg[i] > 127 {
			t.Fatalf("byte %d of the message is not ASCII", i)
		}
	}
	for _, line := range strings.Split(msg, "\r\n") {
		if len(line) > 998 || strings.ContainsAny(line, "\r\n") {
			t.Errorf("a line breaks RFC 5322: %.60q", line)
		}
	}

	parsed, err := mail.ReadMessage(strings.NewReader(msg))
	if err != nil {
		t.Fatal(err)
	}
	_, params, err := mime.ParseMediaType(parsed.Header.Get("Content-Type"))
	if err != nil {
		t.Fatal(err)
	}
	parts := multipart.NewReader(parsed.Body, params["boundary"])
	for _, want := range []struct{ kind, text string }{{"text/plain", plain}, {"text/html", html}} {
		part, err := parts.NextRawPart()
		if err != nil {
			t.Fatalf("%s: %v", want.kind, err)
		}
		if got := part.Header.Get("Content-Type"); got != want.kind+"; charset=utf-8" {
			t.Errorf("part is %q, want %s", got, want.kind)
		}
		if got := part.Header.Get("Content-Transfer-Encoding"); got != "quoted-printable" {
			t.Errorf("%s is declared %q", want.kind, got)
		}
		text, err := io.ReadAll(quotedprintable.NewReader(part))
		if err != nil {
			t.Fatalf("%s: %v", want.kind, err)
		}
		if lf(string(text)) != lf(want.text) {
			t.Errorf("%s does not decode to the composed text", want.kind)
		}
	}
	if _, err := parts.NextRawPart(); err != io.EOF {
		t.Errorf("after the two parts: %v, want the end", err)
	}
}

func lf(text string) string { return strings.ReplaceAll(text, "\r\n", "\n") }

func TestNewULID(t *testing.T) {
	first, err := newULID(time.UnixMilli(1469918176385))
	if err != nil {
		t.Fatal(err)
	}
	// The time part of the example in the ULID specification.
	if len(first) != 26 || first[:10] != "01ARYZ6S41" {
		t.Errorf("ulid = %q", first)
	}
	second, _ := newULID(time.UnixMilli(1469918176386))
	if second <= first {
		t.Errorf("%q does not sort after %q", second, first)
	}
}
