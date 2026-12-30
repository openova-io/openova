// identity.go: providers.KeyProber of this adapter, and why it has no
// providers.IdentityManager.
//
// The spike on a scoped identity per Sovereign on this cloud
// (docs/ledger/plan/spikes/SOV-070.md) answered "Outcome: supplied": the
// cloud's API gateway publishes no identity route, so no key can be minted,
// rotated or deleted through the API, by the parent or by the child. The
// adapter therefore implements ProbeKey alone, and the command
// provider-identity answers its verbs mint, rotate and revoke with "not
// supported by this pack".
//
// ProbeKey reads the three answers the spike measured on a signed read of
// one network (list networks, limit 1):
//   - 200: the key is accepted;
//   - 401 with error code APIGW.0301 ("ak ... not exist", "get token
//     error"): the key is rejected;
//   - anything else, among them 404 APIGW.0101 (the route is not published,
//     a capability answer), 403, 429 and 5xx, and no answer at all: not
//     known.

package huawei

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

var _ providers.KeyProber = (*Provider)(nil)

// codeRejected is the gateway's error code of a key it does not accept.
const codeRejected = "APIGW.0301"

// ProbeKey implements providers.KeyProber.
func (p *Provider) ProbeKey(ctx context.Context, creds providers.ProviderCreds) (bool, error) {
	hw, err := credsFromProviderCreds(creds)
	if err != nil {
		return false, err
	}
	url := fmt.Sprintf("%s/v1/%s/vpcs?limit=1", endpointFor("vpc", hw.Region, hw.Domain), hw.ProjectID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false, fmt.Errorf("huawei: probe: build the request: %w", err)
	}
	if _, err := signRequest(req, hw, nil); err != nil {
		return false, fmt.Errorf("huawei: probe: sign the request: %w", err)
	}
	resp, err := httpClientFor(hw).Do(req)
	if err != nil {
		return false, fmt.Errorf("huawei: probe: no answer: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return false, fmt.Errorf("huawei: probe: read the answer of status %d: %w", resp.StatusCode, err)
	}
	var e struct {
		Code string `json:"error_code"`
	}
	_ = json.Unmarshal(body, &e)
	switch {
	case resp.StatusCode == http.StatusOK:
		return true, nil
	case resp.StatusCode == http.StatusUnauthorized && e.Code == codeRejected:
		return false, nil
	default:
		return false, fmt.Errorf("huawei: probe: the answer status %d, error code %q, says nothing about the key", resp.StatusCode, e.Code)
	}
}
