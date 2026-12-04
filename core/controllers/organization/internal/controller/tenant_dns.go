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
// TARGET ZONE + AUTH: the omani.* subdomain pool is authoritative on the CENTRAL
// PowerDNS at https://pdns.openova.io (NOT the Sovereign-local powerdns, which
// has no pool zone → PATCH 404). The central key already lives on every Sovereign
// as `cert-manager/powerdns-api-credentials` and #4218 reflects it into
// catalyst-system as `pool-powerdns-api-credentials`. The org-controller runs in
// catalyst-system too, so it reads the SAME bridged secret — no new bridge.
//
// SOV-330, THE ONE SWITCH: where the parent decided that the Organization names
// are local (kit key ORG_DNS=local, rendered as CATALYST_ORG_DNS), every name
// goes into the zone of the Sovereign's OWN PowerDNS that holds it (localOrgDNS)
// and no request reaches the central server, which keeps the other Sovereigns.
//
// TARGET IP: the console host must resolve to the dedicated console-ELB EIP
// (#4053 blast-radius isolation; e.g. 212.72.24.33), NOT the shared/primary LB.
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
// operationally-meaningful value (pdns URL/key, console IP) flows through the
// Reconciler's env-configured fields — no hardcoded endpoint or IP.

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

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	"github.com/openova-io/openova/core/controllers/pkg/orgdns"
)

// poolDNSTTL is the TTL stamped on the per-Org pool A-records. 300s matches the
// catalyst-api PoolWriter (organization_dns.go) so a re-prov of the same slug
// re-resolves quickly.
const poolDNSTTL = 300

