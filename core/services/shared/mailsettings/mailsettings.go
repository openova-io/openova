// Package mailsettings reads the installation's mail login for the services
// that send mail to customers.
//
// On a Sovereign the login is written by the installation's own mail server
// into one Secret (`sovereign-smtp-credentials`), after these services have
// started. The chart mounts that Secret as an optional directory and names it
// in SMTP_SETTINGS_DIR. Load reads the directory on every send, so a login
// that appears or changes later is used without a restart. An installation
// without the directory (the parent) passes the settings as SMTP_* variables.
package mailsettings

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
)

// SenderDomain returns the domain of a sender address. It is the name a
// receiving server compares with the signature and the greeting. An address
// without a domain gives "localhost", Go's own default greeting.
func SenderDomain(from string) string {
	if i := strings.LastIndex(from, "@"); i >= 0 && i < len(from)-1 {
		return from[i+1:]
	}
	return "localhost"
}

// NewMessageID returns a unique Message-ID header value (RFC 5322 3.6.4) in
// the domain of the sender.
func NewMessageID(from string) string {
	return "<" + uuid.NewString() + "@" + SenderDomain(from) + ">"
}

// DirEnv names the variable that holds the directory of the mounted Secret.
const DirEnv = "SMTP_SETTINGS_DIR"

const defaultPort = "587"

// ErrNotReady says that the mail server has not written its login yet.
var ErrNotReady = errors.New("the installation's mail login is not there yet")

// Settings is one complete mail login.
type Settings struct {
	Host     string
	Port     string
	From     string
	User     string
	Password string
}

// Load reads the login from dir. A missing host, sender, user or password is
// an error that names the missing keys, never their values: there is no
// fall-back to another source.
func Load(dir string) (Settings, error) {
	var missing []string
	var readErr error
	read := func(key string, required bool) string {
		raw, err := os.ReadFile(filepath.Join(dir, key)) //nolint:gosec // G304: the mounted directory of the mail login and a fixed key
		if err != nil && !errors.Is(err, os.ErrNotExist) && readErr == nil {
			readErr = fmt.Errorf("read the mail login: %w", err)
		}
		value := strings.TrimSpace(string(raw))
		if value == "" && required {
			missing = append(missing, key)
		}
		return value
	}
	s := Settings{
		Host:     read("smtp-host", true),
		Port:     read("smtp-port", false),
		From:     read("smtp-from", true),
		User:     read("smtp-user", true),
		Password: read("smtp-pass", true),
	}
	if readErr != nil {
		return Settings{}, readErr
	}
	if len(missing) > 0 {
		return Settings{}, fmt.Errorf("%w (missing: %s)", ErrNotReady, strings.Join(missing, ", "))
	}
	if s.Port == "" {
		s.Port = defaultPort
	}
	return s, nil
}
