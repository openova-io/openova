// Package orgconsole is the Organization console index: console host →
// Organization (issue #4179, criterion 4d — the SIGNED-IN landing; CTL-207).
//
// /auth/org-handover → resolveOrgScope (package handler) accepts a session
// only on a host it knows as a tenant_kind=org console, and /tenant/discover
// answers the SPA's "which realm is this host" from the same index. A host
// the index does not know is refused with
// `invalid audience: not an org console host`.
//
// Until CTL-207 the answer was KEPT, in a flat-file tenant registry on the
// API's volume, by two writers: the pipeline's step 6 and a loop copying the
// Organization objects into it. CTL-207 deleted that store. The index is now
// DERIVED, rebuilt wholesale from the two sources that already hold the answer:
//
//   - the Organization objects, which both doors (the console's pipeline and the
//     marketplace funnel) create — FromOrgCR;
//   - the pipeline records at tenant_registered or done — FromRecord, which
//     carries what the object cannot: the BYO console host and the
//     single-domain Organization on the Sovereign apex.
//
// A record at deleted suppresses its Organization object while Flux has yet to
// prune it, so a deleted Organization's console stops being accepted at once.
// Nothing is written to disk: a restart rebuilds the index on its first pass,
// and a host whose sources are gone simply drops out of the next rebuild.
//
// No poll: Run rebuilds once at start, then on every event of the
// Organization objects and on every new namespace and Environment the shared
// informer cache (package k8scache) already watches. Ensure closes the handover race on
// demand. Best-effort: a failed List of the Organization objects keeps the
// previous index and the next event rebuilds it; out-of-cluster / CI (no
// dynamic client) rebuilds from the records alone.
package orgconsole

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"sync"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// slugRE is the Organization slug rule of the Organization object (the same
// rule as the handler's orgSlugRE).
var slugRE = regexp.MustCompile(`^[a-z][a-z0-9-]{2,30}$`)

// Index is the in-memory console host → Organization index. Its writer is
// Rebuild (Replace is the swap Rebuild makes); every reader goes through Get
// or List.
type Index struct {
	// rebuild serialises whole rebuilds so an older snapshot never replaces a
	// newer one.
	rebuild sync.Mutex
	mu      sync.RWMutex
	hosts   map[string]store.TenantRegistration
}

// New returns an empty index; the first rebuild fills it.
func New() *Index {
	return &Index{hosts: map[string]store.TenantRegistration{}}
}

// Normalize is the key of a console host: lower case, no surrounding space.
func Normalize(host string) string {
	return strings.ToLower(strings.TrimSpace(host))
}

// Get returns the registration for host (case-insensitive).
func (x *Index) Get(host string) (store.TenantRegistration, bool) {
	if x == nil {
		return store.TenantRegistration{}, false
	}
	x.mu.RLock()
	defer x.mu.RUnlock()
	t, ok := x.hosts[Normalize(host)]
	return t, ok
}

// ServesSignInStep is the index's part of SignInStep: host is written as the
// index writes it, is the console of an Organization, and the Organization's
// object reports that this installation answers the
// browser step there (servesSignInStep). A console known from a pipeline record
// alone never qualifies: the platform writes no route for an Organization's own
// domain, and its owner decides where that name points. It starts no rebuild:
// the bridge asks it for a value that anybody may send.
func (x *Index) ServesSignInStep(host string) bool {
	t, ok := x.Get(host)
	return ok && t.TenantKind == store.TenantKindOrg && t.Host == host && t.ServesSignInStep
}

// List returns every registration, ordered by host.
func (x *Index) List() []store.TenantRegistration {
	if x == nil {
		return nil
	}
	x.mu.RLock()
	out := make([]store.TenantRegistration, 0, len(x.hosts))
	for _, t := range x.hosts {
		out = append(out, t)
	}
	x.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Host < out[j].Host })
	return out
}

// Replace swaps the whole index for regs. A later entry for the same host
// wins, so the caller orders its sources from weakest to strongest. An entry
// without a host or an Organization is dropped.
func (x *Index) Replace(regs []store.TenantRegistration) {
	next := make(map[string]store.TenantRegistration, len(regs))
	for _, t := range regs {
		t.Host = Normalize(t.Host)
		if t.Host == "" || strings.TrimSpace(t.TenantID) == "" {
			continue
		}
		next[t.Host] = t
	}
	x.mu.Lock()
	x.hosts = next
	x.mu.Unlock()
}

// Sources are the two places the index is derived from. A nil function is a
// source that is not wired.
type Sources struct {
	// Records lists the pipeline records.
	Records func() []store.OrganizationProvisionRecord
	// Organizations lists the Organization objects.
	Organizations func(ctx context.Context) ([]unstructured.Unstructured, error)
	// ConsoleHost names the console host of a pipeline record.
	ConsoleHost func(store.OrganizationProvisionRecord) string
}

