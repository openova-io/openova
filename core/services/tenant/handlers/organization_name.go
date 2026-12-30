package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// organizationNameTaken asks the provisioning service whether an Organization
// of the Sovereign already holds the name slug. This service's own table knows
// only the Organizations that were ordered through it; one with a record and
// no row here would otherwise share its name with a new row. The call carries
// the caller's own Authorization. An error means the question has no answer:
// the caller of this function must then refuse the name.
func (h *Handler) organizationNameTaken(ctx context.Context, slug, authorization string) (bool, error) {
	if h.ProvisioningURL == "" {
		return false, fmt.Errorf("provisioning URL not configured")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	path := "/provisioning/organization-names/" + url.PathEscape(slug)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.ProvisioningURL+path, nil)
	if err != nil {
		return false, fmt.Errorf("build request: %w", err)
	}
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false, fmt.Errorf("GET %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	var answer struct {
		Taken *bool `json:"taken"`
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&answer)
	if resp.StatusCode != http.StatusOK || err != nil || answer.Taken == nil {
		return false, fmt.Errorf("provisioning %s returned %d without a clear answer", path, resp.StatusCode)
	}
	return *answer.Taken, nil
}
