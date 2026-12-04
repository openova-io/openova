// Package orgnames is where the engine writes the names of a Sovereign's
// Organizations (SOV-330): its PowerDNS client, the one switch to the
// Sovereign's own PowerDNS, and the registrar step of the pool domains.
package orgnames

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// PowerDNSWriter is a minimal PowerDNS API client matching the subset
// the Organization pipeline needs: PATCH zones/<zone> with one or more
// RRsets. Kept narrow on purpose — the orchestrator never lists,
// creates, or deletes whole zones (the otech zone already exists).
type PowerDNSWriter struct {
	BaseURL    string
	ServerID   string // PowerDNS server identifier; "localhost" by default
	APIKey     string
	HTTPClient *http.Client
}

// NewPowerDNSWriter returns a configured client. Empty baseURL or
// apiKey returns nil so the orchestrator can fall back to the no-op
// writer.
func NewPowerDNSWriter(baseURL, apiKey string) *PowerDNSWriter {
	if strings.TrimSpace(baseURL) == "" || strings.TrimSpace(apiKey) == "" {
		return nil
	}
	return &PowerDNSWriter{
		BaseURL:    strings.TrimRight(baseURL, "/"),
		ServerID:   "localhost",
		APIKey:     apiKey,
		HTTPClient: &http.Client{Timeout: 30 * time.Second},
	}
}

// RRSet is the API shape the orchestrator emits.
type RRSet struct {
	Name       string   `json:"name"`
	Type       string   `json:"type"`
	TTL        int      `json:"ttl"`
	ChangeType string   `json:"changetype"`
	Records    []Record `json:"records"`
}

// Record is one record of an RRSet.
type Record struct {
	Content  string `json:"content"`
	Disabled bool   `json:"disabled"`
}

// PatchRRSets PATCHes a list of RRsets. PowerDNS REPLACE is the only
// changetype the orchestrator uses — idempotent, re-runnable, and the
// canonical "create or update" shape per the PowerDNS HTTP API.
func (w *PowerDNSWriter) PatchRRSets(ctx context.Context, zone string, rrsets []RRSet) error {
	body := struct {
		RRSets []RRSet `json:"rrsets"`
	}{RRSets: rrsets}
	raw, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}
	srv := w.ServerID
	if srv == "" {
		srv = "localhost"
	}
	url := fmt.Sprintf("%s/api/v1/servers/%s/zones/%s.", w.BaseURL, srv, strings.TrimRight(zone, "."))
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, url, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("X-API-Key", w.APIKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := w.HTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("powerdns PATCH: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("powerdns PATCH HTTP %d: %s", resp.StatusCode, string(respBody))
	}
	return nil
}

// The Service of kit slot 11 and the mounted file of the key bp-powerdns
// generates (its copy powerdns-org-dns-api-key); the tests replace them.
var (
	LocalPowerDNSURL = "http://powerdns.powerdns.svc.cluster.local:8081"
	LocalKeyFile     = "/var/run/secrets/org-dns/api-key"
)

// Local is the one switch of the engine's writes of Organization names,
// CATALYST_ORG_DNS (the kit key ORG_DNS). With "local" it returns true and the
// writer of the Sovereign's own PowerDNS, the key read from LocalKeyFile on
// every call, or an error naming what is missing; the central PowerDNS is never
// written then. Any other value returns false: the central write.
func Local() (*PowerDNSWriter, bool, error) {
	if strings.TrimSpace(os.Getenv("CATALYST_ORG_DNS")) != "local" {
		return nil, false, nil
	}
	raw, err := os.ReadFile(filepath.Clean(LocalKeyFile))
	if err == nil && strings.TrimSpace(string(raw)) == "" {
		err = errors.New("the file is empty")
	}
	if err != nil {
		return nil, true, fmt.Errorf("the Organization names are written into the Sovereign's own PowerDNS (CATALYST_ORG_DNS=local), whose key %s is not readable yet: %w", LocalKeyFile, err)
	}
	return NewPowerDNSWriter(LocalPowerDNSURL, strings.TrimSpace(string(raw))), true, nil
}
