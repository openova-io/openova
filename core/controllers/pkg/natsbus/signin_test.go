package natsbus

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/nats-io/nats.go"
)

// The sign-in: no variable, no option; with both the account, its inbox and the
// password that the file holds; a connect without the file or its content fails.
func TestSignIn(t *testing.T) {
	t.Setenv("NATS_USER", "billing")
	t.Setenv("NATS_SIGNIN_FILE", "")
	if got := SignIn(); got != nil {
		t.Fatalf("%d options without a password file, want none", len(got))
	}
	file := filepath.Join(t.TempDir(), "password")
	t.Setenv("NATS_SIGNIN_FILE", file)
	read := func() (o nats.Options, failed error) {
		for _, set := range SignIn() {
			if err := set(&o); err != nil {
				failed = err
			}
		}
		return o, failed
	}
	if _, err := read(); err == nil {
		t.Fatal("a password file that is absent is no error")
	}
	for content, want := range map[string]string{"\n": "", "one\n": "one"} {
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		o, err := read()
		if (err == nil) != (want != "") || o.User != "billing" || o.Password != want || o.InboxPrefix != "_INBOX_billing" || !o.IgnoreAuthErrorAbort {
			t.Fatalf("file %q: user %q password %q inbox %q goes on %v, error %v", content, o.User, o.Password, o.InboxPrefix, o.IgnoreAuthErrorAbort, err)
		}
	}
}
