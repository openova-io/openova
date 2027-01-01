// Package released is the one gate on the use of the parent's public key.
//
// A Sovereign is born with the public key of its parent (public.jwk). It
// verifies the first sign-in of the owner (GET /auth/handover) and the calls
// the parent makes at hand-over (internal/parentcall). After the release the
// parent has no part in the Sovereign, so nothing the parent signs opens
// anything. The key itself stays where it is: the delivery engine writes it,
// and the move of released children to a replacement parent reads it
// (internal/lifecycle/records_move.go).
//
// Whether the Sovereign is released is kept in two places: the status document
// of the cutover, a ConfigMap, and a mark on this API's own volume, beside the
// key that signs its sessions. Both are read for every request that carries a
// valid signature of the parent, and either one alone refuses it. The renewal
// of the session key writes the mark on the volume (internal/sessionkey); an
// installation released before that existed gets it from the gate itself, the
// first time the document says so. The process keeps no answer of its own, so a
// restart changes nothing.
//
// The gate prefers consistency to availability: a mark or a status document that
// cannot be read, and a status document that is not there, refuse the parent. Before the release that delays
// a hand-over, whose calls are repeated; after it, it keeps the door shut.
package released

import (
	"context"
	"crypto/rsa"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/jobauth"
)

// ErrReleased says that this Sovereign is released from its parent.
var ErrReleased = errors.New("this Sovereign is released from its parent, whose signature opens nothing here")

// CallerAudience is the audience of the token the cutover step parent-release
// shows the two routes it calls: internal/sessionkey and the login route of
// internal/crossregion.
const CallerAudience = "catalyst-parent-release"

// marks are the entries of the status document that say it, each with its
// value. The cutover step parent-release (core/cmd/sovereign-ops) writes them
// in this order: the parent's access is revoked, the session key is renewed,
// the custody is the Sovereign's own. The last one is the entry that every
// version of the step has written, so an installation that an earlier version
// released is known here too.
var marks = []struct{ key, value string }{
	{"release.access-revoke", "done"},
	{"release.session-key-renew", "done"},
	{"custodyHolder", "self"},
}

// readFor bounds one read of the status document.
const readFor = 10 * time.Second

// Check is the gate: nil while the parent may still act on this Sovereign,
// ErrReleased after the release, and another error when that cannot be known.
type Check func(ctx context.Context) error

// InCluster is the gate of the cluster this pod runs in.
func InCluster(ctx context.Context) error { return From(jobauth.InCluster)(ctx) }

// From returns the gate that reads the status document with the client of
// clients.
func From(clients func() (kubernetes.Interface, error)) Check {
	return func(ctx context.Context) error {
		if env("SOVEREIGN_FQDN", "") == "" && env("CATALYST_OTECH_FQDN", "") == "" {
			return nil // no Sovereign: this installation was not handed over by a parent
		}
		if marked, err := onVolume(); err != nil {
			return unknown(err)
		} else if marked {
			return ErrReleased
		}
		core, err := clients()
		if err != nil {
			return unknown(err)
		}
		ctx, cancel := context.WithTimeout(ctx, readFor)
		defer cancel()
		cm, err := core.CoreV1().ConfigMaps(env("CATALYST_CUTOVER_NAMESPACE", "catalyst")).
			Get(ctx, env("CATALYST_CUTOVER_STATUS_CONFIGMAP", "self-sovereign-cutover-status"), metav1.GetOptions{})
		if err != nil {
			return unknown(err)
		}
		for _, m := range marks {
			if strings.TrimSpace(cm.Data[m.key]) == m.value {
				if err := Mark(); err != nil {
					return fmt.Errorf("%w (the mark on the volume is not written: %w)", ErrReleased, err)
				}
				return ErrReleased
			}
		}
		return nil
	}
}

// markFile is the name of the mark, in the folder of the session signer's key.
const markFile = "released-from-parent"

// markPath is "" where this process has no volume of its own for the key.
func markPath() string {
	key := env("CATALYST_HANDOVER_SIGNER_PATH", env("CATALYST_HANDOVER_KEY_PATH", ""))
	if key == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(key), markFile)
}

// onVolume says whether the mark is there. What the file holds is for a
// person; that it exists is the mark.
func onVolume() (bool, error) {
	path := markPath()
	if path == "" {
		return false, nil
	}
	_, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// Mark writes the mark on the volume. It is never taken away, and writing it
// again changes nothing.
func Mark() error {
	path := markPath()
	if path == "" {
		return nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) // #nosec G304 -- the folder is configuration: that of the signer's key
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = f.WriteString("This Sovereign is released from its parent since " + time.Now().UTC().Format(time.RFC3339) + ".\n")
	return errors.Join(err, f.Sync(), f.Close(), syncDir(filepath.Dir(path)))
}

func syncDir(dir string) error {
	d, err := os.Open(dir) // #nosec G304 -- the folder of the signer's key file
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

func unknown(err error) error {
	return fmt.Errorf("whether this Sovereign is released from its parent cannot be read: %w", err)
}

// SignIn verifies the token of a sign-in hand-over. The Sovereign's own key
// always counts: it signs the support sessions of an Organization. The
// parent's key counts while check lets it. The error wraps ErrReleased when
// the parent signed the token and the Sovereign is released, and ErrUnknown
// when that cannot be read.
func SignIn[C any, P interface {
	*C
	jwt.Claims
}](ctx context.Context, raw string, own, parent *rsa.PublicKey, check Check) (C, error) {
	var none C
	if own != nil {
		if c, err := parse[C, P](raw, own); err == nil {
			return c, nil
		}
	}
	c, err := parse[C, P](raw, parent)
	if err != nil {
		return none, err
	}
	if check == nil {
		check = InCluster
	}
	if err := check(ctx); err != nil {
		if errors.Is(err, ErrReleased) {
			return none, err
		}
		return none, errors.Join(ErrUnknown, err)
	}
	return c, nil
}

// Page is the console page that tells a person why SignIn refused the link of
// the parent, and "" for a verdict on the token itself.
func Page(err error) string {
	switch {
	case errors.Is(err, ErrReleased):
		return "/auth/handover-error?reason=released"
	case errors.Is(err, ErrUnknown):
		return "/auth/handover-error?reason=release-state-unknown"
	}
	return ""
}

// ErrUnknown marks an answer of SignIn that is no verdict on the token.
var ErrUnknown = errors.New("the parent's sign-in is refused until the release state can be read")

func parse[C any, P interface {
	*C
	jwt.Claims
}](raw string, key *rsa.PublicKey) (C, error) {
	var c C
	if key == nil {
		return c, errors.New("no public key")
	}
	_, err := jwt.ParseWithClaims(raw, P(&c),
		func(*jwt.Token) (any, error) { return key, nil },
		jwt.WithValidMethods([]string{jwt.SigningMethodRS256.Alg()}),
		jwt.WithExpirationRequired(),
	)
	return c, err
}

func env(name, def string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return def
}
