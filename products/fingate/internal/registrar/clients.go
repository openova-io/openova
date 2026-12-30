// Package registrar asks the Organization's sign-in service for the partner clients of the
// definitions and signs the partners' certificate requests through the OpenBao PKI role
// fingate-partner, recording the outcome of each in tables the partner portal reads.
//
// The registrar holds no credential at the sign-in service. It writes each partner client it
// wants as a PartnerClient object in the Organization's namespace: the partner, the
// application, the redirect URIs, the pin of the application's newest certificate and whether
// the client is active or suspended. The sign-in service authenticates a partner by the
// certificate's name (its common name is the client id); it never sees the pin. Only fingate-api
// reads the registrar's table, at every call, so a certificate counts only while an active row
// holds its pin; and a client whose application pins no certificate, or whose partner is
// suspended, is asked for suspended, so the controller disables it and the sign-in service
// issues nothing more for it. The organization controller, the only writer of the realm, validates the
// object, builds the client from constants and writes its answer to the object's status, which
// the registrar reads back into its table. It never generates a key pair and never returns a
// private key: a request that holds one is refused and its text erased.
package registrar

import (
	"fmt"
	"regexp"
	"slices"

	"github.com/openova-io/openova/products/fingate/internal/definitions"
	"github.com/openova-io/openova/products/fingate/internal/profile"
)

// idPattern is the form of a partner and of an application identifier, the one the
// organization controller validates.
var idPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{1,40}$`)

// partnerClientID is the form of every client identifier the registrar owns:
// <partner id>.<application id>.<namespace>.
var partnerClientID = regexp.MustCompile(`^[a-z][a-z0-9-]{1,40}\.[a-z][a-z0-9-]{1,40}\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// Owned reports whether the client identifier is one the registrar keeps.
func Owned(clientID string) bool { return partnerClientID.MatchString(clientID) }

// ClientID is the identifier the organization controller derives for the client of one
// application of the Organization in namespace; it is also the certificate's common name.
func ClientID(namespace, partnerID, applicationID string) string {
	return partnerID + "." + applicationID + "." + namespace
}

// Client is the partner client one application of the definitions asks for.
type Client struct {
	ClientID      string
	PartnerID     string
	ApplicationID string
	RedirectURIs  []string
	// Thumbprint is the base64url SHA-256 of the application's newest pinned certificate, or
	// empty when it pins none.
	Thumbprint string
	// Wanted is true when Refusal finds nothing: the client is made, its spec taken from the
	// definitions, and a certificate may be signed for it.
	Wanted bool
	// Active is true when the client is wanted AND the application pins a certificate;
	// otherwise Reason says why it is asked for suspended (the organization controller then
	// disables it, so the sign-in service issues nothing more for it), and a client never
	// asked for is not asked for.
	Active bool
	Reason string
}

// NoCertificate is the reason of a wanted client whose application pins no certificate (none
// yet, or its last one revoked): the client is asked for suspended until one is pinned.
const NoCertificate = "the application pins no active certificate"

// Desired returns the client every application of the definitions asks for, under the
// profile's security rules. A client is wanted exactly when Refusal finds nothing, the
// predicate that also decides whether a certificate is signed for the application, and active
// when it is wanted and its application pins a certificate.
func Desired(namespace string, defs *definitions.Definitions, sec profile.Security) []Client {
	if defs == nil {
		return nil
	}
	var out []Client
	for _, p := range defs.Partners {
		for _, a := range p.Applications {
			c := Client{
				ClientID: ClientID(namespace, p.ID, a.ID), PartnerID: p.ID, ApplicationID: a.ID,
				RedirectURIs: append([]string{}, a.RedirectURIs...), Thumbprint: newest(a.Certificates),
			}
			c.Reason = Refusal(defs, sec, p.ID, a.ID)
			c.Wanted = c.Reason == ""
			if c.Wanted && c.Thumbprint == "" {
				c.Reason = NoCertificate
			}
			c.Active = c.Reason == ""
			out = append(out, c)
		}
	}
	return out
}

// newest is the pin of the certificate with the latest notAfter, a date the definitions
// validated, so the dates compare as text.
func newest(certs []definitions.Certificate) string {
	var pin, after string
	for _, c := range certs {
		if c.NotAfter > after {
			pin, after = c.SHA256, c.NotAfter
		}
	}
	return pin
}

// Refusal says why the application gets neither an active client nor a certificate; empty
// when it gets both. It is the one predicate of both: the client pass and the certificate
// request call it with the same definitions and the same profile.
func Refusal(defs *definitions.Definitions, sec profile.Security, partnerID, applicationID string) string {
	if defs == nil {
		return "no definitions are loaded"
	}
	var p *definitions.Partner
	var a *definitions.Application
	for i := range defs.Partners {
		if defs.Partners[i].ID != partnerID {
			continue
		}
		for j := range defs.Partners[i].Applications {
			if defs.Partners[i].Applications[j].ID == applicationID {
				p, a = &defs.Partners[i], &defs.Partners[i].Applications[j]
			}
		}
	}
	switch {
	case p == nil:
		return fmt.Sprintf("the definitions hold no application %s.%s", partnerID, applicationID)
	case !idPattern.MatchString(partnerID) || !idPattern.MatchString(applicationID):
		return fmt.Sprintf("the identifiers %s and %s are not of the form %s", partnerID, applicationID, idPattern)
	case p.State != "approved":
		return fmt.Sprintf("the partner is %s", p.State)
	case !slices.Contains(sec.ClientAuth, a.ClientAuth):
		return fmt.Sprintf("the profile does not allow the client authentication %s", a.ClientAuth)
	case len(sec.SigningAlgorithms) == 0:
		return "the profile names no signing algorithm"
	case a.ClientAuth != "tls_client_auth":
		return fmt.Sprintf("%s is not offered: a partner client authenticates with its certificate (tls_client_auth)", a.ClientAuth)
	}
	return ""
}
