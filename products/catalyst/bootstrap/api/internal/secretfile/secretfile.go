// Package secretfile reads a secret that the pod mounts as a file: one file per
// value under the pod's mount directory. catalyst-api reads these values this
// way (SEC-224), each from a Secret the chart reads from the store or that the
// provisioning put into the Sovereign:
//
//   - the catalyst-pin broker's client secret, /var/run/secrets/pin-broker (Dir);
//   - the catalyst-api-server client secret of the realm, ServerDir;
//   - the mail relay's user and password, read by internal/signinmail.
//
// The first copy lives in core/services/auth (SEC-212). Each Go module that reads a
// mounted secret holds its own copy under internal/secretfile; there is no shared
// module for these few lines.
package secretfile

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Dir is the mount directory of the pin broker's client secret. Tests may change it.
var Dir = "/var/run/secrets/pin-broker"

// ServerDir is the mount directory of the client secret of the realm's
// catalyst-api-server client: the file client-secret. Tests may change it.
var ServerDir = "/var/run/secrets/catalyst-api-server"

// ClientSecretKey is the file of a client secret under Dir and under ServerDir:
// the key client-secret of Secrets catalyst-pin-broker and catalyst-api-server.
// The chart test catalyst-api-server-secret-file.sh reads this line.
const ClientSecretKey = "client-secret"

// ServerClientSecret returns the catalyst-api-server client secret from
// ServerDir, or the read error: ErrNotMounted when the file does not exist,
// ErrEmpty when it holds nothing, else the error of the read. The Keycloak
// features that need the value stay off and say which of these it was.
func ServerClientSecret() (string, error) {
	return ReadFrom(ServerDir, ClientSecretKey)
}

// ErrNotMounted means the file of the value does not exist: the volume is not
// mounted, or it does not hold that key.
var ErrNotMounted = errors.New("secretfile: not mounted")

// ErrEmpty means the file exists and holds nothing but line ends.
var ErrEmpty = errors.New("secretfile: empty")

// Read returns the content of Dir/<name> without the line ends at its end. It opens
// the file on every call, so a call after the kubelet rotated the file returns the new
// value. A name that is not one plain file name is refused.
func Read(name string) (string, error) {
	return ReadFrom(Dir, name)
}

// ReadFrom is Read for the mount directory dir.
func ReadFrom(dir, name string) (string, error) {
	if name == "" || name != filepath.Base(name) || strings.HasPrefix(name, ".") {
		return "", fmt.Errorf("secretfile: %q is not a file name", name)
	}
	path := filepath.Join(dir, name)
	b, err := fs.ReadFile(os.DirFS(dir), name)
	if errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("%w: %s", ErrNotMounted, path)
	}
	if err != nil {
		return "", fmt.Errorf("secretfile: %s: %w", path, err)
	}
	v := strings.TrimRight(string(b), "\r\n")
	if v == "" {
		return "", fmt.Errorf("%w: %s", ErrEmpty, path)
	}
	return v, nil
}

// ReadOrWarn returns Read(name), or "" after passing the error to warn: for a
// caller whose feature stays off while the value is not mounted.
func ReadOrWarn(name string, warn func(msg string, args ...any)) string {
	v, err := Read(name)
	if err != nil {
		warn("secretfile: value not readable; the feature that needs it stays off", "name", name, "err", err)
		return ""
	}
	return v
}
