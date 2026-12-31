// tenant_dns.go — per-Organization pool-DNS A-record reconciler (issue #4236).
//
// THE GAP this file closes (the #4179 final layer):
//
// A fresh marketplace signup walks the funnel
//   marketplace → tenant-service POST /api/tenant/orgs → tenant.created event
//   → provisioning-service createOrganizationCR → Organization CR (orgs.openova.io/v1)
// and the org-controller reconciles that CR into the vCluster + Keycloak group
// + Gitea org + per-pool console TLS (tenant_console_tls.go) + per-Org console
// HTTPRoute (tenant_route.go). All of that landed. But NOTHING on the funnel
// path ever wrote the central-PowerDNS A-record for the customer's console host
// `console.<slug>.<parentDomain>`, so the (correct, #4184-derived) redirect host
// stayed DNS_PROBE_FINISHED_NXDOMAIN — the customer never reached their console.
//
// #4222 wired a pool-DNS writer (DefaultOrganizationDNSProvisioner.PoolWriter)
// but ONLY into the catalyst-api BSS pipeline (organization_provisioning.go),
// a door the marketplace funnel never runs. The org-controller, by contrast,
// reconciles EVERY Organization CR regardless of which door minted it (BSS funnel
// via org_tenant_org_cr.go OR marketplace funnel via provisioning-service), so
// writing the A-record HERE covers both doors with one change — the single
// source of truth the #4236 ticket calls the "reconciler-correct home".
//
// WHAT IT WRITES (mirrors the catalyst-api PoolWriter shape #4218/#4222 exactly):
//   - `console.<slug>.<parentDomain>` A → console-ELB IP  (the customer's console)
//   - `*.<slug>.<parentDomain>`       A → console-ELB IP  (so every per-Org host
//     under the subtree — agenity.<slug>.<parent>, etc — resolves and is not
//     shadowed by a stale apex `*.<parentDomain>` wildcard from a prior env,
//     the #4075 failure mode)
//   - `wordpress`, `openclaw`, `mail` and `keycloak` `.<slug>.<parentDomain>`
//     A → console-ELB IP, the Application hosts the console pipeline of
//     catalyst-api wrote until CTL-202 made this file their one writer
// All as PATCH changetype=REPLACE — an unconditional idempotent upsert, so a
// re-reconcile is a no-op and a stale same-name record is overwritten.
//
// TARGET ZONE + AUTH, THE ONE SWITCH (SOV-330): where the parent decided that
// the Organization names are local (kit key ORG_DNS=local, rendered as
// CATALYST_ORG_DNS), every name goes into the zone of the Sovereign's OWN
// PowerDNS that holds it (localOrgDNS), with that PowerDNS's own key, mounted
// by file. The Sovereign holds no key to the parent's PowerDNS (SOV-311): where
// the names are not local, the step refuses (PowerDNSNotConfigured) and writes
// nothing.
//
// TARGET IP: the console host must resolve to the dedicated console-ELB EIP
// (#4053 blast-radius isolation), NOT the shared/primary LB.
// That value lives only in the catalyst-api deployment record (tofu output
// console_load_balancer_ip), so it is threaded to the controller via env
// (CATALYST_TENANT_CONSOLE_LB_IPV4, sourced from the sovereign-fqdn ConfigMap
// `consoleLBIP` key the chart now renders from global.sovereignConsoleLBIP).
// When that env is empty the reconciler falls back to the primary LB env
// (CATALYST_OTECH_INGRESS_IPV4) so a single-LB / pre-#4053 Sovereign still
// writes a resolving record. With NEITHER configured the step is a logged no-op
// (the apex wildcard handles legacy single-domain Sovereigns) — never a hard
// failure that would wedge the Org reconcile.
//
// FAILURE MODE: best-effort + transient. A PowerDNS hiccup is logged and the
// caller requeues (the cert/route/vCluster steps already converged); it never
// fails the whole Org reconcile. Per docs/INVIOLABLE-PRINCIPLES.md #4 every
// operationally-meaningful value (console IP) flows through the Reconciler's
// env-configured fields — no hardcoded IP.

package controller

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

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	"github.com/openova-io/openova/core/controllers/pkg/dnsitems"
	"github.com/openova-io/openova/core/controllers/pkg/orgdns"
)

// poolDNSTTL is the TTL stamped on the per-Org pool A-records. 300s matches the
// catalyst-api PoolWriter (organization_dns.go) so a re-prov of the same slug
// re-resolves quickly.
const poolDNSTTL = 300

