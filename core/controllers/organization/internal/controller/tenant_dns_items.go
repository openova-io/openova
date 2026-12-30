// One writer per name (CTL-824, ADR-0027 R9): the name of an Application
// placed in more than one region belongs to the DNS engine (bp-powerdns), which
// writes it as a record that follows the Application's Primary. The
// application controller claims such a name with a DNS item in Git, and Flux
// applies the items to every region as one ConfigMap. This file reads that
// ConfigMap, so the DNS step of the Organization (tenant_dns.go) leaves a
// claimed name alone and takes it back when its item goes.
//
// A read that fails is never "no item": the step writes nothing, what the
// PowerDNS holds stays, and the pass is retried. Only a ConfigMap that does
// not exist means that no name is claimed, as on a Sovereign of one region.
package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/orgdns"
)

// The ConfigMap of the DNS items, written by the application controller
// (core/controllers/application, dns_items.go) and read by kit slot 11 as Helm
// values of bp-powerdns.
const (
	dnsItemsNamespace = "flux-system"
	dnsItemsName      = "powerdns-dns-items"
	dnsItemsKey       = "values.yaml"
)

// failoverRecordForm is how every record of the engine's hook starts
// (platform/powerdns/chart/templates/zone-bootstrap-job.yaml).
const failoverRecordForm = "ifportup("

// claimedNames returns the names DNS items hold, each with one trailing dot
// and in lower case, and whether the Sovereign has DNS items at all.
func (r *Reconciler) claimedNames(ctx context.Context) (map[string]bool, bool, error) {
	if r.DNSItemsReader == nil {
		return nil, false, nil
	}
	var cm corev1.ConfigMap
	err := r.DNSItemsReader.Get(ctx, client.ObjectKey{Namespace: dnsItemsNamespace, Name: dnsItemsName}, &cm)
	if apierrors.IsNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read the DNS items %s/%s: %w", dnsItemsNamespace, dnsItemsName, err)
	}
	raw, ok := cm.Data[dnsItemsKey]
	if !ok {
		return nil, false, fmt.Errorf("the DNS items %s/%s have no key %s", dnsItemsNamespace, dnsItemsName, dnsItemsKey)
	}
	var values struct {
		GeoFailover struct {
			Records []struct {
				Hostname string `json:"hostname"`
			} `json:"records"`
		} `json:"geoFailover"`
	}
	if err := yaml.Unmarshal([]byte(raw), &values); err != nil {
		return nil, false, fmt.Errorf("the DNS items %s/%s are not readable: %w", dnsItemsNamespace, dnsItemsName, err)
	}
	claimed := map[string]bool{}
	for i, rec := range values.GeoFailover.Records {
		if strings.TrimSpace(rec.Hostname) == "" {
			return nil, false, fmt.Errorf("the DNS items %s/%s: record %d names no host", dnsItemsNamespace, dnsItemsName, i)
		}
		claimed[canonicalName(rec.Hostname)] = true
	}
	return claimed, true, nil
}

func canonicalName(name string) string {
	return strings.ToLower(poolZoneCanonical(strings.TrimSpace(name)))
}

