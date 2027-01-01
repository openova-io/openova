// identity.go: providers.KeyProber of this adapter. The adapter mints no
// identity, so it has no providers.IdentityManager and the command
// provider-identity answers its verbs mint, rotate and revoke with "not
// supported by this pack". The keys of the identity that is there are
// own_key.go.
//
// ProbeKey sends the request ValidateCreds sends, one signed
// GetCallerIdentity, which no policy can deny to a live key. Status 200 is
// accepted. Two codes of status 403 are rejected:
//   - InvalidClientTokenId: the access key is deleted or inactive;
//   - SignatureDoesNotMatch: the secret half is not the access key's. A
//     request signed under a clock that is wrong gets the same code, so it
//     counts only when the clock of the answer (its Date header) agrees with
//     the clock that signed.
//
// Every other answer is not known.

package aws

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

var _ providers.KeyProber = (*Provider)(nil)

const (
	// deadKeyCode is the error code of the security token service for an
	// access key that does not exist or is inactive.
	deadKeyCode = "InvalidClientTokenId"
	// wrongSignatureCode is its error code for a signature the access key's
	// secret half did not make.
	wrongSignatureCode = "SignatureDoesNotMatch"
	// clockAgreement is less than the 15 minutes the service lets a request's
	// time differ from its own.
	clockAgreement = 5 * time.Minute
)

// ProbeKey implements providers.KeyProber.
func (p *Provider) ProbeKey(ctx context.Context, creds providers.ProviderCreds) (bool, error) {
	signed := p.now()
	status, body, at, err := p.callerIdentity(ctx, creds)
	if err != nil {
		return false, err
	}
	if status == http.StatusOK {
		return true, nil
	}
	var answer struct {
		Code string `xml:"Error>Code"`
	}
	if err := xml.Unmarshal(body, &answer); err == nil && status == http.StatusForbidden {
		switch answer.Code {
		case deadKeyCode:
			return false, nil
		case wrongSignatureCode:
			if !at.IsZero() && at.Sub(signed).Abs() <= clockAgreement {
				return false, nil
			}
			return false, errors.New("aws: probe: the signature is not accepted and the clock of the service does not agree with this one, so the answer says nothing about the key")
		}
	}
	return false, fmt.Errorf("aws: probe: the answer status %d of the security token service says nothing about the key", status)
}