// poolDNSRRSet / poolDNSRecord are the PowerDNS REST API shapes the reconciler
// PATCHes. Kept narrow on purpose — the controller only ever REPLACEs the two
// per-Org rrsets, never lists/creates/deletes whole zones (the zone already
// exists on the Sovereign's own PowerDNS). Mirrors catalyst-api's pdnsRRSet/pdnsRecord.
type poolDNSRRSet struct {
	Name       string          `json:"name"`
	Type       string          `json:"type"`
	TTL        int             `json:"ttl"`
	ChangeType string          `json:"changetype"`
	Records    []poolDNSRecord `json:"records"`
	// Comments carry the mark of the owner (ownerMark). A REPLACE with comments
	// replaces them too, a DELETE removes them with the records.
	Comments []poolDNSComment `json:"comments,omitempty"`
}

type poolDNSComment struct {
	Content string `json:"content"`
	Account string `json:"account"`
}

type poolDNSRecord struct {
	Content  string `json:"content"`
	Disabled bool   `json:"disabled"`
}

// The DNS step (CTL-202). The organization-controller is the one writer of an
// Organization's names: the console pipeline of catalyst-api wrote the same
// records until CTL-202 and writes none now. Reconcile runs the step once per
// pass (dnsStep) and every status it writes carries the step's outcome as the
// condition DNSReady, in one of three states:
//
//   - True, RecordsWritten: every name was written, the message names the zone;
//   - False, refused, with the reason: PowerDNSNotConfigured (the names are
//     not local, and this Sovereign holds no key to the parent's PowerDNS),
//     KeyNotReadable (the key of its own PowerDNS is not readable yet), NoConsoleAddress,
//     ZoneNotServed (that PowerDNS does not hold the zone: the pool domain was
//     not given to it), DNSItemsUnknown (which names the DNS engine writes is
//     not readable, tenant_dns_items.go), LabelNotAllowed (the label of the
//     Organization holds a dot), NameHeldByAnotherOrganization (one of its names
//     is another Organization's, tenant_dns_holder.go),
//     NameHeldByAFailoverRecord (a failover record stands at one of its names
//     that no DNS item of its own claims or released), OrganizationsUnknown
//     (whether another one has the same names is not readable) or PowerDNSError;
//   - Unknown, NotAttempted: the Organization has no names of its own, or the
//     pass stopped before the step. Never True from a step that did not write.
const (
	dnsReadyType            = "DNSReady"
	dnsReasonWritten        = "RecordsWritten"
	dnsReasonNotAttempted   = "NotAttempted"
	dnsReasonNotConfigured  = "PowerDNSNotConfigured"
	dnsReasonKeyNotReadable = "KeyNotReadable"
	dnsReasonNoAddress      = "NoConsoleAddress"
	dnsReasonZoneNotServed  = "ZoneNotServed"
	dnsReasonPowerDNSError  = "PowerDNSError"
	dnsReasonItemsUnknown   = "DNSItemsUnknown"
	dnsReasonLabel          = "LabelNotAllowed"
	dnsReasonNameHeld       = "NameHeldByAnotherOrganization"
	dnsReasonFailoverHeld   = "NameHeldByAFailoverRecord"
	dnsReasonOrgsUnknown    = "OrganizationsUnknown"
)

// dottedLabel says why an Organization whose label holds a dot has no names:
// they would lie below the domain of another Organization. "" for any other.
func dottedLabel(o orgdns.Org) string {
	if label := orgdns.Label(o); strings.Contains(label, ".") {
		return fmt.Sprintf("the label %q holds a dot; the label of an Organization's names (spec.tenantPublic.subdomain, or spec.slug) is one DNS label", label)
	}
	return ""
}

// orgNamesStayInParentZone is what the refusal and the teardown say of names
// that are not local (SOV-311): a controller before SOV-311 wrote them into
// the parent's zone with the parent's key, which this Sovereign no longer holds.
const orgNamesStayInParentZone = "names an older controller wrote into the parent's zone stay there and are the parent's to remove"

// errZoneNotServed marks a PATCH the PowerDNS answered 404: it holds no such zone.
var errZoneNotServed = errors.New("the PowerDNS holds no such zone")

func dnsCondition(status, reason, message string) orgapi.Condition {
	return orgapi.Condition{Type: dnsReadyType, Status: status, Reason: reason, Message: message,
		LastTransitionTime: metav1.NewTime(time.Now())}
}

