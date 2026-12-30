// One writer per name (CTL-824, ADR-0027 R9): the name of an Application
// placed in more than one region belongs to the DNS engine (bp-powerdns), which
// writes it as a record that follows the Application's Primary. The
// application controller claims such a name with a DNS item in Git, and Flux
// applies the items to every region as one ConfigMap. This file reads that
// ConfigMap, so the DNS step of the Organization (tenant_dns.go) leaves a
// claimed name alone and takes it back when its item goes.
//
// That no item claims a name does not say that its record may go: the list may
// have been made anew. A failover record is deleted only when the list names it
// as released (dnsitems.List), by an Organization whose mark it carries.
//
// A read that fails is never "no item": the step writes nothing, what the
// PowerDNS holds stays, and the pass is retried. Only a ConfigMap that does
// exist means that no name is claimed, as on a Sovereign of one region; a list
// of items that is missing, cut short or empty without saying so is unknown.
//
// Every record set of an Organization carries the mark of its owner: a comment
// with the content dnsitems.OwnerMark and dnsitems.Mark of its name as account,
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

// itemNames is what the DNS items say about names, each with one trailing dot
// and in lower case. The zero value says nothing: no name is claimed and none
// was released.
type itemNames struct {
	exist    bool              // the Sovereign has a list of items
	claimed  map[string]string // name -> the Organization's mark in its item, "" in an item without one
	released map[string]bool
}

// claimedBy says whether an item of the Organization with this mark holds name.
func (n itemNames) claimedBy(mark, name string) bool {
	of, ok := n.claimed[canonicalName(name)]
	return ok && (of == "" || of == mark)
}

// dnsItemNames reads the DNS items.
func (r *Reconciler) dnsItemNames(ctx context.Context) (itemNames, error) {
	if r.DNSItemsReader == nil {
		return itemNames{}, nil
	}
	var cm corev1.ConfigMap
	err := r.DNSItemsReader.Get(ctx, client.ObjectKey{Namespace: dnsItemsNamespace, Name: dnsItemsName}, &cm)
	if apierrors.IsNotFound(err) {
		return itemNames{}, nil
	}
	if err != nil {
		return itemNames{}, fmt.Errorf("read the DNS items %s/%s: %w", dnsItemsNamespace, dnsItemsName, err)
	}
	raw, ok := cm.Data[dnsItemsKey]
	if !ok {
		return itemNames{}, fmt.Errorf("the DNS items %s/%s have no key %s", dnsItemsNamespace, dnsItemsName, dnsItemsKey)
	}
	list, err := dnsitems.Parse(raw)
	if err == nil && len(list.Items) == 0 && !list.Counted {
		// Written before the count existed; the next pass of the application
		// controller adds it.
		err = errors.New("geoFailover.records is empty and geoFailover.count does not say so")
	}
	if err != nil {
		return itemNames{}, fmt.Errorf("the DNS items %s/%s are not readable: %w", dnsItemsNamespace, dnsItemsName, err)
	}
	out := itemNames{exist: true, claimed: map[string]string{}, released: map[string]bool{}}
	for _, it := range list.Items {
		out.claimed[canonicalName(it.Hostname)] = it.Organization
	}
	for _, host := range list.Released {
		if _, claimed := out.claimed[canonicalName(host)]; !claimed {
			out.released[canonicalName(host)] = true
		}
	}
	return out, nil
}

func canonicalName(name string) string {
	return strings.ToLower(poolZoneCanonical(strings.TrimSpace(name)))
}

// ownerMark is the comment of every record set written for the Organization
// with this mark.
func ownerMark(mark string) []poolDNSComment {
	return []poolDNSComment{{Content: dnsitems.OwnerMark, Account: mark}}
}

