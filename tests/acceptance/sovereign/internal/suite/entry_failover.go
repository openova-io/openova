package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check NET-G14, entry follows edge health (NET-200), suite step ENTRY.
//
// On a Sovereign of two or more regions one region's PowerDNS writes the
// Sovereign's zone and the other regions hold it as a secondary of that
// writer; the apex of the zone and every name under it without a record of
// its own (*.<zone>) are a LUA record ifportup(443) over the edge address of
// each region, in the order of the network registry: the ConfigMap
// flux-system/sovereign-network-registry, NETWORK_REGISTRY_JSON,
// regions[].edgeAddress (platform/powerdns/chart/templates/
// zone-bootstrap-job.yaml). From the gate run's machine:
//
//   - ENTRY-1: the registry lists the edge address of two or more regions,
//     and the name server of each region (at the address the delegation names,
//     delegatedAddresses) answers the apex and a name only the wildcard
//     covers with authority and one edge address;
//   - ENTRY-2: within 60 seconds every region's name server answers both
//     names with the edge address of the first region, in registry order,
//     whose port 443 accepts a connection from the gate run's machine.
//
// A Sovereign of one region has no entry to fail over: both steps are SKIP.
// The check stops nothing and creates nothing.
const entryFailoverID = "NET-G14"

// entryFailoverProbe is the name under the zone that only the wildcard covers.
const entryFailoverProbe = "entry-probe"

// entryFailoverWithin bounds the wait for the answers to follow the edges'
// health (the name servers check port 443 on their own interval);
// entryFailoverEvery is the pause between two rounds. entryPortDial is how the
// check reaches an edge's port 443. The tests replace all four.
var (
	entryFailoverWithin = 60 * time.Second
	entryFailoverEvery  = 5 * time.Second
	entryPortTimeout    = 3 * time.Second
	entryPortDial       = (&net.Dialer{}).DialContext
)

type entryFailoverCheck struct{}

func init() { RegisterCheck(entryFailoverCheck{}) }

func (entryFailoverCheck) ID() string { return entryFailoverID }

func (entryFailoverCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	fqdn := strings.ToLower(strings.TrimSuffix(sovereignFQDN(cc.Prior), "."))
	if fqdn == "" {
		return errors.New("the run did not learn the name of the Sovereign: step D0.1 recorded no sovereignFQDN")
	}
	first := "every region's name server answers the apex and the wildcard of the zone with an edge address of the network registry"
	second := "the answer is the edge address of the first region, in registry order, whose port 443 answers"
	if len(cc.Regions) < 2 {
		reason := "the Sovereign has " + strconv.Itoa(len(cc.Regions)) + " region: there is no entry to fail over"
		rec.Skip("ENTRY-1", first, reason)
		rec.Skip("ENTRY-2", second, reason)
		return nil
	}
	names := []string{fqdn + ".", entryFailoverProbe + "." + fqdn + "."}
	var edges, servers []string
	ready := false
	rec.Step("ENTRY-1", first, func(ev Evidence) error {
		var err error
		edges, err = registryEdges(ctx, cc.Regions[0])
		ev["edges"] = edges
		if err != nil {
			return err
		}
		if len(edges) < 2 {
			return fmt.Errorf("the network registry lists %d edge address: entry has no region to fail over to", len(edges))
		}
		answers := map[string]string{}
		sources := map[string]Evidence{}
		ev["nameServers"] = sources
		for i, region := range cc.Regions {
			sources[region.ID] = Evidence{}
			addresses, err := delegatedAddresses(ctx, cc.Regions, i, sources[region.ID])
			if err != nil {
				return err
			}
			servers = append(servers, addresses[0])
			for _, name := range names {
				got, err := askRecords(ctx, addresses[0], name, dnsTypeA, true)
				answers[region.ID+" "+name] = got
				if err != nil {
					return fmt.Errorf("region %s: the name server %s, %s: %w", region.ID, addresses[0], name, err)
				}
				if !slices.Contains(edges, got) {
					return fmt.Errorf("region %s: the name server %s answers %s with %q, not one edge address of the registry (%s)",
						region.ID, addresses[0], name, got, strings.Join(edges, " "))
				}
			}
		}
		ev["answers"] = answers
		ready = true
		return nil
	})
	if !ready {
		rec.Skip("ENTRY-2", second, "step ENTRY-1 failed")
		return nil
	}
	rec.Step("ENTRY-2", second, func(ev Evidence) error {
		deadline := time.Now().Add(entryFailoverWithin)
		for {
			want, failures := firstOpenEdge(ctx, edges), []string(nil)
			answers := map[string]string{}
			if want == "" {
				failures = append(failures, "no edge address of the registry accepts a connection on port 443: not measured")
			}
			for _, server := range servers {
				for _, name := range names {
					got, err := askRecords(ctx, server, name, dnsTypeA, true)
					answers[server+" "+name] = got
					switch {
					case err != nil:
						failures = append(failures, server+" "+name+": "+err.Error())
					case want != "" && got != want:
						failures = append(failures, fmt.Sprintf("%s answers %s with %q, the first open edge is %q", server, name, got, want))
					}
				}
			}
			ev["want"], ev["answers"] = want, answers
			if len(failures) == 0 {
				return nil
			}
			if !time.Now().Add(entryFailoverEvery).Before(deadline) {
				return fmt.Errorf("within %s: %s", entryFailoverWithin, strings.Join(failures, "; "))
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(entryFailoverEvery):
			}
		}
	})
	return nil
}

// registryEdges are the edge addresses of the network registry region holds,
// in the registry's order of the regions.
func registryEdges(ctx context.Context, region kube.Region) ([]string, error) {
	entries, err := registryEdgeEntries(ctx, region)
	if err != nil {
		return nil, err
	}
	edges := []string{}
	for _, edge := range entries {
		if edge != "" {
			edges = append(edges, edge)
		}
	}
	return edges, nil
}

// registryEdgeEntries is one edge address per region of that registry, "" for
// a region without one, so that entry i belongs to region i.
func registryEdgeEntries(ctx context.Context, region kube.Region) ([]string, error) {
	maps, err := region.GetList(ctx, "configmaps", "flux-system")
	if err != nil {
		return nil, err
	}
	for _, m := range maps {
		if m.Name() != "sovereign-network-registry" {
			continue
		}
		var doc struct {
			Regions []struct {
				EdgeAddress string `json:"edgeAddress"`
			} `json:"regions"`
		}
		if err := json.Unmarshal([]byte(m.Str("data", "NETWORK_REGISTRY_JSON")), &doc); err != nil {
			return nil, fmt.Errorf("NETWORK_REGISTRY_JSON of flux-system/sovereign-network-registry in region %s is not JSON: %w", region.ID, err)
		}
		edges := []string{}
		for _, r := range doc.Regions {
			edges = append(edges, r.EdgeAddress)
		}
		return edges, nil
	}
	return nil, fmt.Errorf("region %s has no ConfigMap flux-system/sovereign-network-registry", region.ID)
}

// firstOpenEdge is the first of edges whose port 443 accepts a connection,
// or "" when none does.
func firstOpenEdge(ctx context.Context, edges []string) string {
	for _, edge := range edges {
		dctx, cancel := context.WithTimeout(ctx, entryPortTimeout)
		conn, err := entryPortDial(dctx, "tcp", net.JoinHostPort(edge, "443"))
		cancel()
		if err == nil {
			_ = conn.Close()
			return edge
		}
	}
	return ""
}
