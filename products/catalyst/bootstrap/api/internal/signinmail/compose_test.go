package signinmail

import (
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"strings"
	"testing"
)

// TestCompose_TheSubjectNeverHoldsTheCode: a sign-in code is a credential and
// mail servers log subjects (ADR-0044). The mail this API sends itself therefore
// carries the code in both bodies and never in its subject line.
func TestCompose_TheSubjectNeverHoldsTheCode(t *testing.T) {
	for _, pin := range []string{"123456", "000000", "372458"} {
		msg := Compose("noreply@sender.example.test", "user@example.com", pin, LoginURL(), "deadbeefboundary")
		parsed, err := mail.ReadMessage(strings.NewReader(msg))
		if err != nil {
			t.Fatal(err)
		}
		subject := parsed.Header.Get("Subject")
		if subject != Subject {
			t.Errorf("Subject = %q, want %q", subject, Subject)
		}
		if strings.Contains(subject, pin) || strings.ContainsAny(subject, "0123456789") {
			t.Errorf("the subject %q holds the code or a digit: it may never stand there", subject)
		}

		_, params, err := mime.ParseMediaType(parsed.Header.Get("Content-Type"))
		if err != nil {
			t.Fatal(err)
		}
		parts := multipart.NewReader(parsed.Body, params["boundary"])
		for _, kind := range []string{"text/plain", "text/html"} {
			part, err := parts.NextRawPart()
			if err != nil {
				t.Fatalf("%s: %v", kind, err)
			}
			text, err := io.ReadAll(quotedprintable.NewReader(part))
			if err != nil {
				t.Fatalf("%s: %v", kind, err)
			}
			if !strings.Contains(string(text), pin) {
				t.Errorf("the %s body does not hold the code: the reader could not sign in", kind)
			}
		}
	}
}

// TestSubject_HoldsNoPlaceForACode refuses a subject that is a format string:
// the old one read "Your OpenOva sign-in code: %s".
func TestSubject_HoldsNoPlaceForACode(t *testing.T) {
	if strings.ContainsAny(Subject, "%{:0123456789") {
		t.Errorf("Subject = %q: a subject with a verb, a colon or a digit has room for the code", Subject)
	}
}

// TestHTML_TheCodeStandsInNormalType: the code is set as the notification
// service's sign-in notice sets it (18 px, one paragraph, the code in bold), not
// in a display size that a bystander reads from across a room.
func TestHTML_TheCodeStandsInNormalType(t *testing.T) {
	const pin = "372458"
	html := HTML(pin, "https://console.example.test/login")
	at := strings.Index(html, "<strong>"+pin+"</strong>")
	if at < 0 {
		t.Fatalf("the HTML body does not hold the code in <strong>")
	}
	open := strings.LastIndex(html[:at], "<p style=\"")
	if open < 0 {
		t.Fatalf("the code does not stand in a paragraph")
	}
	style := html[open:at]
	if !strings.Contains(style, "font-size:18px;") {
		t.Errorf("the code's paragraph is not set in 18px: %s", style)
	}
	if CodeFontSize != "18px" {
		t.Errorf("CodeFontSize = %q, want the notice's 18px", CodeFontSize)
	}
	for _, display := range []string{"font-size:34px", "letter-spacing:10px", "monospace"} {
		if strings.Contains(html, display) {
			t.Errorf("the HTML body still sets %q: the code is shown in a display type", display)
		}
	}
	if strings.Count(html, pin) != 1 {
		t.Errorf("the code stands %d times in the HTML body, want once", strings.Count(html, pin))
	}
}