// zoneSet is a record set that stands in the zone.
type zoneSet struct {
	poolDNSRRSet
	owner string // the mark of its Organization, "" without one; two different marks are nobody's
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

// deletable says whether the set may be deleted by the Organization with this
// mark: it carries the mark, or it has none and equals want, what the step would
// write (a record of a controller before the mark existed). Nil want: only the
// mark counts.
func (s zoneSet) deletable(mark string, want *poolDNSRRSet) bool {
	if s.owner != "" || want == nil {
		return s.owner == mark && mark != ""
	}
	return s.TTL == want.TTL && len(want.Records) > 0 && slices.Equal(s.Records, want.Records)
}

// label names the set and its owner for a person who looks at the Organization
// with this mark.
func (s zoneSet) label(mark string) string {
	of := "of Organization " + s.owner
	switch s.owner {
	case "":
		of = "no owner's mark"
	case mark:
		of = "this Organization's, its item was not released"
	}
	return fmt.Sprintf("%s %s (%s)", s.Name, s.Type, of)
}

// zoneSets are the A and LUA record sets below the domain of an Organization,
// by zoneKey.
type zoneSets map[string]zoneSet

func zoneKey(kind, name string) string { return kind + " " + canonicalName(name) }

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
	if held.RRSets == nil {
		return nil, errors.New("powerdns GET: the answer holds no list of record sets")
	}
	below := "." + canonicalName(subtree)
	out := zoneSets{}
	for _, set := range held.RRSets {
		if set.Type != "LUA" && set.Type != "A" || !strings.HasSuffix(canonicalName(set.Name), below) {
			continue
		}
		s := zoneSet{poolDNSRRSet: set}
		for _, c := range set.Comments {
			switch {
			case c.Content != dnsitems.OwnerMark || c.Account == s.owner:
			case s.owner == "":
				s.owner = c.Account
			default:
				s.owner += " and " + c.Account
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
//   - the engine's record of a name the items name as released is deleted in the
//     same request that writes the Organization's own record again. The names
//     the step does not write itself are then answered by its wildcard.
//
// Only a record set that is this Organization's to delete is deleted, and none
// with the mark of another one is written over (heldNames). Any other one stays,
// no A-record is written beside it, and left names it. shared: another
// Organization has the same domain, so only a mark says whose a set is.
func besideTheEngine(mark string, rrsets []poolDNSRRSet, items itemNames, held zoneSets, shared bool) (out []poolDNSRRSet, left []string) {
	kept := map[string]bool{}
	for _, set := range held {
		name := canonicalName(set.Name)
		switch {
		case !set.failover() || items.claimedBy(mark, name):
		case items.released[name] && set.deletable(mark, nil):
			out = append(out, poolDNSRRSet{Name: name, Type: "LUA", ChangeType: "DELETE"})
		default:
			kept[name] = true
			if set.owner == "" || set.owner == mark {
				left = append(left, set.label(mark))
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	for i := range rrsets {
		set := &rrsets[i]
		standing, stands := held[zoneKey("A", set.Name)]
		foreign := stands && standing.owner != "" && standing.owner != mark
		want := set
		if shared {
			want = nil
		}
		switch {
		case kept[canonicalName(set.Name)] || foreign:
		case !items.claimedBy(mark, set.Name):
			out = append(out, *set)
		case !held[zoneKey("LUA", set.Name)].failover() || !stands:
		case standing.deletable(mark, want):
			out = append(out, poolDNSRRSet{Name: set.Name, Type: "A", TTL: set.TTL, ChangeType: "DELETE"})
		default:
			left = append(left, standing.label(mark))
		}
	}
	sort.Strings(left)
	return out, left
}

// ownSets are the deletes of the record sets that are this Organization's: the
// engine's below its domain, claimed or not, and those of rrsets, the A-records
// of the step. left names the ones that stand there and are not.
func ownSets(mark string, rrsets []poolDNSRRSet, held zoneSets, shared bool) (out []poolDNSRRSet, left []string) {
	out, left = engineSets(mark, held)
	for i := range rrsets {
		standing, stands := held[zoneKey("A", rrsets[i].Name)]
		want := &rrsets[i]
		if shared {
			want = nil
		}
		switch {
		case !stands:
		case standing.deletable(mark, want):
			out = append(out, poolDNSRRSet{Name: rrsets[i].Name, Type: "A", TTL: rrsets[i].TTL, ChangeType: "DELETE"})
		default:
			left = append(left, standing.label(mark))
		}
	}
	return out, left
}

// engineSets are the deletes of every failover record with this mark, for the
// end of the Organization; left names the ones without any mark.
func engineSets(mark string, held zoneSets) (out []poolDNSRRSet, left []string) {
	all := itemNames{released: map[string]bool{}}
	for _, set := range held {
		all.released[canonicalName(set.Name)] = true
	}
	return besideTheEngine(mark, nil, all, held, false)
}

// leftStanding is the sentence of the record sets a pass did not touch, "" for
// none.
func leftStanding(left []string) string {
	if len(left) == 0 {
		return ""
	}
	return fmt.Sprintf("; %d record sets stand below its domain that are not known to be this Organization's to delete, they are left as they are, delete them by hand when nobody needs them: %s", len(left), strings.Join(left, ", "))
}

// releaseFailoverNames removes the engine's records of an Organization that has
// no names of its own: the ones below `<label>.<Sovereign>`, the domain the
// endpoints of its Applications have then. A pass removes those whose item
// was released; all removes every one, for the end of the Organization. It writes no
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
	items, err := r.dnsItemNames(ctx)
	if err != nil {
		return false, "", dnsReasonItemsUnknown, err
	}
	if !items.exist {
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
	mark := dnsitems.Mark(orgName)
	stale, others := besideTheEngine(mark, nil, items, held, false)
	if all {
		stale, others = engineSets(mark, held)
	}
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