// dnsNotReached is DNSReady on a status written before the DNS step ran.
func dnsNotReached() orgapi.Condition {
	return dnsCondition("Unknown", dnsReasonNotAttempted, "the reconcile stopped before the DNS step")
}

// dnsStep is the DNS step of Reconcile: it writes the Organization's names and
// returns the condition DNSReady and whether the pass must be retried.
func (r *Reconciler) dnsStep(ctx context.Context, org *orgapi.Organization) (orgapi.Condition, bool) {
	cond, err := r.tenantDNS(ctx, org)
	if err != nil {
		r.Log.Error(err, "tenant pool-DNS reconcile (transient — requeue)", "organization", org.Name)
	}
	return cond, err != nil
}

// reconcileTenantDNS runs the write of the DNS step and returns whether it
// wrote the names, and the error that asks for a retry.
func (r *Reconciler) reconcileTenantDNS(ctx context.Context, org *orgapi.Organization) (bool, error) {
	cond, err := r.tenantDNS(ctx, org)
	return cond.Status == "True", err
}

// tenantDNS writes (or upserts) the per-Org A-records of orgdns.RecordSetNames
// (`console.<slug>.<parentDomain>`, `*.<slug>.<parentDomain>` and the four
// Application hosts) into the PowerDNS the one switch names, so the customer's
// funnel-derived console host resolves to the console-ELB EIP, and returns the
// condition DNSReady that says what it did. A refusal that a retry can cure
// (a key not readable yet, a PowerDNS error) also returns an error; one that
// only a change of configuration cures returns none.
//
// An Organization without a parent domain has no names to write. The records
// the DNS engine wrote below its label in the zone of the Sovereign still go
// with their items (releaseFailoverNames).
//
// Idempotent: PowerDNS PATCH changetype=REPLACE rewrites the rrset on every
// call, so a steady-state re-reconcile produces an identical record (no churn,
// no error on an existing rrset — the #4236 idempotency requirement).
func (r *Reconciler) tenantDNS(ctx context.Context, org *orgapi.Organization) (orgapi.Condition, error) {
	o := tenantDNSOrg(org)
	parentDomain, _ := orgdns.Parent(o)
	names := orgdns.RecordSetNames(o)
	if refused := dottedLabel(o); refused != "" {
		return dnsCondition("False", dnsReasonLabel, refused+": nothing is written"), nil
	}
	if parentDomain == "" || len(names) == 0 {
		// Feature disabled — Org has no pool-parent public hostname. The
		// Sovereign-wide `*.<sovFQDN>` apex wildcard covers single-domain Orgs.
		_, left, reason, err := r.releaseFailoverNames(ctx, org.Name, o, false)
		if err != nil {
			return dnsCondition("False", reason, err.Error()), err
		}
		return dnsCondition("Unknown", dnsReasonNotAttempted,
			"the Organization has no host names of its own (no spec.tenantPublic.parentDomain): nothing to write"+left), nil
	}
	subdomain := orgdns.Label(o)

	// SOV-330: the names go into the zone of the Sovereign's own PowerDNS that
	// holds them. SOV-311: this Sovereign holds no key to the parent's
	// PowerDNS, so names that are not local have no writer here: refused with
	// the reason, not retried, as only a change of the parent's decision
	// (ORG_DNS=local) cures it. Names an older controller wrote into the
	// parent's zone stay there; they are the parent's to remove.
	local := localOrgDNS()
	if !local.on {
		r.Log.Info("tenant-dns: refused — the names are not local (CATALYST_ORG_DNS is not local); "+orgNamesStayInParentZone, "organization", org.Name)
		return dnsCondition("False", dnsReasonNotConfigured,
			"the names are not local (CATALYST_ORG_DNS is not local); this Sovereign holds no key to the parent's PowerDNS; "+orgNamesStayInParentZone), nil
	}
	if local.key == "" {
		err := local.missing(org.Name)
		return dnsCondition("False", dnsReasonKeyNotReadable, err.Error()), err
	}
	zone := orgdns.LocalZone(o)

	consoleIP := r.tenantConsoleLBIPv4()
	if consoleIP == "" {
		// No console-ELB IP available (CATALYST_TENANT_CONSOLE_LB_IPV4 +
		// CATALYST_OTECH_INGRESS_IPV4 both empty). Writing an A-record with no
		// content would 422; skip loud and retry on the next pass once the
		// chart/overlay stamps the IP. NOT a hard failure.
		r.Log.Info("tenant-dns: skipped — no console load balancer IPv4 configured (CATALYST_TENANT_CONSOLE_LB_IPV4 / CATALYST_OTECH_INGRESS_IPV4 both empty)",
			"organization", org.Name, "parent_domain", parentDomain)
		return dnsCondition("False", dnsReasonNoAddress,
			"no console address is configured (CATALYST_TENANT_CONSOLE_LB_IPV4 and CATALYST_OTECH_INGRESS_IPV4 are empty)"), nil
	}

	// Build the two per-Org rrsets. The `*` wildcard is REQUIRED, not a nicety
	// (see organization_dns.go #4075 rationale): without an explicit
	// `*.<subdomain>.<parentZone>` record, every per-Org host not in a fixed
	// prefix list falls through to any stale apex `*.<parentZone>` wildcard left
	// by a prior env and resolves to a DEAD IP. REPLACE shadows that apex
	// wildcard for this Org's entire subtree and pins it to THIS Sovereign's
	// current console-ELB IP.
	// The names come from core/controllers/pkg/orgdns, the function the wipe of
	// the parent's engine uses to release them.
	mark := dnsitems.Mark(org.Name)
	rrsets := ownRecordSets(mark, names, consoleIP)

	// A name a DNS item claims has the DNS engine as its one writer (CTL-824).
	items, err := r.dnsItemNames(ctx)
	if err != nil {
		return dnsCondition("False", dnsReasonItemsUnknown, err.Error()), err
	}
	others, older, err := r.sameDomain(ctx, org)
	if err != nil {
		return dnsCondition("False", dnsReasonOrgsUnknown, err.Error()), err
	}
	// The zone is read before every write: whose a standing record set is says
	// its mark alone (tenant_dns_holder.go).
	var left []string
	var heldAs, heldBy string
	held, err := r.readZoneSets(ctx, local, zone, subdomain+"."+parentDomain)
	if err == nil {
		foreign, unclaimed, own := heldNames(mark, names, items, held)
		if older != "" && !own {
			err := fmt.Errorf("the domain %s.%s is the one of Organization %s too, which is older: nothing is written for %s", subdomain, parentDomain, older, org.Name)
			if len(foreign) > 0 {
				err = fmt.Errorf("%w; standing: %s", err, strings.Join(foreign, ", "))
			}
			return dnsCondition("False", dnsReasonNameHeld, err.Error()), err
		}
		heldAs, heldBy = heldReason(foreign, unclaimed)
		rrsets, left = besideTheEngine(mark, rrsets, items, held, len(others) > 0)
	}
	if err == nil && len(rrsets) > 0 {
		err = r.patchPoolZone(ctx, local.url, local.key, zone, rrsets)
	}
	if err != nil {
		err = fmt.Errorf("patch pool zone %q for %q: %w", parentDomain, subdomain, err)
		reason := dnsReasonPowerDNSError
		if errors.Is(err, errZoneNotServed) {
			reason = dnsReasonZoneNotServed
		}
		return dnsCondition("False", reason, err.Error()), err
	}
	r.Log.Info("tenant-dns: wrote per-Org pool A-records",
		"organization", org.Name,
		"console_host", fmt.Sprintf("console.%s.%s", subdomain, parentDomain),
		"target", consoleIP,
		"zone", zone)
	own, follow := 0, 0
	for _, set := range rrsets {
		if set.ChangeType == "REPLACE" {
			own++
		}
	}
	for _, fqdn := range names {
		if items.claimedBy(mark, fqdn) {
			follow++
		}
	}
	message := fmt.Sprintf("%d names of %s.%s written into the zone %s of the Sovereign's own PowerDNS, pointing at %s",
		own, subdomain, parentDomain, poolZoneCanonical(zone), consoleIP)
	if follow > 0 {
		message += fmt.Sprintf("; %d names follow their Application's Primary and are written by the DNS engine", follow)
	}
	message += leftStanding(left)
	if heldAs != "" {
		err := errors.New(heldBy + "; " + message)
		return dnsCondition("False", heldAs, err.Error()), err
	}
	return dnsCondition("True", dnsReasonWritten, message), nil
}