// Rebuild rebuilds the index from src. It returns the Organization objects it
// listed and whether a list was read (false when no lister is wired). A failed
// List returns the error and leaves the index as it was. With neither source
// wired there is nothing to rebuild from and the index is left as it is.
func (x *Index) Rebuild(ctx context.Context, src Sources) ([]unstructured.Unstructured, bool, error) {
	if x == nil {
		return nil, false, nil
	}
	x.rebuild.Lock()
	defer x.rebuild.Unlock()

	var regs []store.TenantRegistration
	deleted := map[string]bool{}
	sources := 0
	if src.Records != nil {
		sources++
		for _, rec := range src.Records() {
			switch rec.State {
			case store.STSDeleted:
				deleted[rec.OrganizationID] = true
			case store.STSTenantRegistered, store.STSDone:
				host := ""
				if src.ConsoleHost != nil {
					host = src.ConsoleHost(rec)
				}
				if reg, ok := FromRecord(rec, host); ok {
					regs = append(regs, reg)
				}
			}
		}
	}

	var items []unstructured.Unstructured
	listed := false
	if src.Organizations != nil {
		list, err := src.Organizations(ctx)
		if err != nil {
			return nil, false, fmt.Errorf("list Organizations: %w", err)
		}
		sources++
		listed = true
		items = list
		for i := range items {
			if items[i].GetDeletionTimestamp() != nil {
				continue
			}
			reg, ok := FromOrgCR(&items[i])
			if !ok || deleted[reg.TenantID] {
				continue
			}
			regs = append(regs, reg)
		}
	}
	if sources == 0 {
		return nil, false, nil
	}
	x.Replace(regs)
	return items, listed, nil
}

// Ensure answers whether host is an Organization console, rebuilding the
// index once when it is not yet known.
//
// THE RACE this closes (the #3376 terminal "signed-in" gate): a marketplace
// funnel customer completes checkout, the Organization object lands, and the
// marketplace at once redirects the browser to
// `console.<slug>.<pool>/auth/org-handover?token=…`. Until the watch's event
// is handled the index may have no row for this host → resolveOrgScope misses
// → 401 `invalid audience`. Rebuilding on demand makes the answer
// deterministic at handover time. A failed rebuild returns false and the
// caller refuses, as it would have without this call.
func (x *Index) Ensure(ctx context.Context, host string, src Sources, log *slog.Logger) bool {
	if x == nil {
		return false
	}
	host = Normalize(host)
	if host == "" {
		return false
	}
	if _, found := x.Get(host); found {
		return true
	}
	if log == nil {
		log = slog.Default()
	}
	if _, _, err := x.Rebuild(ctx, src); err != nil {
		log.Warn("org-console-index: on-demand rebuild failed", "host", host, "err", err)
		return false
	}
	_, found := x.Get(host)
	if !found {
		log.Info("org-console-index: no Organization matches host", "host", host)
	}
	return found
}

// FromRecord builds the registration of a pipeline record whose console host
// is host (the shape step 6 wrote into the deleted registry). The realm lives
// under the same parent zone as the console host (multi-domain Sovereign per
// #825), falling back to the Sovereign FQDN for a single-domain Organization
// (#804). Returns false when the record cannot name a console host or an
// Organization. It never sets ServesSignInStep: only the Organization's object
// says what is served.
func FromRecord(rec store.OrganizationProvisionRecord, host string) (store.TenantRegistration, bool) {
	if strings.TrimSpace(host) == "" || strings.TrimSpace(rec.OrganizationID) == "" {
		return store.TenantRegistration{}, false
	}
	realmZone := strings.TrimSpace(rec.ParentDomain)
	if realmZone == "" {
		realmZone = rec.OTECHFQDN
	}
	realmName := "org-" + rec.Subdomain
	return store.TenantRegistration{
		Host:                  Normalize(host),
		TenantID:              rec.OrganizationID,
		TenantKind:            store.TenantKindOrg,
		KeycloakRealmURL:      fmt.Sprintf("https://keycloak.%s.%s/realms/%s", rec.Subdomain, realmZone, realmName),
		KeycloakClientID:      "catalyst-ui",
		OrganizationNamespace: rec.TenantNamespace,
		OrgKeycloakAdminURL:   fmt.Sprintf("http://keycloak-%s.%s.svc:8080", rec.Subdomain, rec.TenantNamespace),
		OrgKeycloakRealmName:  realmName,
	}, true
}

