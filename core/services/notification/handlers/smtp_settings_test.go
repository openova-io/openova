package handlers

import (
	"errors"
	"net/smtp"
	"os"
	"path/filepath"
	"testing"

	"github.com/openova-io/openova/core/services/shared/mailsettings"
)

// A login that appears between two sends is used by the second one, without a
// restart: on a new installation the mail server comes up after this service.
func TestMailerReadsTheMountedLoginOnEverySend(t *testing.T) {
	dir := t.TempDir()
	rs := &recordingSleep{}
	now, _, _ := fixedNow()
	m := newTestMailer(&fakeSendMail{errs: []error{nil}}, rs, now)
	m.SettingsDir = dir
	var addr, from string
	var auth smtp.Auth
	calls := 0
	m.sendMail = func(a string, au smtp.Auth, f string, _ []string, _ []byte) error {
		addr, auth, from = a, au, f
		calls++
		return nil
	}

	if err := m.Send("to@example.test", "Subject", "<p>body</p>"); !errors.Is(err, mailsettings.ErrNotReady) || calls != 0 {
		t.Fatalf("no login yet: error %v after %d sends, want ErrNotReady and none", err, calls)
	}
	for k, v := range map[string]string{
		"smtp-host": "mail.example.test",
		"smtp-from": "noreply@example.test",
		"smtp-user": "noreply",
		"smtp-pass": "test-only",
	} {
		if err := os.WriteFile(filepath.Join(dir, k), []byte(v), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.Send("to@example.test", "Subject", "<p>body</p>"); err != nil {
		t.Fatal(err)
	}
	if addr != "mail.example.test:587" || from != "noreply@example.test" || auth == nil {
		t.Fatalf("sent to %s from %s with a login %v, want the mounted one", addr, from, auth != nil)
	}
}