// ownRecordSets are the A-records of the DNS step of the Organization with this
// mark.
func ownRecordSets(mark string, names []string, consoleIP string) []poolDNSRRSet {
	rrsets := make([]poolDNSRRSet, 0, len(names))
	for _, fqdn := range names {
		rrsets = append(rrsets, poolDNSRRSet{
			Name:       fqdn,
			Type:       "A",
			TTL:        poolDNSTTL,
			ChangeType: "REPLACE",
			Records:    []poolDNSRecord{{Content: consoleIP, Disabled: false}},
			Comments:   ownerMark(mark),
		})
	}
	return rrsets
}

// teardownTenantDNS removes the per-Org A-records the up-path wrote into the
// Sovereign's own PowerDNS (`console.<slug>.<parentDomain>`,
// `*.<slug>.<parentDomain>` and the Application hosts) when the Organization
// is deleted — otherwise the stale records survive the Org and a later
// re-prov of the same slug points at a DEAD console-ELB IP (#4459). It reads
// the zone first and deletes (PATCH changetype=DELETE) only what carries this
// Organization's mark, or no mark and exactly what the step would write (with
// another Organization of the same domain the mark alone counts); the log names every other record set it finds below the Organization's domain.
// Returns (changed, err). An Org without a pool parentDomain has only the
// records of the DNS engine to remove. No-op (false, nil) when the names are
// not local: this Sovereign holds no key to the
// parent's PowerDNS (SOV-311), so names an older controller wrote into the
// parent's zone stay there, are the parent's to remove, and the teardown
// completes. Idempotent: with nothing of the Organization's in the zone
// nothing is sent.
func (r *Reconciler) teardownTenantDNS(ctx context.Context, org *orgapi.Organization) (bool, error) {
	o := tenantDNSOrg(org)
	if refused := dottedLabel(o); refused != "" {
		r.Log.Info("tenant-dns teardown: "+refused+": it has no names to delete", "organization", org.Name)
		return false, nil
	}
	parentDomain, _ := orgdns.Parent(o)
	names := orgdns.RecordSetNames(o)
	if parentDomain == "" || len(names) == 0 {
		released, left, _, err := r.releaseFailoverNames(ctx, org.Name, o, true)
		if left != "" {
			r.Log.Info("tenant-dns teardown"+left, "organization", org.Name)
		}
		return released, err
	}
	subdomain := orgdns.Label(o)
	local := localOrgDNS()
	if !local.on {
		r.Log.Info("tenant-dns teardown: skipped — the names are not local (CATALYST_ORG_DNS is not local); "+orgNamesStayInParentZone,
			"organization", org.Name)
		return false, nil
	}
	if local.key == "" {
		return false, local.missing(org.Name)
	}
	zone := orgdns.LocalZone(o)

	// The records of the DNS engine go with the Organization, claimed or not;
	// but as long as the items are unknown, none is deleted.
	if _, err := r.dnsItemNames(ctx); err != nil {
		return false, err
	}
	others, _, err := r.sameDomain(ctx, org)
	if err != nil {
		return false, err
	}
	held, err := r.readZoneSets(ctx, local, zone, subdomain+"."+parentDomain)
	if err != nil {
		return false, fmt.Errorf("read pool zone %q for %q: %w", parentDomain, subdomain, err)
	}
	mark := dnsitems.Mark(org.Name)
	rrsets, left := ownSets(mark, ownRecordSets(mark, names, r.tenantConsoleLBIPv4()), held, len(others) > 0)
	if len(left) > 0 {
		r.Log.Info("tenant-dns teardown"+leftStanding(left), "organization", org.Name)
	}
	if len(rrsets) == 0 {
		return false, nil
	}
	if err := r.patchPoolZone(ctx, local.url, local.key, zone, rrsets); err != nil {
		return false, fmt.Errorf("delete pool zone rrsets %q for %q: %w", parentDomain, subdomain, err)
	}
	r.Log.Info("tenant-dns teardown: deleted per-Org pool A-records",
		"organization", org.Name,
		"console_host", fmt.Sprintf("console.%s.%s", subdomain, parentDomain),
		"zone", zone)
	return true, nil
}

