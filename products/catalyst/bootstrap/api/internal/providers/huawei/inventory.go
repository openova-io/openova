// inventory.go — providers.InventoryLister of the reference adapter: the
// servers of one Sovereign in one cloud region, read from the paged server
// list of the compute service (GET /v1/{project}/cloudservers/detail) with
// read requests only.
//
// The list call has no exact name filter (its name parameter is a fuzzy
// match), so the adapter reads every page of the project and keeps the
// servers the scope owns (InventoryScope.Owns) whose VPC (metadata.vpc_id) is
// a network of the scope. Nothing outside the prefix leaves the adapter.
//
// The pages are numbered from 1 (offset) and the answer names the total
// (count). The listing is complete when the servers read reach the count;
// it is not known when a page fails or cannot be read, when an answer names
// no count, when the count changes or a server comes back on a later page
// (the list moved while it was read), when a page is empty before the
// count is reached, or after inventoryMaxPages pages.
package huawei

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

const (
	// inventoryPageSize is the limit of one page: the most the list call answers.
	inventoryPageSize = 1000
	// inventoryMaxPages bounds a listing: 100 pages of 1000 servers.
	inventoryMaxPages = 100
	// inventoryMaxBody bounds the body of one page.
	inventoryMaxBody = 64 << 20
)

var _ providers.InventoryLister = (*Provider)(nil)

// ecsDetail is the part of one server of the list call the inventory reads.
type ecsDetail struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
	Flavor struct {
		ID    string          `json:"id"`
		VCPUs json.RawMessage `json:"vcpus"` // a string of digits; a number on some versions
		RAM   json.RawMessage `json:"ram"`   // MiB, as vcpus
	} `json:"flavor"`
	Image struct {
		ID string `json:"id"`
	} `json:"image"`
	Addresses map[string][]struct {
		Addr string `json:"addr"`
		Type string `json:"OS-EXT-IPS:type"` // fixed | floating
		MAC  string `json:"OS-EXT-IPS-MAC:mac_addr"`
	} `json:"addresses"`
	Metadata struct {
		VPCID string `json:"vpc_id"`
	} `json:"metadata"`
	Tags []string `json:"tags"` // "key=value"
}

// ListMachines implements providers.InventoryLister. creds are those of
// credsFromProviderCreds; the endpoint is the one of scope.CloudRegion.
func (p *Provider) ListMachines(ctx context.Context, creds providers.ProviderCreds, scope providers.InventoryScope) (providers.InventoryResult, error) {
	if err := scope.Check(); err != nil {
		return providers.InventoryResult{}, err
	}
	hw, err := credsFromProviderCreds(creds)
	if err != nil {
		return providers.InventoryNotKnown(scope, err)
	}
	client := httpClientFor(hw)
	client.Transport = providers.InventoryTransport(ctx, client.Transport)
	servers, err := listServerPages(ctx, client, hw, scope.CloudRegion)
	if err != nil {
		return providers.InventoryNotKnown(scope, err)
	}
	in := map[string]bool{}
	for _, n := range scope.NetworkIDs {
		in[n] = true
	}
	var machines []providers.InventoryMachine
	for _, s := range servers {
		if !scope.Owns(s.Name) {
			continue
		}
		if s.Metadata.VPCID == "" {
			return providers.InventoryNotKnown(scope, fmt.Errorf("server %s (%s) names no VPC: its network is not known", s.ID, s.Name))
		}
		if in[s.Metadata.VPCID] {
			machines = append(machines, inventoryMachine(s, scope.CloudRegion))
		}
	}
	return providers.InventoryComplete(scope, machines), nil
}

// listServerPages reads every page of the server list of region.
func listServerPages(ctx context.Context, client *http.Client, hw hwCreds, region string) ([]ecsDetail, error) {
	base := fmt.Sprintf("%s/v1/%s/cloudservers/detail", endpointFor("ecs", region, hw.Domain), hw.ProjectID)
	var out []ecsDetail
	seen := map[string]bool{}
	total := -1
	for page := 1; ; page++ {
		if page > inventoryMaxPages {
			return nil, fmt.Errorf("the server list is longer than %d pages of %d", inventoryMaxPages, inventoryPageSize)
		}
		var answer struct {
			Count   *int        `json:"count"`
			Servers []ecsDetail `json:"servers"`
		}
		if err := getPage(ctx, client, hw, fmt.Sprintf("%s?limit=%d&offset=%d", base, inventoryPageSize, page), &answer); err != nil {
			return nil, fmt.Errorf("page %d of the server list: %w", page, err)
		}
		switch {
		case answer.Count == nil:
			return nil, fmt.Errorf("page %d of the server list names no count: the end of the list is not known", page)
		case total >= 0 && *answer.Count != total:
			return nil, fmt.Errorf("the server count changed from %d to %d at page %d: the list moved while it was read", total, *answer.Count, page)
		}
		total = *answer.Count
		for _, s := range answer.Servers {
			if s.ID == "" {
				return nil, fmt.Errorf("page %d of the server list holds a server without an id", page)
			}
			if seen[s.ID] {
				return nil, fmt.Errorf("server %s is on page %d again: the list moved while it was read", s.ID, page)
			}
			seen[s.ID] = true
			out = append(out, s)
		}
		switch {
		case len(out) > total:
			return nil, fmt.Errorf("%d servers read, more than the count %d", len(out), total)
		case len(out) == total:
			return out, nil
		case len(answer.Servers) == 0:
			return nil, fmt.Errorf("page %d of the server list is empty after %d of the %d servers of the count", page, len(out), total)
		}
	}
}

