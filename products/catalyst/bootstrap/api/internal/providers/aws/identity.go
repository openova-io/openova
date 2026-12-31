// identity.go: providers.KeyProber of this adapter. The adapter mints no
// identity, so it has no providers.IdentityManager and the command
// provider-identity answers its verbs mint, rotate and revoke with "not
// supported by this pack". The keys of the identity that is there are
// own_key.go.
//
// ProbeKey sends the request ValidateCreds sends, one signed
// GetCallerIdentity, which no policy can deny to a live key. Status 200 is
// accepted. The service answers InvalidClientTokenId for an access key that
// is deleted or inactive: that code alone is rejected. Every other answer is
// not known, also the other codes of status 403: SignatureDoesNotMatch is
// also the answer to a clock that is wrong, and says nothing about the key.

package aws

import (
	"context"
	"encoding/xml"
	"fmt"
	"net/http"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

var _ providers.KeyProber = (*Provider)(nil)

// deadKeyCode is the error code of the security token service for an access
// key that does not exist or is inactive.
const deadKeyCode = "InvalidClientTokenId"

// ProbeKey implements providers.KeyProber.
func (p *Provider) ProbeKey(ctx context.Context, creds providers.ProviderCreds) (bool, error) {
	status, body, err := p.callerIdentity(ctx, creds)
	if err != nil {
		return false, err
	}
	if status == http.StatusOK {
		return true, nil
	}
	var answer struct {
		Code string `xml:"Error>Code"`
	}
	if err := xml.Unmarshal(body, &answer); err == nil && status == http.StatusForbidden && answer.Code == deadKeyCode {
		return false, nil
	}
	return false, fmt.Errorf("aws: probe: the answer status %d of the security token service says nothing about the key", status)
}