// tenantConsoleLBIPv4 resolves the A-record target IP: the dedicated console-ELB
// EIP (CATALYST_TENANT_CONSOLE_LB_IPV4) when set, else the primary/shared LB
// (CATALYST_OTECH_INGRESS_IPV4) for single-LB / pre-#4053 Sovereigns. Empty when
// neither is configured (the caller then skips the write).
func (r *Reconciler) tenantConsoleLBIPv4() string {
	if v := strings.TrimSpace(r.TenantConsoleLBIPv4); v != "" {
		return v
	}
	return strings.TrimSpace(r.TenantPrimaryLBIPv4)
}

// patchPoolZone PATCHes the zone of the Sovereign's own PowerDNS with the supplied rrsets.
// changetype=REPLACE is the canonical idempotent "create or update" — the same
// shape catalyst-api's PowerDNSWriter.PatchRRSets uses. A non-2xx status is an
// error (so the caller requeues); a 2xx is success.
func (r *Reconciler) patchPoolZone(ctx context.Context, baseURL, apiKey, zone string, rrsets []poolDNSRRSet) error {
	body := struct {
		RRSets []poolDNSRRSet `json:"rrsets"`
	}{RRSets: rrsets}
	raw, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("marshal rrsets: %w", err)
	}

	// PowerDNS API: PATCH /api/v1/servers/<server>/zones/<zone.>. ServerID is
	// "localhost" by convention (matches catalyst-api's PowerDNSWriter default).
	url := fmt.Sprintf("%s/api/v1/servers/localhost/zones/%s",
		strings.TrimRight(baseURL, "/"), poolZoneCanonical(zone))

	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, url, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("X-API-Key", apiKey)
	req.Header.Set("Content-Type", "application/json")

	client := r.PoolPowerDNSHTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("powerdns PATCH: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		err := fmt.Errorf("powerdns PATCH HTTP %d: %s", resp.StatusCode, string(respBody))
		if resp.StatusCode == http.StatusNotFound {
			err = fmt.Errorf("%w: %w", errZoneNotServed, err)
		}
		return err
	}
	return nil
}

