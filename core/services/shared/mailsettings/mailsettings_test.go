package mailsettings

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, dir string, keys map[string]string) {
	t.Helper()
	for k, v := range keys {
		if err := os.WriteFile(filepath.Join(dir, k), []byte(v), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestTheMessageIDIsUniqueAndInTheSendersDomain(t *testing.T) {
	one, two := NewMessageID("noreply@example.test"), NewMessageID("noreply@example.test")
	if one == two || !strings.HasPrefix(one, "<") || !strings.HasSuffix(one, "@example.test>") {
		t.Fatalf("got %q and %q", one, two)
	}
	for _, from := range []string{"", "noreply", "noreply@"} {
		if got := SenderDomain(from); got != "localhost" {
			t.Fatalf("SenderDomain(%q) = %q", from, got)
		}
	}
}

func TestLoadReadsALoginThatAppearsLater(t *testing.T) {
	dir := t.TempDir()
	if _, err := Load(dir); !errors.Is(err, ErrNotReady) {
		t.Fatalf("empty directory: got %v, want ErrNotReady", err)
	}
	write(t, dir, map[string]string{
		"smtp-host": "mail.example.test\n",
		"smtp-from": "noreply@example.test",
		"smtp-user": "noreply",
		"smtp-pass": "one",
	})
	got, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := Settings{Host: "mail.example.test", Port: "587", From: "noreply@example.test", User: "noreply", Password: "one"}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	write(t, dir, map[string]string{"smtp-pass": "two", "smtp-port": "2587"})
	got, err = Load(dir)
	if err != nil || got.Password != "two" || got.Port != "2587" {
		t.Fatalf("a changed login was not read: %+v %v", got, err)
	}
}

func TestLoadNamesTheMissingKeyNotTheValues(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, map[string]string{"smtp-host": "mail.example.test", "smtp-from": "noreply@example.test", "smtp-pass": "hidden-value"})
	_, err := Load(dir)
	if !errors.Is(err, ErrNotReady) || !strings.Contains(err.Error(), "smtp-user") {
		t.Fatalf("got %v", err)
	}
	if strings.Contains(err.Error(), "hidden-value") {
		t.Fatal("the error carries the password")
	}
}