// getPage sends one signed GET and decodes its 200 answer into v.
func getPage(ctx context.Context, client *http.Client, hw hwCreds, url string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	if _, err := signRequest(req, hw, nil); err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, inventoryMaxBody))
	if err != nil {
		return err
	}
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return fmt.Errorf("rate limited by the cloud (status 429): %s", snippet(body, 240))
	case resp.StatusCode != http.StatusOK:
		return fmt.Errorf("status %d: %s", resp.StatusCode, snippet(body, 240))
	}
	if err := json.Unmarshal(body, v); err != nil {
		return fmt.Errorf("the answer cannot be read: %w", err)
	}
	return nil
}

// inventoryMachine is the entry of server s, read in region. A field the
// answer does not give is named in NotKnown.
func inventoryMachine(s ecsDetail, region string) providers.InventoryMachine {
	m := providers.InventoryMachine{ID: s.ID, Name: s.Name, Region: region, Network: s.Metadata.VPCID, InstanceUUID: s.ID,
		Flavor: s.Flavor.ID, ImageID: s.Image.ID}
	var notKnown []string
	switch s.Status {
	case "":
		notKnown = append(notKnown, providers.FieldStatus)
	case "ACTIVE":
		m.Status = providers.StatusRunning
	case "SHUTOFF":
		m.Status = providers.StatusStopped
	default:
		m.Status = providers.StatusOther
	}
	if m.Flavor == "" {
		notKnown = append(notKnown, providers.FieldFlavor)
	}
	var ok bool
	if m.VCPU, ok = positiveInt(s.Flavor.VCPUs); !ok {
		notKnown = append(notKnown, providers.FieldVCPU)
	}
	if m.MemoryMiB, ok = positiveInt(s.Flavor.RAM); !ok {
		notKnown = append(notKnown, providers.FieldMemoryMiB)
	}
	if m.ImageID == "" {
		notKnown = append(notKnown, providers.FieldImageID)
	}
	notKnown = append(notKnown, addresses(s, &m)...)
	if s.Tags == nil {
		notKnown = append(notKnown, providers.FieldTags)
	} else {
		m.Tags = map[string]string{}
		for _, t := range s.Tags {
			k, v, _ := strings.Cut(t, "=")
			m.Tags[k] = v
		}
	}
	sort.Strings(notKnown)
	m.NotKnown = notKnown
	return m
}

// addresses fills the private and public addresses and the MAC addresses of
// m from s, each sorted without repeats, and returns the fields it cannot
// know: all three when the answer has no addresses, both kinds of address
// when an address has no type or no value, the MACs when an address has no
// MAC.
func addresses(s ecsDetail, m *providers.InventoryMachine) []string {
	if s.Addresses == nil {
		return []string{providers.FieldPrivateIPs, providers.FieldPublicIPs, providers.FieldMACs}
	}
	private, public, macs := map[string]bool{}, map[string]bool{}, map[string]bool{}
	readable, withMAC := true, true
	for _, list := range s.Addresses {
		for _, a := range list {
			switch {
			case a.Addr == "":
				readable = false
			case a.Type == "fixed":
				private[a.Addr] = true
			case a.Type == "floating":
				public[a.Addr] = true
			default:
				readable = false
			}
			if a.MAC == "" {
				withMAC = false
			}
			macs[a.MAC] = true
		}
	}
	var notKnown []string
	if readable {
		m.PrivateIPs, m.PublicIPs = sortedKeys(private), sortedKeys(public)
	} else {
		notKnown = append(notKnown, providers.FieldPrivateIPs, providers.FieldPublicIPs)
	}
	if withMAC {
		m.MACs = sortedKeys(macs)
	} else {
		notKnown = append(notKnown, providers.FieldMACs)
	}
	return notKnown
}

// sortedKeys returns the keys of set, sorted; never nil.
func sortedKeys(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// positiveInt reads a whole number above 0 written as a JSON number or a
// string of digits; ok is false for anything else, a missing value included.
func positiveInt(raw json.RawMessage) (int, bool) {
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		var n json.Number
		if err := json.Unmarshal(raw, &n); err != nil {
			return 0, false
		}
		s = n.String()
	}
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}