// FromOrgCR builds the registration of an Organization object, mirroring
// FromRecord so both doors yield an identical row. Returns (zero, false) when
// the object can't produce a valid pool console host (no slug, or no
// parentDomain — a single-domain Org rides the Sovereign apex wildcard and is
// indexed from its pipeline record, never from the funnel).
//
// The TenantID comes from the `openova.io/tenant-id` label the funnel stamps
// or the provisioning-service stamps; it falls back to the slug so the row is
// never empty.
func FromOrgCR(obj *unstructured.Unstructured) (store.TenantRegistration, bool) {
	slug := strings.ToLower(strings.TrimSpace(nested(obj, "spec", "slug")))
	if slug == "" {
		slug = strings.ToLower(strings.TrimSpace(obj.GetName()))
	}
	if !slugRE.MatchString(slug) {
		return store.TenantRegistration{}, false
	}

	parentDomain := strings.ToLower(strings.TrimSpace(nested(obj, "spec", "tenantPublic", "parentDomain")))
	if parentDomain == "" {
		// Single-domain Org (no pool parent). Its console host
		// `console.<slug>.<sovFQDN>` is covered by the Sovereign apex wildcard
		// and indexed from the pipeline record; the funnel never mints such an
		// Org. Nothing to index here.
		return store.TenantRegistration{}, false
	}

	subdomain := strings.ToLower(strings.TrimSpace(nested(obj, "spec", "tenantPublic", "subdomain")))
	if subdomain == "" {
		subdomain = slug
	}

	tenantID := strings.TrimSpace(obj.GetLabels()["openova.io/tenant-id"])
	if tenantID == "" {
		tenantID = slug
	}

	// Realm URL + admin endpoint mirror FromRecord: the issuer lives under the
	// same parent zone as the console host, the realm is `org-<subdomain>`, and
	// the in-cluster admin endpoint targets the per-Org Keycloak in the Org
	// namespace (= slug, per the org-controller's namespace convention).
	realmName := "org-" + subdomain
	return store.TenantRegistration{
		Host:                  "console." + subdomain + "." + parentDomain,
		TenantID:              tenantID,
		TenantKind:            store.TenantKindOrg,
		KeycloakRealmURL:      fmt.Sprintf("https://keycloak.%s.%s/realms/%s", subdomain, parentDomain, realmName),
		KeycloakClientID:      "catalyst-ui",
		OrganizationNamespace: slug,
		OrgKeycloakAdminURL:   fmt.Sprintf("http://keycloak-%s.%s.svc:8080", subdomain, slug),
		OrgKeycloakRealmName:  realmName,
		ServesSignInStep:      servesSignInStep(obj),
	}, true
}

// servesSignInStep reads from the status of an Organization object whether its
// console host answers the browser step of the sign-in bridge: the
// organization-controller wrote the route with that step in every region
// (ConsoleRouteReady) and the certificate is served in every region (TLSReady),
// both for the object's present spec. A status of a controller that does not
// write the step has no ConsoleRouteReady.
func servesSignInStep(obj *unstructured.Unstructured) bool {
	if seen, _, _ := unstructured.NestedInt64(obj.Object, "status", "observedGeneration"); seen != obj.GetGeneration() {
		return false
	}
	route, tls := false, false
	conds, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	for _, ci := range conds {
		c, _ := ci.(map[string]any)
		switch c["type"] {
		case "ConsoleRouteReady":
			route = c["status"] == "True"
		case "TLSReady":
			tls = c["status"] == "True"
		}
	}
	return route && tls
}

// nested reads a string field of obj; absent or not a string reads "".
func nested(obj *unstructured.Unstructured, fields ...string) string {
	s, _, _ := unstructured.NestedString(obj.Object, fields...)
	return s
}

// Source is the part of k8scache.Factory the watch uses.
type Source interface {
	Subscribe(user string, kinds map[string]struct{}) (<-chan k8scache.Event, func())
}

// subscriber is the name the watch subscribes under.
const subscriber = "org-console-index"

// Run calls pass once at start (so a restart knows every Organization before
// it serves the first handover), then once for each burst of events of the
// Organization objects or of a new namespace or Environment, until ctx is cancelled or src
// closes the channel. An Organization that lands, changes its status or goes
// away changes what the index and the held pipeline records read; a new
// namespace and a new Environment are what the initial Applications of a held
// record wait for: the Environment lands after the last event of its Organization
// when nothing else of the Organization changes any more. The
// events queued while a pass ran are taken together by one pass, so a dropped
// event of a full buffer is covered by the next wholesale rebuild. A nil src
// (no informer cache) runs the first pass only. A record held without a later
// event is re-run by the pipeline's retry route.
func Run(ctx context.Context, src Source, pass func(context.Context)) {
	if src == nil {
		pass(ctx)
		return
	}
	ch, cancel := src.Subscribe(subscriber, map[string]struct{}{"organization": {}, "namespace": {}, "environment": {}})
	defer cancel()
	pass(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-ch:
			if !ok {
				return
			}
			more, open := drain(ch)
			if relevant(ev) || more {
				pass(ctx)
			}
			if !open {
				return
			}
		}
	}
}

// drain takes the events queued on ch without waiting. It reports whether one
// of them is relevant and whether ch is still open.
func drain(ch <-chan k8scache.Event) (due, open bool) {
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				return due, false
			}
			due = due || relevant(ev)
		default:
			return due, true
		}
	}
}

// relevant is an event a pass answers: any event of an Organization object, or
// a namespace or an Environment that was added.
func relevant(ev k8scache.Event) bool {
	switch ev.Kind {
	case "organization":
		return true
	case "namespace", "environment":
		return ev.Type == k8scache.EventAdded
	}
	return false
}
