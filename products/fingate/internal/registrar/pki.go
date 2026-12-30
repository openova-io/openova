package registrar

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/openova-io/openova/products/fingate/internal/token"
)

// SignPath is the OpenBao path of the PKI role the registrar signs through: the role
// fingate-partner of pki-partner/, the authority of partner certificates only, whose allowed
// names are templated from the registrar's own namespace. It is the registrar's only path at
// OpenBao: it never asks OpenBao to issue a certificate (which would make the key pair), to list
// or to revoke one.
const SignPath = "/v1/pki-partner/sign/fingate-partner"

// SignBound is the longest a call to SignPath may take: the call has that timeout, and it is made
// only while more of the claim's lease remains than this.
const SignBound = 30 * time.Second

// MaxPartnerTTL is the longest lifetime of a partner certificate: the max_ttl of the role
// fingate-partner in the OpenBao chart. The registrar refuses a --ttl above it.
const MaxPartnerTTL = 8760 * time.Hour

// ErrPrivateKey is the refusal of a request that holds a private key.
var ErrPrivateKey = errors.New("the request holds a private key: send only a certificate request, never the key")

// CheckRequest reads one PEM certificate request and checks it before it is sent. The
// certificate's names are the registrar's to set from its record of the application, so a
// request that names anything is refused here with that reason.
func CheckRequest(text string) (*x509.CertificateRequest, error) {
	if strings.Contains(text, "PRIVATE KEY") {
		return nil, ErrPrivateKey
	}
	block, rest := pem.Decode([]byte(text))
	if block == nil || (block.Type != "CERTIFICATE REQUEST" && block.Type != "NEW CERTIFICATE REQUEST") {
		return nil, errors.New("the request is not one PEM certificate request")
	}
	if len(bytes.TrimSpace(rest)) != 0 {
		return nil, errors.New("the request holds more than one PEM block")
	}
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("the certificate request does not parse: %w", err)
	}
	if err := csr.CheckSignature(); err != nil {
		return nil, fmt.Errorf("the certificate request's signature does not verify: %w", err)
	}
	if len(csr.Subject.Names) != 0 || len(csr.DNSNames)+len(csr.EmailAddresses)+len(csr.IPAddresses)+len(csr.URIs) != 0 {
		return nil, errors.New("the request carries a name: the certificate's names come from the registrar's record of the application, so send a request with an empty subject and no alternative names")
	}
	switch k := csr.PublicKey.(type) {
	case *rsa.PublicKey:
		if k.N.BitLen() < 2048 {
			return nil, fmt.Errorf("the RSA key has %d bits, at least 2048 are needed", k.N.BitLen())
		}
	case *ecdsa.PublicKey:
		if k.Curve != elliptic.P256() && k.Curve != elliptic.P384() && k.Curve != elliptic.P521() {
			return nil, errors.New("the elliptic curve is not P-256, P-384 or P-521")
		}
	case ed25519.PublicKey:
	default:
		return nil, fmt.Errorf("the key type %T is not RSA, ECDSA or Ed25519", k)
	}
	return csr, nil
}

// Names are the two names of a partner application's certificate: the common name
// <partner>.<application>.<namespace> and the one URI name
// urn:openova:fingate-partner:<namespace>:<partner>.<application>. Both name the partner's client
// inside the Organization; neither names the registrar. The PKI role fingate-partner signs only
// names under the namespace of the token that asks, so no Organization can name another.
func Names(namespace, partnerID, applicationID string) (commonName, uri string) {
	return partnerID + "." + applicationID + "." + namespace, token.PartnerURI(namespace, partnerID, applicationID)
}

// PKI signs certificate requests through the role fingate-partner.
type PKI struct {
	OpenBao   *OpenBao
	Namespace string // the Organization's namespace, the registrar's own
	TTL       string
}

// Issued is one certificate signed through the role.
type Issued struct {
	PEM      string
	Serial   string
	SHA256   string // base64url SHA-256 of the DER form: the pin the definitions hold
	NotAfter time.Time
}

// Sign signs the checked request of the application r names, with the names Names gives, and
// returns the certificate after making sure it is for the request's key and carries those names
// and no other. When OpenBao signed but the answer fails those checks, the error comes with the
// serial OpenBao answered, so the caller records it; the certificate is never answered.
func (p *PKI) Sign(ctx context.Context, r Request, csr *x509.CertificateRequest) (Issued, error) {
	cn, uri := Names(p.Namespace, r.PartnerID, r.ApplicationID)
	var signed struct {
		Data struct {
			Certificate string `json:"certificate"`
			Serial      string `json:"serial_number"`
		} `json:"data"`
	}
	body := map[string]any{"csr": r.Text, "common_name": cn, "uri_sans": uri, "exclude_cn_from_sans": true, "ttl": p.TTL}
	if signIn, err := p.OpenBao.call(ctx, SignPath, body, &signed); err != nil {
		var se *StatusError
		switch {
		case signIn:
			return Issued{}, err
		case errors.As(err, &se) && se.Code == http.StatusBadRequest:
			return Issued{}, &RefusedError{Reason: reason(se.Body)}
		}
		return Issued{}, fmt.Errorf("openbao: sign: %w", err)
	}
	bad := Issued{Serial: signed.Data.Serial}
	block, _ := pem.Decode([]byte(signed.Data.Certificate))
	if block == nil || block.Type != "CERTIFICATE" {
		return bad, errors.New("openbao: the answer holds no certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return bad, fmt.Errorf("openbao: the certificate does not parse: %w", err)
	}
	if !bytes.Equal(cert.RawSubjectPublicKeyInfo, csr.RawSubjectPublicKeyInfo) {
		return bad, errors.New("openbao: the certificate is not for the request's key")
	}
	if cert.Subject.CommonName != cn || len(cert.URIs) != 1 || cert.URIs[0].String() != uri ||
		len(cert.DNSNames)+len(cert.EmailAddresses)+len(cert.IPAddresses) != 0 {
		return bad, fmt.Errorf("openbao: the certificate does not carry exactly the names %s and %s", cn, uri)
	}
	pin := sha256.Sum256(cert.Raw)
	return Issued{
		PEM:      string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})),
		Serial:   signed.Data.Serial,
		SHA256:   base64.RawURLEncoding.EncodeToString(pin[:]),
		NotAfter: cert.NotAfter.UTC(),
	}, nil
}

// RefusedError is the PKI role's refusal of one request: the request is at fault, so it is
// refused for good. Any other failure leaves the request pending for a later pass.
type RefusedError struct{ Reason string }

func (e *RefusedError) Error() string { return "the signing role refused the request: " + e.Reason }

// reason is the text of OpenBao's errors list, or the answer as it is.
func reason(body string) string {
	var answer struct {
		Errors []string `json:"errors"`
	}
	if json.Unmarshal([]byte(body), &answer) == nil && len(answer.Errors) > 0 {
		return strings.Join(answer.Errors, "; ")
	}
	return body
}
