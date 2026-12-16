package handshake

import (
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/core/cmd/access-session-agent/internal/config"
)

// RecPath is the recording folder, the same path in the guacd and the agent
// containers.
const RecPath = "/rec"

// ErrCredentialExpired says that a credential file holds a certificate whose
// time has passed: a reconnect after the credential expired (reconnect rule).
var ErrCredentialExpired = errors.New("a credential file holds an expired certificate")

// Params builds the parameters of connection n (from 1): the literal
// parameters of the configuration; the content of each parameter file, read
// from dir now (never kept between handshakes) with one trailing newline
// removed; and the parameters the agent sets itself. Recording and typescript
// parameters are set only when the session is recorded.
func Params(c *config.Config, n int, dir string, now time.Time) (map[string]string, error) {
	p := map[string]string{}
	for k, v := range c.Params {
		p[k] = v
	}
	for k, name := range c.ParamFiles {
		b, err := os.ReadFile(filepath.Clean(filepath.Join(dir, name)))
		if err != nil {
			return nil, fmt.Errorf("read the file of parameter %s: %w", k, err)
		}
		if expired(b, now) {
			return nil, fmt.Errorf("parameter %s: %w", k, ErrCredentialExpired)
		}
		p[k] = strings.TrimSuffix(string(b), "\n")
	}
	p["disable-copy"] = strconv.FormatBool(!c.Controls.ClipboardCopy)
	p["disable-paste"] = strconv.FormatBool(!c.Controls.ClipboardPaste)
	if c.Recording() {
		p["recording-path"], p["recording-name"], p["create-recording-path"] = RecPath, "screen-"+strconv.Itoa(n), "true"
		p["recording-include-keys"] = strconv.FormatBool(c.Controls.Keystrokes)
		if c.Terminal {
			p["typescript-path"], p["typescript-name"], p["create-typescript-path"] = RecPath, "typescript-"+strconv.Itoa(n), "true"
		}
	}
	return p, nil
}

// expired says whether b holds a PEM certificate that is no longer valid at now.
func expired(b []byte, now time.Time) bool {
	for rest := b; ; {
		var blk *pem.Block
		if blk, rest = pem.Decode(rest); blk == nil {
			return false
		}
		if blk.Type != "CERTIFICATE" {
			continue
		}
		if cert, err := x509.ParseCertificate(blk.Bytes); err == nil && now.After(cert.NotAfter) {
			return true
		}
	}
}

// accountFile is, for a kind whose credential identifier is an account name,
// the mounted file that holds the name: the database user OpenBao created for
// the session (kind database), or the directory account checked out of the
// target's library for it (kind rdp, ACC-222).
var accountFile = map[string]string{"database": "db-username", "rdp": "rdp-username"}

// accessorFile is, for a kind whose OpenBao login the controller revokes at
// the close, the mounted file that holds the login's token accessor.
var accessorFile = map[string]string{"database": "db-accessor", "rdp": "rdp-accessor"}

// CredentialID names what was issued for the session, never a secret: the
// serial of the client certificate (kind pod), the database user (kind
// database), the directory account lent (kind rdp), the SSH key identifier,
// which is the session UID (kind ssh), or the session UID (kind web), whose
// browser holds no credential and whose only login is the session's own.
func CredentialID(c *config.Config, dir string) (string, error) {
	switch c.Kind {
	case "ssh", "web":
		return c.SessionUID, nil
	case "database", "rdp":
		return trimmedFile(dir, accountFile[c.Kind])
	case "pod":
		name, ok := c.ParamFiles["client-cert"]
		if !ok {
			return "", errors.New("kind pod has no parameter file client-cert")
		}
		b, err := os.ReadFile(filepath.Clean(filepath.Join(dir, name)))
		if err != nil {
			return "", err
		}
		blk, _ := pem.Decode(b)
		if blk == nil {
			return "", fmt.Errorf("the file %s holds no PEM block", name)
		}
		cert, err := x509.ParseCertificate(blk.Bytes)
		if err != nil {
			return "", fmt.Errorf("the file %s: %w", name, err)
		}
		return serial(cert.SerialNumber.Bytes()), nil
	}
	return "", fmt.Errorf("kind %q has no credential identifier", c.Kind)
}

// TokenAccessor is, for kinds database and rdp, the accessor of the pod's
// OpenBao token from the file db-accessor or rdp-accessor, never a secret: the
// controller revokes the token by it at the close, and with it the session's
// database user (ACC-132) or the check-out of its directory account, which
// changes the account's password (ACC-222). The other kinds hold nothing a
// revocation ends and report none.
func TokenAccessor(c *config.Config, dir string) (string, error) {
	name, ok := accessorFile[c.Kind]
	if !ok {
		return "", nil
	}
	return trimmedFile(dir, name)
}

// trimmedFile is the content of the file name in dir without surrounding
// space; a missing or empty file is an error.
func trimmedFile(dir, name string) (string, error) {
	b, err := os.ReadFile(filepath.Clean(filepath.Join(dir, name)))
	v := strings.TrimSpace(string(b))
	if err == nil && v == "" {
		err = fmt.Errorf("the file %s is empty", name)
	}
	return v, err
}

// serial writes a serial number as OpenBao does: hexadecimal bytes joined by colons.
func serial(b []byte) string {
	if len(b) == 0 {
		b = []byte{0}
	}
	parts := make([]string, len(b))
	for i := range b {
		parts[i] = hex.EncodeToString(b[i : i+1])
	}
	return strings.Join(parts, ":")
}
