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
// exist means that no name is claimed, as on a Sovereign of one region; a list
// of items that is missing, cut short or empty without saying so is unknown.
//
// Every record set of an Organization carries the mark of its owner: a comment
// with the content dnsitems.OwnerMark and the Organization's name as account,
// the field `comments` of a record set in the API of the PowerDNS. The step and
// the hook of the engine write it with the records, and a record set is deleted
// only when its mark names this Organization (zoneSet.deletable).
package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/openova-io/openova/core/controllers/pkg/dnsitems"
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
	records, counted, err := dnsitems.Parse(raw)
	if err == nil && len(records) == 0 && !counted {
		// Written before the count existed; the next pass of the application
		// controller adds it.
		err = errors.New("geoFailover.records is empty and geoFailover.count does not say so")
	}
	if err != nil {
		return nil, false, fmt.Errorf("the DNS items %s/%s are not readable: %w", dnsItemsNamespace, dnsItemsName, err)
	}
	claimed := map[string]bool{}
	for i, rec := range records {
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

// ownerMark is the comment of every record set written for the Organization org.
func ownerMark(org string) []poolDNSComment {
	return []poolDNSComment{{Content: dnsitems.OwnerMark, Account: org}}
}

// zoneSet is a record set that stands in the zone.
type zoneSet struct {
	poolDNSRRSet
	owner string // the Organization its mark names, "" without a mark
}

// failover says whether the set is in the form the engine's hook writes.
func (s zoneSet) failover() bool {
	if s.Type != "LUA" {
		return false
	}
	for _, rec := range s.Records {
		if strings.Contains(rec.Content, failoverRecordForm) {
			return true
		}
	}
	return false
}

// deletable says whether the set is org's to delete: its mark names org, or it
// has no mark and equals want, what the step would write (a record of a
// controller before the mark existed). Nil want: only the mark counts.
func (s zoneSet) deletable(org string, want *poolDNSRRSet) bool {
	if s.owner != "" || want == nil {
		return s.owner == org && org != ""
	}
	return s.TTL == want.TTL && len(want.Records) > 0 && slices.Equal(s.Records, want.Records)
}

// label names the set and its owner for a person.
func (s zoneSet) label() string {
	of := "no owner's mark"
	if s.owner != "" {
		of = "of Organization " + s.owner
	}
	return fmt.Sprintf("%s %s (%s)", s.Name, s.Type, of)
}

// zoneSets are the A and LUA record sets below the domain of an Organization,
// by zoneKey.
type zoneSets map[string]zoneSet

func zoneKey(kind, name string) string { return kind + " " + canonicalName(name) }

// failoverAt says whether a record in the form of the engine's stands at name.
func (z zoneSets) failoverAt(name string) bool { return z[zoneKey("LUA", name)].failover() }

// readZoneSets reads the A and LUA record sets of the zone below subtree.
func (r *Reconciler) readZoneSets(ctx context.Context, local localOrgDNSTarget, zone, subtree string) (zoneSets, error) {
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
	out := zoneSets{}
	for _, set := range held.RRSets {
		if set.Type != "LUA" && set.Type != "A" || !strings.HasSuffix(canonicalName(set.Name), below) {
			continue
		}
		s := zoneSet{poolDNSRRSet: set}
		for _, c := range set.Comments {
			if c.Content == dnsitems.OwnerMark {
				s.owner = c.Account
			}
		}
		out[zoneKey(set.Type, set.Name)] = s
	}
	return out, nil
}

// besideTheEngine turns the A-records of the step into the ones it may write
// beside the engine:
//
//   - a claimed name is left alone; the Organization's own A-record that still
//     stands beside the engine's record is deleted, as one name must not answer
//     from both;
//   - the engine's record of a name no item claims any more is deleted in the
//     same request that writes the Organization's own record again. The names
//     the step does not write itself are then answered by its wildcard.
//
// Only a record set that is this Organization's to delete is deleted. Any other
// one stays, no A-record is written beside it, and left names it.
func besideTheEngine(org string, rrsets []poolDNSRRSet, claimed map[string]bool, held zoneSets) (out []poolDNSRRSet, left []string) {
	kept := map[string]bool{}
	for _, set := range held {
		name := canonicalName(set.Name)
		switch {
		case !set.failover() || claimed[name]:
		case set.deletable(org, nil):
			out = append(out, poolDNSRRSet{Name: name, Type: "LUA", ChangeType: "DELETE"})
		default:
			kept[name] = true
			if set.owner == "" {
				left = append(left, set.label())
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	for _, set := range rrsets {
		name := canonicalName(set.Name)
		standing, stands := held[zoneKey("A", name)]
		switch {
		case kept[name]:
			if other := held[zoneKey("LUA", name)]; other.owner != "" {
				left = append(left, other.label())
			}
		case !claimed[name]:
			out = append(out, set)
		case !held.failoverAt(name) || !stands:
		case standing.deletable(org, &set):
			out = append(out, poolDNSRRSet{Name: set.Name, Type: "A", TTL: set.TTL, ChangeType: "DELETE"})
		default:
			left = append(left, standing.label())
		}
	}
	sort.Strings(left)
	return out, left
}

// ownSets are the deletes of the record sets that are this Organization's: the
// engine's below its domain, and those of rrsets, the A-records of the step.
// left names the ones that stand there and are not.
func ownSets(org string, rrsets []poolDNSRRSet, held zoneSets) (out []poolDNSRRSet, left []string) {
	out, left = besideTheEngine(org, nil, nil, held)
	for _, set := range rrsets {
		standing, stands := held[zoneKey("A", set.Name)]
		switch {
		case !stands:
		case standing.deletable(org, &set):
			out = append(out, poolDNSRRSet{Name: set.Name, Type: "A", TTL: set.TTL, ChangeType: "DELETE"})
		default:
			left = append(left, standing.label())
		}
	}
	return out, left
}

// leftStanding is the sentence of the record sets a pass did not touch, "" for
// none.
func leftStanding(left []string) string {
	if len(left) == 0 {
		return ""
	}
	return fmt.Sprintf("; %d record sets without this Organization's mark stand below its domain and are left as they are, delete them by hand when nobody needs them: %s", len(left), strings.Join(left, ", "))
}

// releaseFailoverNames removes the engine's records of an Organization that has
// no names of its own: the ones below `<label>.<Sovereign>`, the domain the
// endpoints of its Applications have then. A pass removes those whose item
// went; all removes every one, for the end of the Organization. It writes no
// address: the names are then answered by the wildcard of the Sovereign.
//
// It returns whether it removed a record, the sentence of the records it left
// (leftStanding) and, with an error, the reason of DNSReady. A PowerDNS without
// the zone holds nothing to remove.
func (r *Reconciler) releaseFailoverNames(ctx context.Context, orgName string, o orgdns.Org, all bool) (removed bool, left, reason string, err error) {
	local := localOrgDNS()
	label := orgdns.Label(o)
	zone := strings.Trim(strings.ToLower(strings.TrimSpace(o.SovereignRef)), ".")
	if !local.on || label == "" || !strings.Contains(zone, ".") {
		return false, "", "", nil
	}
	claimed, hasItems, err := r.claimedNames(ctx)
	if err != nil {
		return false, "", dnsReasonItemsUnknown, err
	}
	if !hasItems {
		return false, "", "", nil
	}
	if local.key == "" {
		return false, "", dnsReasonKeyNotReadable, local.missing(orgName)
	}
	held, err := r.readZoneSets(ctx, local, zone, label+"."+zone)
	if errors.Is(err, errZoneNotServed) {
		return false, "", "", nil
	}
	if err != nil {
		return false, "", dnsReasonPowerDNSError, fmt.Errorf("read zone %q for %q: %w", zone, label, err)
	}
	if all {
		claimed = nil
	}
	stale, others := besideTheEngine(orgName, nil, claimed, held)
	left = leftStanding(others)
	if len(stale) == 0 {
		return false, left, "", nil
	}
	if err := r.patchPoolZone(ctx, local.url, local.key, zone, stale); err != nil {
		return false, "", dnsReasonPowerDNSError, fmt.Errorf("delete the failover records of %q in zone %q: %w", label, zone, err)
	}
	r.Log.Info("tenant-dns: removed the DNS engine's records of an Organization without names of its own",
		"organization", orgName, "zone", zone, "records", len(stale))
	return true, left, "", nil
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
