// Package execdial says as whom the console's direct pod shell dials the
// apiserver, and what the browser is told when the stream fails.
//
// The Sovereign's own cluster is dialed with catalyst-api's ServiceAccount,
// which by design may open a shell in the namespace of the network agents
// only. A person's shell is therefore opened as that person: the dial
// impersonates the user "oidc:<e-mail>", the name the apiserver gives the
// person and the subject the useraccess-controller binds their tier role to.
// No group is impersonated, so the shell has the rights of the person's own
// grants and no others. The chart lets catalyst-api impersonate exactly one
// user, the registered owner (templates/clusterrole-exec-impersonate.yaml);
// the apiserver refuses every other name.
//
// A region reached through a delivered kubeconfig carries its own credential
// and is dialed with it, unchanged.
package execdial

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	utilexec "k8s.io/client-go/util/exec"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
)

// userPrefix is the apiserver's oidc-username-prefix, and the prefix of every
// User subject the useraccess-controller writes. With it no session can name
// an identity of the system: namespace.
const userPrefix = "oidc:"

// maxCloseReason is the longest reason of a WebSocket close frame in bytes
// (RFC 6455 section 5.5: 125 bytes, 2 of them the code). A longer one is not
// sent at all.
const maxCloseReason = 123

// Clusters is the part of k8scache.Factory the dial reads.
type Clusters interface {
	RestConfigFor(clusterID string) (*rest.Config, error)
	DynamicClientFor(clusterID string) (dynamic.Interface, error)
}

// Config returns the client configuration of one shell into clusterID for the
// signed-in caller. inCluster is rest.InClusterConfig: a Sovereign that
// registered itself in the cache with ready-made clients has no captured
// configuration there, and is the cluster this Pod runs in.
//
// The own cluster is the one dialed with a token file: only the in-cluster
// configuration and the kubeconfig written from it name one. The returned
// configuration is a copy; the cache's own is never changed.
func Config(c Clusters, clusterID string, claims *auth.Claims, ownerEmail string, inCluster func() (*rest.Config, error)) (*rest.Config, error) {
	cfg, err := c.RestConfigFor(clusterID)
	if err != nil {
		if _, derr := c.DynamicClientFor(clusterID); derr != nil {
			return nil, err
		}
		if cfg, err = inCluster(); err != nil {
			return nil, fmt.Errorf("in-cluster configuration: %w", err)
		}
	}
	cfg = rest.CopyConfig(cfg)
	if cfg.BearerTokenFile == "" {
		return cfg, nil
	}
	user, err := User(claims, ownerEmail)
	if err != nil {
		return nil, err
	}
	cfg.Impersonate = rest.ImpersonationConfig{UserName: user}
	return cfg, nil
}

// User is the apiserver's name of the signed-in person. The registered owner
// (ownerEmail) is named as registered, whatever the case of the session's
// e-mail, because RBAC compares names byte by byte. A session without an
// e-mail is refused: the shell never falls back to the Pod's own identity.
func User(claims *auth.Claims, ownerEmail string) (string, error) {
	email := ""
	if claims != nil {
		email = strings.TrimSpace(claims.Email)
	}
	if email == "" {
		return "", errors.New("the session names no e-mail, so the shell cannot be opened as the signed-in person")
	}
	if owner := strings.TrimSpace(ownerEmail); strings.EqualFold(email, owner) {
		email = owner
	}
	return userPrefix + email, nil
}

// Failure is the error the browser is told when the stream ended with err. A
// shell that ended with a non-zero exit code ended normally: nil.
func Failure(err error) error {
	var exit utilexec.CodeExitError
	if errors.As(err, &exit) {
		return nil
	}
	return err
}

// CloseReason is err as the reason of a WebSocket close frame: valid UTF-8,
// cut to the length a close frame can carry.
func CloseReason(err error) string {
	s := strings.ToValidUTF8(err.Error(), "?")
	if len(s) <= maxCloseReason {
		return s
	}
	const more = "..."
	end := maxCloseReason - len(more)
	for !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end] + more
}
