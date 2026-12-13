// authorize.go — the ONE place that decides whether an inbound request
// is authenticated.
//
// Authorizer is the policy, kept out of the HTTP handler so a unit test
// can pin it without standing up a server: one struct, one method.
//
// The proxy accepts one credential: a client certificate of the access
// authority (ACC-104, accesscert.go), presented on its TLS listener. A
// certificate that chains to that authority decides alone: the mode is
// ModeAccessCert with the certificate's scopes, or a refusal. A request
// with no such certificate is refused.
package auth

import (
	"errors"
	"net/http"
)

// Mode names the credential that authenticated a request. Returned by
// Decide so the handler can log and meter it instead of inferring it.
type Mode string

const (
	// ModeAccessCert (accesscert.go) — authenticated by a certificate of
	// the access authority, for its scopes only.

	// ModeNone — no credential was accepted. Always accompanied by a
	// non-nil error.
	ModeNone Mode = ""
)

var (
	// ErrNoVerifier is returned by NewAuthorizer without the access leg.
	// A proxy that can authenticate nothing must fail at startup, not
	// serve an open exec endpoint.
	ErrNoVerifier = errors.New("auth: authorizer needs the access verifier")

	// ErrAccessCertMissing — the request carries no certificate of the
	// access authority.
	ErrAccessCertMissing = errors.New("auth: no certificate of the access authority presented")
)

// Authorizer holds the access leg, the proxy's only credential.
type Authorizer struct {
	access *AccessVerifier
}

// Decision is what Decide returns: the mode, and for ModeAccessCert the
// scopes the request must fall in.
type Decision struct {
	Mode   Mode
	Scopes []Scope
}

// NewAuthorizer wires the access leg, which is REQUIRED.
func NewAuthorizer(access *AccessVerifier) (*Authorizer, error) {
	if access == nil {
		return nil, ErrNoVerifier
	}
	return &Authorizer{access: access}, nil
}

// Authorize applies the policy above and returns the mode that
// authenticated the request. On failure it returns ModeNone and the
// sentinel error that decided, so the caller can log the real reason.
func (a *Authorizer) Authorize(r *http.Request) (Mode, error) {
	d, err := a.Decide(r)
	return d.Mode, err
}

// Decide returns ModeAccessCert with the scopes of the certificate, or the
// reason it refused the request.
func (a *Authorizer) Decide(r *http.Request) (Decision, error) {
	if a == nil || a.access == nil {
		return Decision{}, ErrNoVerifier
	}
	// A certificate of another authority is not issued here: it is refused
	// as missing, whatever the reason it failed the chain.
	issued, scopes, err := a.access.decide(r)
	if !issued {
		return Decision{}, ErrAccessCertMissing
	}
	if err != nil {
		return Decision{}, err
	}
	return Decision{Mode: ModeAccessCert, Scopes: scopes}, nil
}
