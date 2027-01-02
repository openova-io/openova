// Package catalog holds the minimal read-only HTTP clients the tenant service
// uses when validating day-2 installs: the catalog service is the source of
// the resource footprint (RAM/CPU/disk) of each app, and the committed
// commerce offer, read from billing (offer.go), is the source of the capacity
// of each plan.
package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// App mirrors the subset of the catalog App document this service cares about.
type App struct {
	ID           string   `json:"id"`
	Slug         string   `json:"slug"`
	Name         string   `json:"name"`
	Dependencies []string `json:"dependencies"`
	Shareable    bool     `json:"shareable"`
	Kind         string   `json:"kind"`
	System       bool     `json:"system"`
	// Deployable=false means the catalog lists the app but the provisioning
	// template isn't wired yet. InstallApp rejects with 400. See issue #102.
	Deployable bool `json:"deployable"`
	RamMB      int  `json:"ram_mb"`
	CpuMilli   int  `json:"cpu_milli"`
	DiskGB     int  `json:"disk_gb"`
}

// Client talks to the catalog service over HTTP. BaseURL should point at the
// catalog service root, e.g. "http://catalog.org-services.svc.cluster.local:8082".
type Client struct {
	BaseURL string
	HTTP    *http.Client
	read    *answer // not nil: what ListApps gives back (Read)
}

type answer struct {
	apps []App
	err  error
}

// Read asks the catalog now and returns a client whose ListApps gives back that
// answer, for a caller that cannot wait for another service later.
func (c *Client) Read(ctx context.Context) *Client {
	apps, err := c.ListApps(ctx)
	return &Client{BaseURL: c.BaseURL, HTTP: c.HTTP, read: &answer{apps, err}}
}

// New constructs a catalog client with a sensible default timeout.
func New(baseURL string) *Client {
	return &Client{
		BaseURL: strings.TrimRight(baseURL, "/"),
		HTTP:    &http.Client{Timeout: 5 * time.Second},
	}
}

// ListApps returns the full app catalog. Cheap enough to call per-install
// because the catalog is small (~30 docs) and the hot path already waits on
// several other network calls.
func (c *Client) ListApps(ctx context.Context) ([]App, error) {
	if c.read != nil {
		return c.read.apps, c.read.err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/catalog/apps", nil)
	if err != nil {
		return nil, err
	}
	res, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("catalog: list apps: status %d", res.StatusCode)
	}
	var out []App
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}
