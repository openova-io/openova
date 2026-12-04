// accesscert.go — the third way into the exec proxy (ACC-104, ADR-0033): a
// client certificate of the access authority whose URI names scope it to one
// namespace, pod and container.
//
// A session pod of the access plane mounts a certificate that OpenBao issues
// for it alone (pki/issue/access-exec, five minutes) with the URI name
// urn:openova:access:exec:<namespace>:<pod>:<container>, and guacd presents
// it on the TLS listener. The certificate is the whole authorisation: the
// namespace allow-list and the workload alias of the other legs are not
// consulted, and a request is allowed only for a namespace, pod and container
// that one of its URI names states exactly. A certificate that chains to the
// access authority is decided here alone: one without a valid scope, or not
// valid now, is refused, with no fall-through to another leg.
package auth

import (
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// ModeAccessCert — a certificate of the access authority, for its scopes only.
const ModeAccessCert Mode = "access"

// AccessURIPrefix starts every URI name that scopes an access certificate.
const AccessURIPrefix = "urn:openova:access:exec:"

var (
	ErrAccessCertNoScope  = errors.New("auth: access certificate names no scope")
	ErrAccessCertBadScope = errors.New("auth: access certificate names a URI that is not a scope")
	ErrAccessCertNotValid = errors.New("auth: access certificate is not valid now")
)

// scopePart is the grammar of each of the three parts of a scope.
var scopePart = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`)

// Scope is one namespace, pod and container an access certificate opens.
type Scope struct{ Namespace, Pod, Container string }

// ParseScopes reads the URI names of an access certificate. Every one must be
// a scope of the grammar, else the certificate is refused; so is one with none.
func ParseScopes(c *x509.Certificate) ([]Scope, error) {
	out := []Scope{}
	for _, u := range c.URIs {
		rest, ok := strings.CutPrefix(u.String(), AccessURIPrefix)
		p := strings.Split(rest, ":")
		if !ok || len(p) != 3 || !scopePart.MatchString(p[0]) || !scopePart.MatchString(p[1]) || !scopePart.MatchString(p[2]) {
			return nil, fmt.Errorf("%w: %q", ErrAccessCertBadScope, u.String())
		}
		out = append(out, Scope{Namespace: p[0], Pod: p[1], Container: p[2]})
	}
	if len(out) == 0 {
		return nil, ErrAccessCertNoScope
	}
	return out, nil
}

// Allows reports whether one of scopes equals namespace, pod and container
// exactly. An empty part never matches.
func Allows(scopes []Scope, namespace, pod, container string) bool {
	return namespace != "" && pod != "" && container != "" && slices.Contains(scopes, Scope{Namespace: namespace, Pod: pod, Container: container})
}

// AccessTrust is the file of the access authority (ca.crt of the Secret
// k8s-ws-proxy-access-trust that cert-manager writes), read again when it
// changes; while it is absent the leg is off.
type AccessTrust struct {
	path, stamp string
	mu          sync.Mutex
	pem         []byte
	pool        *x509.CertPool
}

// NewAccessTrust names the file; it is read at the first use.
func NewAccessTrust(path string) *AccessTrust { return &AccessTrust{path: path} }

// Read returns the file's PEM and certificates now, or nil, nil when the file
// is absent or holds no certificate.
func (t *AccessTrust) Read() ([]byte, *x509.CertPool) {
	st, err := os.Stat(t.path)
	if err != nil {
		return nil, nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if stamp := fmt.Sprintf("%d/%d", st.ModTime().UnixNano(), st.Size()); stamp != t.stamp {
		b, err := os.ReadFile(t.path)
		pool := x509.NewCertPool()
		if err != nil || !pool.AppendCertsFromPEM(b) {
			b, pool = nil, nil
		}
		t.stamp, t.pem, t.pool = stamp, b, pool
	}
	return t.pem, t.pool
}

// AccessVerifier recognises the client certificates of the access authority.
type AccessVerifier struct {
	trust *AccessTrust
	now   func() time.Time
}

// NewAccessVerifier builds the leg from the authority's file and a clock.
func NewAccessVerifier(trust *AccessTrust, now func() time.Time) *AccessVerifier {
	return &AccessVerifier{trust: trust, now: now}
}

// decide reports whether the request's certificate was issued by the access
// authority as a client certificate; if so, its scopes or why it is refused.
func (v *AccessVerifier) decide(r *http.Request) (issued bool, scopes []Scope, err error) {
	_, roots := v.trust.Read()
	if r == nil || r.TLS == nil || len(r.TLS.PeerCertificates) == 0 || roots == nil {
		return false, nil, nil
	}
	certs := r.TLS.PeerCertificates
	verify := func(at time.Time) error {
		inter := x509.NewCertPool()
		for _, c := range certs[1:] {
			inter.AddCert(c)
		}
		_, err := certs[0].Verify(x509.VerifyOptions{Roots: roots, Intermediates: inter, CurrentTime: at, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}})
		return err
	}
	if verify(v.now()) != nil {
		// Issued by the authority, but not valid now: still this leg's to refuse.
		return verify(certs[0].NotBefore) == nil, nil, ErrAccessCertNotValid
	}
	scopes, err = ParseScopes(certs[0])
	return true, scopes, err
}