// failoverNames returns the names below subtree whose standing record in the
// zone is one the engine's hook wrote.
func (r *Reconciler) failoverNames(ctx context.Context, local localOrgDNSTarget, zone, subtree string) (map[string]bool, error) {
	url := fmt.Sprintf("%s/api/v1/servers/localhost/zones/%s", strings.TrimRight(local.url, "/"), poolZoneCanonical(zone))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-API-Key", local.key)
	doer := r.PoolPowerDNSHTTPClient
	if doer == nil {
		doer = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := doer.Do(req)
	if err != nil {
		return nil, fmt.Errorf("powerdns GET: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		err := fmt.Errorf("powerdns GET HTTP %d: %s", resp.StatusCode, string(body))
		if resp.StatusCode == http.StatusNotFound {
			err = fmt.Errorf("%w: %w", errZoneNotServed, err)
		}
		return nil, err
	}
	var held struct {
		RRSets []poolDNSRRSet `json:"rrsets"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&held); err != nil {
		return nil, fmt.Errorf("powerdns GET: decode the zone: %w", err)
	}
	below := "." + canonicalName(subtree)
	out := map[string]bool{}
	for _, set := range held.RRSets {
		name := canonicalName(set.Name)
		if set.Type != "LUA" || !strings.HasSuffix(name, below) {
			continue
		}
		for _, rec := range set.Records {
			if strings.Contains(rec.Content, failoverRecordForm) {
				out[name] = true
			}
		}
	}
	return out, nil
}

// withoutClaimedNames turns the A-records of the step into the ones it may
// write beside the engine:
//
//   - a claimed name is left alone; an A-record that still stands beside the
//     engine's record is deleted, as one name must not answer from both;
//   - the engine's record of a name no item claims any more is deleted in the
//     same request that writes the Organization's own record again. The names
//     the step does not write itself are then answered by its wildcard.
//
// standing is what failoverNames read.
func withoutClaimedNames(rrsets []poolDNSRRSet, claimed, standing map[string]bool) []poolDNSRRSet {
	out := make([]poolDNSRRSet, 0, len(rrsets)+len(standing))
	stale := make([]string, 0, len(standing))
	for name := range standing {
		if !claimed[name] {
			stale = append(stale, name)
		}
	}
	sort.Strings(stale)
	for _, name := range stale {
		out = append(out, poolDNSRRSet{Name: name, Type: "LUA", ChangeType: "DELETE"})
	}
	for _, set := range rrsets {
		name := canonicalName(set.Name)
		switch {
		case !claimed[name]:
			out = append(out, set)
		case standing[name]:
			out = append(out, poolDNSRRSet{Name: set.Name, Type: "A", TTL: set.TTL, ChangeType: "DELETE"})
		}
	}
	return out
}

// releaseFailoverNames removes the engine's records of an Organization that has
// no names of its own: the ones below `<label>.<Sovereign>`, the domain the
// endpoints of its Applications have then. A pass removes those whose item
// went; all removes every one, for the end of the Organization. It writes no
// address: the names are then answered by the wildcard of the Sovereign.
//
// It returns whether it removed a record and, with an error, the reason of
// DNSReady. A PowerDNS without the zone holds nothing to remove.
func (r *Reconciler) releaseFailoverNames(ctx context.Context, orgName string, o orgdns.Org, all bool) (bool, string, error) {
	local := localOrgDNS()
	label := orgdns.Label(o)
	zone := strings.Trim(strings.ToLower(strings.TrimSpace(o.SovereignRef)), ".")
	if !local.on || label == "" || !strings.Contains(zone, ".") {
		return false, "", nil
	}
	claimed, hasItems, err := r.claimedNames(ctx)
	if err != nil {
		return false, dnsReasonItemsUnknown, err
	}
	if !hasItems {
		return false, "", nil
	}
	if local.key == "" {
		return false, dnsReasonKeyNotReadable, local.missing(orgName)
	}
	standing, err := r.failoverNames(ctx, local, zone, label+"."+zone)
	if errors.Is(err, errZoneNotServed) {
		return false, "", nil
	}
	if err != nil {
		return false, dnsReasonPowerDNSError, fmt.Errorf("read zone %q for %q: %w", zone, label, err)
	}
	if all {
		claimed = nil
	}
	stale := withoutClaimedNames(nil, claimed, standing)
	if len(stale) == 0 {
		return false, "", nil
	}
	if err := r.patchPoolZone(ctx, local.url, local.key, zone, stale); err != nil {
		return false, dnsReasonPowerDNSError, fmt.Errorf("delete the failover records of %q in zone %q: %w", label, zone, err)
	}
	r.Log.Info("tenant-dns: removed the DNS engine's records of an Organization without names of its own",
		"organization", orgName, "zone", zone, "records", len(stale))
	return true, "", nil
}

// watchDNSItems enqueues every Organization when the DNS items change: an
// Organization that is Ready is not reconciled again by itself, and a name
// whose item went must return to the Organization's own address.
func (r *Reconciler) watchDNSItems(mgr manager.Manager, b *builder.Builder) (*builder.Builder, error) {
	if r.DNSItemsReader == nil || !localOrgDNS().on {
		return b, nil
	}
	inf, err := newConfigMapInformer(mgr.GetConfig(), dnsItemsNamespace, dnsItemsName)
	if err != nil {
		return nil, err
	}
	events := newOfferEvents()
	if _, err := inf.AddEventHandler(events.handler()); err != nil {
		return nil, fmt.Errorf("watch the DNS items: %w", err)
	}
	run := manager.RunnableFunc(func(ctx context.Context) error {
		inf.Run(ctx.Done())
		return nil
	})
	if err := mgr.Add(run); err != nil {
		return nil, fmt.Errorf("run the informer of the DNS items: %w", err)
	}
	retry := func() { time.AfterFunc(offerListRetry, events.notify) }
	return b.WatchesRawSource(r.offerSource(events.ch, retry)), nil
}
