// authorize.go — the ONE place that decides whether an inbound request
// is authenticated, and by which credential.
//
// Before #5991 the decision was a single inline `Verifier.VerifyRequest`
// call inside the HTTP handler, so "which credentials does this proxy
// accept?" was answerable only by reading the handler. With two
// presentations of the same authority (HMAC headers, mTLS client
// certificate) that inline call becomes a policy, and a policy that
// lives inside an HTTP handler is a policy no unit test can pin
// without standing up a server. Authorizer is that policy, extracted:
// one struct, one method, no net/http server required to exercise it.
//
// The rules, in order:
//
//  0. If an access authority is configured (ACC-104, accesscert.go) and the
//     caller presented a client certificate that chains to it, that leg
//     decides: the mode is ModeAccessCert with the certificate's scopes, or a
//     refusal, never a fall-through. Any other certificate goes on to rule 1.
//  1. If the caller PRESENTED a client certificate and certificate auth
//     is enabled, the certificate decides — accept or deny, no fallback.
//     Its chain must verify against rule 1's own authority (the CA of
//     TLS_CLIENT_CA_FILE, WithSubjectRoots), not merely against whatever
//     the listener trusted at the handshake: beside the access leg the
//     listener trusts the access authority too, and that file may change
//     between the handshake and the request.
//     Falling through to HMAC on a rejected certificate would let a
//     caller mask a denied identity behind a second credential, and
//     would make the 401 reason unreadable in logs.
//  2. Otherwise the HMAC headers decide. This is byte-for-byte the
//     pre-#5991 behaviour, and it is what every plaintext-listener
//     caller (catalyst-api, the console SPA) continues to use.
//
// Consequence worth stating plainly: turning TLS on does NOT turn
// certificate auth on. Certificate auth exists only when an operator
// configures an explicit subject allowlist (see NewCertVerifier), so
// the default posture of a TLS-enabled proxy is still HMAC-only.
package auth

import (
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"time"
)

// Mode names the credential that authenticated a request. Returned by
// Authorize so the handler can log + meter the two legs separately
// instead of inferring which one fired.
type Mode string

const (
	// ModeHMAC — authenticated by the X-Catalyst-Timestamp +
	// X-Catalyst-HMAC header pair.
	ModeHMAC Mode = "hmac"

	// ModeClientCert — authenticated by a TLS client certificate that
	// chains to the configured client CA and whose subject is
	// allowlisted.
	ModeClientCert Mode = "mtls"

	// ModeAccessCert (accesscert.go) — authenticated by a certificate of
	// the access authority, for its scopes only.

	// ModeNone — no credential was accepted. Always accompanied by a
	// non-nil error.
	ModeNone Mode = ""
)

// ErrNoVerifier is returned by NewAuthorizer when neither leg is
// configured. A proxy that can authenticate nothing must fail at
// startup, not serve an open exec endpoint.
var ErrNoVerifier = errors.New("auth: authorizer needs at least an HMAC verifier")

// Authorizer holds the configured credential legs. cert may be nil,
// which means client-certificate auth is disabled; hmac is required.
type Authorizer struct {
	hmac    *Verifier
	cert    *CertVerifier
	access  *AccessVerifier
	subject *x509.CertPool   // rule 1's own authority (ACC-104)
	now     func() time.Time // the clock its chain is verified at
}

// Decision is what Decide returns: the mode, and for ModeAccessCert the
// scopes the request must fall in.
type Decision struct {
	Mode   Mode
	Scopes []Scope
}

// NewAuthorizer wires the legs. hmac is REQUIRED — the HMAC contract is
// the proxy's original and still-primary credential, and every existing
// caller depends on it. cert is optional; pass nil to keep
// certificate auth off.
func NewAuthorizer(hmac *Verifier, cert *CertVerifier) (*Authorizer, error) {
	if hmac == nil {
		return nil, ErrNoVerifier
	}
	return &Authorizer{hmac: hmac, cert: cert}, nil
}

// WithAccess adds the access leg (rule 0); nil leaves it off.
func (a *Authorizer) WithAccess(v *AccessVerifier) *Authorizer {
	a.access = v
	return a
}

// WithSubjectRoots gives rule 1 its own authority, the CA of
// TLS_CLIENT_CA_FILE, and the clock its chains are verified at (nil:
// time.Now). With the access leg on and no authority of its own, rule 1
// refuses every certificate.
func (a *Authorizer) WithSubjectRoots(roots *x509.CertPool, now func() time.Time) *Authorizer {
	if now == nil {
		now = time.Now
	}
	a.subject, a.now = roots, now
	return a
}

// ClientCertEnabled reports whether the certificate leg is configured.
// Exposed for startup logging and for tests that assert the mode is OFF
// by default rather than merely unused.
func (a *Authorizer) ClientCertEnabled() bool {
	return a != nil && a.cert != nil
}

// Authorize applies the policy above and returns the mode that
// authenticated the request. On failure it returns ModeNone and the
// sentinel error from whichever leg made the decision, so the caller
// can log the real reason (bad signature vs denied subject) instead of
// a generic "unauthorized".
func (a *Authorizer) Authorize(r *http.Request) (Mode, error) {
	d, err := a.Decide(r)
	return d.Mode, err
}

// Decide applies the rules and returns the mode with, for ModeAccessCert, the
// scopes of the certificate.
func (a *Authorizer) Decide(r *http.Request) (Decision, error) {
	if a == nil || a.hmac == nil {
		return Decision{}, ErrNoVerifier
	}
	if a.access != nil {
		if issued, scopes, err := a.access.decide(r); issued {
			if err != nil {
				return Decision{}, err
			}
			return Decision{Mode: ModeAccessCert, Scopes: scopes}, nil
		}
	}
	mode, err := a.legacy(r)
	return Decision{Mode: mode}, err
}

// legacy is rules 1 and 2 of #5991; rule 1 checks its own authority first.
func (a *Authorizer) legacy(r *http.Request) (Mode, error) {
	if a.cert != nil && a.cert.Presented(r) {
		if err := a.subjectChain(r); err != nil {
			return ModeNone, err
		}
		if err := a.cert.VerifyRequest(r); err != nil {
			return ModeNone, err
		}
		return ModeClientCert, nil
	}
	if err := a.hmac.VerifyRequest(r); err != nil {
		return ModeNone, err
	}
	return ModeHMAC, nil
}

// subjectChain verifies the presented chain against rule 1's own authority.
// Without the access leg the listener trusts that authority alone, so an
// unset pool keeps the check of #5991: the chain the handshake verified.
func (a *Authorizer) subjectChain(r *http.Request) error {
	if a.subject == nil {
		if a.access != nil {
			return fmt.Errorf("%w: rule 1 has no authority of its own beside the access leg", ErrClientCertUnverified)
		}
		return nil
	}
	certs := r.TLS.PeerCertificates
	inter := x509.NewCertPool()
	for _, c := range certs[1:] {
		inter.AddCert(c)
	}
	if _, err := certs[0].Verify(x509.VerifyOptions{Roots: a.subject, Intermediates: inter, CurrentTime: a.now(),
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		return fmt.Errorf("%w: not of the subject authority: %v", ErrClientCertUnverified, err)
	}
	return nil
}
