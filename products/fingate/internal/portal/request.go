package portal

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/openova-io/openova/products/fingate/internal/definitions"
	"github.com/openova-io/openova/products/fingate/internal/registrar"
	"github.com/openova-io/openova/products/fingate/internal/token"
)

// Submission is the form a developer sends: one partner with one application. It is stored as
// submitted, with the pin of a given certificate added; it never becomes a partner by itself.
type Submission struct {
	PartnerID   string      `json:"partnerId"`
	LegalName   string      `json:"legalName"`
	Contacts    []string    `json:"contacts"`
	Application Application `json:"application"`
}

// Application is the application of a submission.
type Application struct {
	ID string `json:"id"`
	// ClientAuth is tls_client_auth, the only way the portal offers: the registrar registers a
	// client only with its certificate, so a request for another way is refused, never stored.
	ClientAuth   string   `json:"clientAuth"`
	RedirectURIs []string `json:"redirectUris"`
	Products     []string `json:"products"`
	Webhook      string   `json:"webhook,omitempty"`
	// Exactly one of the two: a PEM certificate request the bank's issuer signs at approval,
	// or a PEM certificate the partner already holds.
	CertificateRequest string `json:"certificateRequest,omitempty"`
	Certificate        string `json:"certificate,omitempty"`
	// Certificates is the pin of Certificate; Check fills it, a sent value is replaced.
	Certificates []definitions.Certificate `json:"certificates,omitempty"`
}

// ClientID is the client identifier the application gets: <partner id>.<application id>.
func (s *Submission) ClientID() string { return s.PartnerID + "." + s.Application.ID }

// places names the fields of the synthetic definitions document as the form names them.
var places = strings.NewReplacer("definitions: ", "", "partners[0].applications[0]", "application", "partners[0]", "partner")

// Check normalises the submission and returns every broken rule as a sentence. A submission
// passes the rules of the definitions entry it would become, and the portal's own: mutual TLS
// (tls_client_auth) and no other way, at least one product, and exactly one certificate request
// the registrar accepts or one certificate, alone and without a key, that has not expired at now.
func (s *Submission) Check(now time.Time) []string {
	s.PartnerID = strings.TrimSpace(s.PartnerID)
	s.LegalName = strings.TrimSpace(s.LegalName)
	a := &s.Application
	a.ID = strings.TrimSpace(a.ID)
	a.Webhook = strings.TrimSpace(a.Webhook)
	a.CertificateRequest = strings.TrimSpace(a.CertificateRequest)
	a.Certificate = strings.TrimSpace(a.Certificate)
	a.Certificates = nil
	if s.Contacts == nil {
		s.Contacts = []string{}
	}
	if a.RedirectURIs == nil {
		a.RedirectURIs = []string{}
	}
	if a.Products == nil {
		a.Products = []string{}
	}
	var bad []string
	if len(s.Contacts) == 0 {
		bad = append(bad, "give at least one contact e-mail address")
	}
	if len(a.Products) == 0 {
		bad = append(bad, "choose at least one product")
	}
	if a.ClientAuth == "private_key_jwt" {
		// The definitions allow it, the registrar does not register it yet: the partner would be
		// approved for a client that cannot sign in.
		bad = append(bad, "private_key_jwt is not offered yet: the bank registers a client only with mutual TLS (tls_client_auth)")
	}
	switch {
	case a.CertificateRequest == "" && a.Certificate == "":
		bad = append(bad, "give a certificate request or a certificate")
	case a.CertificateRequest != "" && a.Certificate != "":
		bad = append(bad, "give a certificate request or a certificate, not both")
	case a.CertificateRequest != "":
		// The registrar's own rules: one request block, no private key, no name, a strong key.
		// A request it would refuse at approval is refused here, before it is stored.
		if _, err := registrar.CheckRequest(a.CertificateRequest); err != nil {
			bad = append(bad, "the certificate request is refused: "+err.Error())
		}
	default:
		b, rest := pem.Decode([]byte(a.Certificate))
		if strings.Contains(a.Certificate, "PRIVATE KEY") {
			bad = append(bad, "the certificate holds a private key: send only the certificate, never the key")
		} else if b == nil || b.Type != "CERTIFICATE" {
			bad = append(bad, "the certificate is not a PEM CERTIFICATE block")
		} else if len(bytes.TrimSpace(rest)) != 0 {
			bad = append(bad, "the certificate holds more than one PEM block: send only the application's own certificate")
		} else if cert, err := x509.ParseCertificate(b.Bytes); err != nil {
			bad = append(bad, "the certificate cannot be read: "+err.Error())
		} else if !now.Before(cert.NotAfter) {
			bad = append(bad, "the certificate expired on "+cert.NotAfter.UTC().Format(time.DateOnly))
		} else {
			a.Certificates = []definitions.Certificate{{SHA256: token.Thumbprint(cert.Raw),
				NotAfter: cert.NotAfter.UTC().Format(time.DateOnly)}}
		}
	}
	entry := definitions.Definitions{Profile: "portal", Host: "portal.invalid",
		Ledger: definitions.Ledger{Target: "dns:///portal.invalid:443"},
		Partners: []definitions.Partner{{ID: s.PartnerID, LegalName: s.LegalName, Contacts: s.Contacts,
			State: "approved", Applications: []definitions.Application{{ID: a.ID, ClientAuth: a.ClientAuth,
				RedirectURIs: a.RedirectURIs, Certificates: a.Certificates,
				Products: a.Products, Webhook: a.Webhook}}}}}
	raw, err := yaml.Marshal(entry)
	if err != nil {
		return append(bad, "the request cannot be checked: "+err.Error())
	}
	if _, err := definitions.Parse(raw); err != nil {
		for _, line := range strings.Split(err.Error(), "\n") {
			bad = append(bad, places.Replace(line))
		}
	}
	return bad
}
