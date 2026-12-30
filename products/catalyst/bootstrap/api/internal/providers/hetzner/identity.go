// identity.go: providers.KeyProber of this adapter. The cloud's API token is
// made and deleted in its console only, so the adapter has no
// providers.IdentityManager and the command provider-identity answers its
// verbs mint, rotate and revoke with "not supported by this pack".
//
// ProbeKey reads one page of one server with the token: 200 is accepted,
// 401 is rejected, anything else (403, 429, 5xx, no answer) is not known.

package hetzner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

var _ providers.KeyProber = (*Provider)(nil)

// probeURL is the read of ProbeKey. A package variable only so a test can
// point it at a fake cloud.
var probeURL = "https://api.hetzner.cloud/v1/servers?per_page=1"

// probeClient bounds the probe.
var probeClient = &http.Client{Timeout: 30 * time.Second}

// ProbeKey implements providers.KeyProber.
func (p *Provider) ProbeKey(ctx context.Context, creds providers.ProviderCreds) (bool, error) {
	token := creds.Get("hcloud_token")
	if token == "" {
		return false, errors.New("hetzner: hcloud_token is required")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, probeURL, nil)
	if err != nil {
		return false, fmt.Errorf("hetzner: probe: build the request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := probeClient.Do(req)
	if err != nil {
		return false, fmt.Errorf("hetzner: probe: no answer: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	switch resp.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusUnauthorized:
		return false, nil
	default:
		return false, fmt.Errorf("hetzner: probe: the answer status %d says nothing about the token", resp.StatusCode)
	}
}