// poolDNSRRSet / poolDNSRecord are the PowerDNS REST API shapes the reconciler
// PATCHes. Kept narrow on purpose — the controller only ever REPLACEs the two
// per-Org rrsets, never lists/creates/deletes whole zones (the pool zone already
// exists on the central server). Mirrors catalyst-api's pdnsRRSet/pdnsRecord.
type poolDNSRRSet struct {
	Name       string          `json:"name"`
	Type       string          `json:"type"`
	TTL        int             `json:"ttl"`
	ChangeType string          `json:"changetype"`
	Records    []poolDNSRecord `json:"records"`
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
//     central and no central PowerDNS is configured), KeyNotReadable (the key
//     of the PowerDNS the switch names is not readable yet), NoConsoleAddress,
//     ZoneNotServed (that PowerDNS does not hold the zone: the pool domain was
//     not given to it) or PowerDNSError;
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
)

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
// Idempotent: PowerDNS PATCH changetype=REPLACE rewrites the rrset on every
// call, so a steady-state re-reconcile produces an identical record (no churn,
// no error on an existing rrset — the #4236 idempotency requirement).
func (r *Reconciler) tenantDNS(ctx context.Context, org *orgapi.Organization) (orgapi.Condition, error) {
	o := tenantDNSOrg(org)
	parentDomain, zones := orgdns.Parent(o)
	names := orgdns.RecordSetNames(o)
	if parentDomain == "" || len(names) == 0 {
		// Feature disabled — Org has no pool-parent public hostname. The
		// Sovereign-wide `*.<sovFQDN>` apex wildcard covers single-domain Orgs.
		return dnsCondition("Unknown", dnsReasonNotAttempted,
			"the Organization has no host names of its own (no spec.tenantPublic.parentDomain): nothing to write"), nil
	}
	subdomain := orgdns.Label(o)

	baseURL, apiKey, where := strings.TrimSpace(r.PoolPowerDNSURL), "", "the central PowerDNS"
	switch local := localOrgDNS(); {
	case local.on:
		// SOV-330: the names go into the zone of the Sovereign's own PowerDNS
		// that holds them; no request reaches the parent.
		if local.key == "" {
			err := local.missing(org.Name)
			return dnsCondition("False", dnsReasonKeyNotReadable, err.Error()), err
		}
		baseURL, apiKey, zones, where = local.url, local.key, []string{orgdns.LocalZone(o)}, "the Sovereign's own PowerDNS"
	case baseURL == "":
		// No central-pdns endpoint configured at all (CATALYST_POOL_POWERDNS_API_URL
		// unset) while the switch keeps the names central: nothing to write
		// into. Refused with the reason, not retried: only a change of the
		// configuration cures it (CATALYST_ORG_DNS=local writes them into the
		// Sovereign's own PowerDNS).
		r.Log.Info("tenant-dns: refused — no central pool PowerDNS URL configured and CATALYST_ORG_DNS is not local",
			"organization", org.Name, "have_url", false,
			"have_key", strings.TrimSpace(r.PoolPowerDNSAPIKey) != "")
		return dnsCondition("False", dnsReasonNotConfigured,
			"the names are central (CATALYST_ORG_DNS is not local) and no central PowerDNS is configured (CATALYST_POOL_POWERDNS_API_URL is empty)"), nil
	default:
		// The endpoint IS configured. Resolve the central pool key — prefer the
		// env-frozen value, but when it is empty fall back to a LIVE read of the
		// bridged Secret (the #4290/#4179 self-heal for the reflector-fills-after-
		// Pod-start race; see resolvePoolPowerDNSAPIKey).
		apiKey = r.resolvePoolPowerDNSAPIKey(ctx)
	}

	if apiKey == "" {
		// The endpoint IS configured (this Sovereign expects a central pool
		// write) but the key is STILL empty after the live Secret read. This is
		// the loud-fail guard the #4290 fix adds: previously this degraded to a
		// silent `return false, nil` and the per-Org console host stayed NXDOMAIN
		// forever with only an info-level breadcrumb. Now it is an ERROR so the
		// controller REQUEUES and keeps retrying until bp-reflector lands the key
		// in `<ns>/<secret>` (api-key) — instead of giving up after one pass with
		// a frozen-empty env. Self-healing: the requeue picks up the key the
		// moment reflection completes, no Pod roll, no operator touch.
		err := fmt.Errorf("central pool PowerDNS URL is configured (%s) but the pool API key is empty — "+
			"secret %q (key api-key) in namespace %q is unset or not yet reflected; per-Org pool A-record for %q will not resolve until it lands",
			baseURL, r.poolPowerDNSSecretName(), r.poolPowerDNSSecretNamespace(), org.Name)
		r.Log.Error(err, "tenant-dns: central pool PowerDNS key MISSING — requeueing until reflector fills it (console.<slug>.<pool> stays NXDOMAIN meanwhile)",
			"organization", org.Name,
			"pool_url", baseURL,
			"have_url", true, "have_key", false,
			"secret", r.poolPowerDNSSecretName(),
			"secret_namespace", r.poolPowerDNSSecretNamespace())
		return dnsCondition("False", dnsReasonKeyNotReadable, err.Error()), err
	}

	consoleIP := r.tenantConsoleLBIPv4()
	if consoleIP == "" {
		// No console-ELB IP available (CATALYST_TENANT_CONSOLE_LB_IPV4 +
		// CATALYST_OTECH_INGRESS_IPV4 both empty). Writing an A-record with no
		// content would 422; skip loud and retry on the next pass once the
		// chart/overlay stamps the IP. NOT a hard failure.
		r.Log.Info("tenant-dns: skipped — no console-ELB IPv4 configured (CATALYST_TENANT_CONSOLE_LB_IPV4 / CATALYST_OTECH_INGRESS_IPV4 both empty)",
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
	rrsets := make([]poolDNSRRSet, 0, len(names))
	for _, fqdn := range names {
		rrsets = append(rrsets, poolDNSRRSet{
			Name:       fqdn,
			Type:       "A",
			TTL:        poolDNSTTL,
			ChangeType: "REPLACE",
			Records:    []poolDNSRecord{{Content: consoleIP, Disabled: false}},
		})
	}

	zone, err := r.poolZoneFor(ctx, baseURL, apiKey, zones)
	if err != nil {
		err = fmt.Errorf("find the zone of %q for %q: %w", parentDomain, subdomain, err)
		return dnsCondition("False", dnsReasonPowerDNSError, err.Error()), err
	}
	if err := r.patchPoolZone(ctx, baseURL, apiKey, zone, rrsets); err != nil {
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
	return dnsCondition("True", dnsReasonWritten, fmt.Sprintf("%d names of %s.%s written into the zone %s of %s, pointing at %s",
		len(names), subdomain, parentDomain, poolZoneCanonical(zone), where, consoleIP)), nil
}

// teardownTenantDNS removes the per-Org pool A-records the up-path wrote to
// the central PowerDNS (`console.<slug>.<parentDomain>` +
// `*.<slug>.<parentDomain>`) when the Organization is deleted — otherwise the
// stale records survive the Org and a later re-prov of the same slug points
// at a DEAD console-ELB IP (#4459). Uses PATCH changetype=DELETE, the
// canonical PowerDNS rrset removal (it does NOT need the record content, so
// no console-IP env is required for the delete). Returns (changed, err). No-op
// (false, nil) when the Org had no pool parentDomain or the central-pdns
// writer is unwired. Idempotent: deleting an already-absent rrset is a 2xx
// no-op on PowerDNS.
func (r *Reconciler) teardownTenantDNS(ctx context.Context, org *orgapi.Organization) (bool, error) {
	o := tenantDNSOrg(org)
	parentDomain, zones := orgdns.Parent(o)
	names := orgdns.RecordSetNames(o)
	if parentDomain == "" || len(names) == 0 {
		return false, nil
	}
	subdomain := orgdns.Label(o)
	baseURL := strings.TrimSpace(r.PoolPowerDNSURL)
	// #4459 self-heal parity: resolve the key the SAME way the write path
	// (reconcileTenantDNS) does — prefer the env-frozen value but fall back to a
	// LIVE read of the bridged Secret (resolvePoolPowerDNSAPIKey, #4290/#4179).
	// Previously teardown used the FROZEN r.PoolPowerDNSAPIKey only, so on a
	// Sovereign where the key lives ONLY in the reflected Secret (env empty) the
	// up-path wrote the per-Org pool A-records but the down-path skipped —
	// leaving stale console.<slug>.<pool> / *.<slug>.<pool> records that survive
	// the Org and point a later same-slug re-prov at a DEAD console-ELB IP (the
	// exact #4459 poisoning this teardown exists to prevent). Now teardown
	// works whenever the write path worked.
	apiKey := ""
	if local := localOrgDNS(); local.on {
		// SOV-330: the names were written into the Sovereign's own PowerDNS.
		if local.key == "" {
			return false, local.missing(org.Name)
		}
		baseURL, apiKey, zones = local.url, local.key, []string{orgdns.LocalZone(o)}
	} else {
		apiKey = r.resolvePoolPowerDNSAPIKey(ctx)
	}
	if baseURL == "" || apiKey == "" {
		// No central-pdns writer wired — nothing this controller can delete.
		r.Log.Info("tenant-dns teardown: skipped — central pool PowerDNS not wired (or key not yet reflected)",
			"organization", org.Name, "have_url", baseURL != "", "have_key", apiKey != "")
		return false, nil
	}

	rrsets := make([]poolDNSRRSet, 0, len(names))
	for _, fqdn := range names {
		rrsets = append(rrsets, poolDNSRRSet{
			Name:       fqdn,
			Type:       "A",
			TTL:        poolDNSTTL,
			ChangeType: "DELETE",
		})
	}
	zone, err := r.poolZoneFor(ctx, baseURL, apiKey, zones)
	if err != nil {
		return false, fmt.Errorf("find the zone of %q for %q: %w", parentDomain, subdomain, err)
	}
	if err := r.patchPoolZone(ctx, baseURL, apiKey, zone, rrsets); err != nil {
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

// poolPowerDNSSecretName / poolPowerDNSSecretNamespace name the bridged Secret
// the central pool key lives in. Defaults match the chart's #4218 reflector
// PULL-stub (pool-powerdns-credentials-host-bridge.yaml): Secret
// `pool-powerdns-api-credentials` in the org-controller's own namespace
// (catalyst-system). Both are env-overridable per Inviolable Principle #4.
func (r *Reconciler) poolPowerDNSSecretName() string {
	if v := strings.TrimSpace(r.PoolPowerDNSSecretName); v != "" {
		return v
	}
	return "pool-powerdns-api-credentials"
}

func (r *Reconciler) poolPowerDNSSecretNamespace() string {
	if v := strings.TrimSpace(r.PoolPowerDNSSecretNamespace); v != "" {
		return v
	}
	return "catalyst-system"
}

// poolPowerDNSSourceSecretName / poolPowerDNSSourceSecretNamespace name the
// reflector SOURCE secret the bridged destination is filled from (#4475 §2).
// Defaults match the chart's #4218 reflector PULL-stub source: Secret
// `powerdns-api-credentials` in `cert-manager`. Both are env-overridable per
// Inviolable Principle #4.
func (r *Reconciler) poolPowerDNSSourceSecretName() string {
	if v := strings.TrimSpace(r.PoolPowerDNSSourceSecretName); v != "" {
		return v
	}
	return "powerdns-api-credentials"
}

func (r *Reconciler) poolPowerDNSSourceSecretNamespace() string {
	if v := strings.TrimSpace(r.PoolPowerDNSSourceSecretNamespace); v != "" {
		return v
	}
	return "cert-manager"
}

// resolvePoolPowerDNSAPIKey returns the central pool PowerDNS API key, resolving
// it from the first of three sources that carries a non-empty value:
//
//  1. the env-frozen value (CATALYST_POOL_POWERDNS_API_KEY, bound once at Pod
//     start);
//  2. a live read of the bridged DESTINATION Secret's `api-key` key
//     (`catalyst-system/pool-powerdns-api-credentials`) — the #4290/#4179
//     self-heal;
//  3. a live read of the reflector SOURCE Secret's `api-key` key
//     (`cert-manager/powerdns-api-credentials`) — the #4475 §2 self-heal.
//
// THE #4290/#4179 SELF-HEAL (source 2): the env var is a `secretKeyRef ...
// optional:true` the kubelet resolves ONLY at Pod start. On a fresh prov the
// org-controller Pod reliably starts before bp-reflector has copied
// `cert-manager/powerdns-api-credentials` → `catalyst-system/pool-powerdns-api-credentials`.
// With the env frozen empty and no checksum-annotation rolling the Pod when the
// Secret later fills, the writer would log `have_key:false` and silently skip the
// per-Org pool A-record FOREVER. Reading the bridged DESTINATION live each
// reconcile closes that race once reflection completes.
//
// THE #4475 §2 SELF-HEAL (source 3): bp-reflector only re-emits into the
// destination on a reconcile cycle AFTER the source exists. On a fresh prov the
// SOURCE (`cert-manager/powerdns-api-credentials`) is created LATE (cert-manager's
// DNS-01 solver) — the reflector logged `Source could not be found` on its first
// pass and then never re-scanned the target after the source appeared, so the
// bridged DESTINATION can stay empty INDEFINITELY even though the SOURCE key is
// present. Reading the SOURCE Secret directly when the destination is still empty
// sidesteps the reflector entirely: the moment cert-manager creates the source,
// the very next Org reconcile resolves the key and writes the A-records —
// zero-touch, no reflector re-emit and no Pod roll. Source 2 (the bridged
// destination) stays preferred so steady-state reads hit the controller's own
// namespace; the SOURCE read is a fallback only.
//
// A read miss/error is non-fatal here (returns ""); the caller's loud-fail guard
// decides whether an empty key is an error (pool URL configured) or a no-op
// (single-pdns Sovereign with no pool URL).
func (r *Reconciler) resolvePoolPowerDNSAPIKey(ctx context.Context) string {
	if v := strings.TrimSpace(r.PoolPowerDNSAPIKey); v != "" {
		return v
	}
	// Env was empty (Pod started pre-reflection, or the secretKeyRef bound an
	// empty value). Read the bridged Secret live. When no runtime client is wired
	// (unit tests that exercise the env-only path) there is nothing to read —
	// return empty and let the caller's guard decide.
	if r.Client == nil {
		return ""
	}
	// Source 2: the bridged DESTINATION (controller-own-namespace) — preferred.
	if v := r.readPoolKeyFromSecret(ctx,
		r.poolPowerDNSSecretNamespace(), r.poolPowerDNSSecretName(),
		"reflector landed it post-start"); v != "" {
		return v
	}
	// Source 3 (#4475 §2): the reflector SOURCE — last-resort fallback that
	// sidesteps a stuck reflector that never re-emitted after a late source-create.
	if v := r.readPoolKeyFromSecret(ctx,
		r.poolPowerDNSSourceSecretNamespace(), r.poolPowerDNSSourceSecretName(),
		"read directly from the reflector SOURCE — bridged destination still empty (reflector did not re-emit after late source-create)"); v != "" {
		return v
	}
	return ""
}

// readPoolKeyFromSecret reads the `api-key` key of the named Secret and returns
// its trimmed value, or "" on NotFound / read error / empty value. NotFound is
// the expected pre-reflection / pre-source-create state, so it is quiet; a
// non-NotFound error is logged. A successful read logs at Info with the supplied
// reason so the resolution path (bridged destination vs reflector source) is
// observable. Shared by the #4290/#4179 (destination) and #4475 §2 (source)
// self-heal reads in resolvePoolPowerDNSAPIKey.
func (r *Reconciler) readPoolKeyFromSecret(ctx context.Context, namespace, name, reason string) string {
	var sec corev1.Secret
	key := client.ObjectKey{Namespace: namespace, Name: name}
	if err := r.Get(ctx, key, &sec); err != nil {
		if !apierrors.IsNotFound(err) {
			r.Log.Error(err, "tenant-dns: live read of pool PowerDNS Secret failed",
				"secret", key.Name, "namespace", key.Namespace)
		}
		// NotFound is the expected pre-reflection / pre-source state — quiet; the
		// caller's guard requeues so we retry once the Secret exists.
		return ""
	}
	if v := strings.TrimSpace(string(sec.Data["api-key"])); v != "" {
		r.Log.Info("tenant-dns: pool PowerDNS key resolved via LIVE Secret read (env was empty)",
			"secret", key.Name, "namespace", key.Namespace, "reason", reason)
		return v
	}
	return ""
}

// patchPoolZone PATCHes the central PowerDNS pool zone with the supplied rrsets.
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

// tenantDNSParent returns the parent domain an Organization's per-Org hosts
// live under and the PowerDNS zones that may hold them, most specific first.
// A customer Organization uses its pool parent (one zone, the parent). An
// INTERNAL Organization (the Sovereign's own) has no pool parent: its hosts
// live under the Sovereign FQDN (<slug>.<sovereign-fqdn>, the host
// catalyst-api advertises and the per-Org listener serves), and the records go
// into the zone that holds the Sovereign's own records. Which zone that is
// depends on how the Sovereign's name was given:
//
//   - a name allocated from a pool (sovereignDomainMode pool) is a zone of its
//     own: the pool-domain-manager creates `<sovereign-fqdn>` as a child zone
//     with an NS delegation in the parent and a `*.<sovereign-fqdn>` wildcard
//     to the main gateway. A record written into the parent below that
//     delegation is never served; the child's wildcard answers instead, with
//     the main gateway, which has no listener for the Organization's names
//     (live hw307 2026-11-15: the records sat in `omani.works`, the child zone
//     `hw307.omani.works` answered, J1.6 saw the Sovereign's certificate);
//   - any other name has no zone of its own, and its records live in the
//     Sovereign FQDN's parent (live hw307 2026-11-11, Refs #7067: no
//     `*.<sovereign-fqdn>` wildcard there, so every app of the Sovereign's own
//     Organization had no DNS until the records were written).
//
// So the zones are the Sovereign FQDN first and its parent second; poolZoneFor
// picks the first one the server holds. The rule itself lives in
// core/controllers/pkg/orgdns, shared with the wipe of the parent's engine.
func tenantDNSParent(org *orgapi.Organization) (parent string, zones []string) {
	return orgdns.Parent(tenantDNSOrg(org))
}

// tenantDNSOrg is the part of the Organization the record-set names depend on.
func tenantDNSOrg(org *orgapi.Organization) orgdns.Org {
	return orgdns.Org{
		Slug:         org.Spec.Slug,
		Kind:         org.Spec.Kind,
		SovereignRef: org.Spec.SovereignRef,
		ParentDomain: org.Spec.TenantPublic.ParentDomain,
		Subdomain:    org.Spec.TenantPublic.Subdomain,
	}
}

// poolZoneFor returns the first of zones that the PowerDNS server holds. Each
// zone but the last is asked with a GET of the zone (rrsets left out): 200
// means held, 404 means not held. The last zone is returned without a request,
// so a single-zone Organization costs no request and the parent keeps the
// behaviour it had. Any other answer is an error, so the caller requeues
// instead of writing into a zone the records would not be served from.
func (r *Reconciler) poolZoneFor(ctx context.Context, baseURL, apiKey string, zones []string) (string, error) {
	client := r.PoolPowerDNSHTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	for i, zone := range zones {
		if i == len(zones)-1 {
			return zone, nil
		}
		url := fmt.Sprintf("%s/api/v1/servers/localhost/zones/%s?rrsets=false",
			strings.TrimRight(baseURL, "/"), poolZoneCanonical(zone))
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("X-API-Key", apiKey)
		resp, err := client.Do(req)
		if err != nil {
			return "", fmt.Errorf("powerdns GET zone %q: %w", zone, err)
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		switch resp.StatusCode {
		case http.StatusOK:
			return zone, nil
		case http.StatusNotFound:
			continue
		default:
			return "", fmt.Errorf("powerdns GET zone %q: HTTP %d", zone, resp.StatusCode)
		}
	}
	return "", fmt.Errorf("no zone to write into")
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