// poolZoneCanonical ensures the zone name ends with exactly one trailing dot
// (PowerDNS API convention). Mirrors catalyst-api's zoneCanonical.
func poolZoneCanonical(zone string) string {
	return strings.TrimRight(zone, ".") + "."
}

// tenantDNSOrg is the part of the Organization the record-set names depend on.
// A customer Organization's names live under its pool parent; an INTERNAL one
// (the Sovereign's own) has none, and its names live under the Sovereign FQDN
// (<slug>.<sovereign-fqdn>, the host catalyst-api advertises and the per-Org
// listener serves). orgdns.LocalZone names the zone of the Sovereign's own
// PowerDNS that holds them: the pool zone, or the Sovereign's own zone, which
// every region serves (live on one Sovereign 2026-11-15: records written into the parent
// below the delegation of the Sovereign's own zone were never served, J1.6). The
// zone is known, so none is asked for.
func tenantDNSOrg(org *orgapi.Organization) orgdns.Org {
	return orgdns.Org{
		Slug:         org.Spec.Slug,
		Kind:         org.Spec.Kind,
		SovereignRef: org.Spec.SovereignRef,
		ParentDomain: org.Spec.TenantPublic.ParentDomain,
		Subdomain:    org.Spec.TenantPublic.Subdomain,
	}
}

// localOrgDNSTarget is the Sovereign's own PowerDNS in local mode (SOV-330).
type localOrgDNSTarget struct {
	on       bool
	url, key string
}

// The Service of kit slot 11 and the mounted file of the key bp-powerdns
// generates (its copy powerdns-org-dns-api-key); the tests replace them.
var (
	localOrgDNSURL     = "http://powerdns.powerdns.svc.cluster.local:8081"
	localOrgDNSKeyFile = "/var/run/secrets/org-dns/api-key"
)

// localOrgDNS reads the switch CATALYST_ORG_DNS on every call and, with
// "local", the key file, which the reflector fills after the Pod starts.
func localOrgDNS() localOrgDNSTarget {
	if strings.TrimSpace(os.Getenv("CATALYST_ORG_DNS")) != "local" {
		return localOrgDNSTarget{}
	}
	key := ""
	if raw, err := os.ReadFile(filepath.Clean(localOrgDNSKeyFile)); err == nil {
		key = strings.TrimSpace(string(raw))
	}
	return localOrgDNSTarget{on: true, url: localOrgDNSURL, key: key}
}

// missing is the retried error of a local switch whose key is not readable yet.
func (l localOrgDNSTarget) missing(org string) error {
	return fmt.Errorf("the names of Organization %q are written into the Sovereign's own PowerDNS (CATALYST_ORG_DNS=local), whose key is not readable yet (%s at %s)", org, localOrgDNSKeyFile, l.url)
}
