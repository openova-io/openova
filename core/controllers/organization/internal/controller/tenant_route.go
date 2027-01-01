// tenant_route.go — per-Organization HTTPRoute reconciler.
//
// Issue #1629 follow-up. PowerDNS now resolves
// `console.<slug>.<parentDomain>` (e.g. `console.acme.omani.homes`) for
// every Org whose Sovereign has a parent_domains entry with role=org-
// pool, but no HTTPRoute attaches that hostname to the Org's installed
// product Service. Result: the Cilium Gateway happily terminates TLS
// on the wildcard cert, then returns the storefront landing page (the
// only HTTPRoute attached to `*.<sovFQDN>` is the `tenant-wildcard`
// route → marketplace console Service) instead of the tenant's
// WordPress / Nextcloud / GitLab install.
//
// The fix is reconciler-side: when `spec.tenantPublic.parentDomain`
// is set on an Organization, the controller renders a per-tenant
// HTTPRoute in the Org's namespace (= spec.slug) pointing at the
// supplied BackendService. The route attaches to the canonical
// `cilium-gateway/kube-system` parent — the same parent the
// marketplace, back-office, and tenant-wildcard routes already attach
// to — and surfaces `console.<subdomain>.<parentDomain>` as its
// hostname so the Cilium Gateway hostname matcher picks the per-
// tenant route over the wildcard for any request matching the exact
// host. The `console.` prefix is the canonical per-tenant console
// hostname per CLAUDE.md §0 and matches org_tenant_gitops.go:536
// (chart-side host derivation for bp-wordpress-tenant et al.) so the
// runtime reconciler and the GitOps overlay agree byte-for-byte.
// TBD-A67 issue #1990.
//
// Design notes:
//
//   - HTTPRoute is created/updated via the controller-runtime client
//     with an Unstructured object (same pattern continuum/switchover
//     uses for HTTPRoute weight drains). This avoids pulling in the
//     gateway-api Go types for a single resource.
//   - BackendService is treated as a Service in the Org's own
//     namespace — no ReferenceGrant required. Operators that point
//     at a cross-namespace Service (rare) can ship the
//     ReferenceGrant alongside the Org.
//   - The HTTPRoute name is the Org slug (deterministic, idempotent).
//     OwnerReferences are intentionally NOT set: Organizations are
//     cluster-scoped while the HTTPRoute is namespaced, and K8s rejects
//     namespaced→cluster OwnerReferences. Deletion is handled by the
//     Org's namespace teardown (when the Org's vCluster ns is
//     removed, every HTTPRoute under it goes with it).
//   - Skipped silently when ParentDomain is empty (the zero-value
//     case for Orgs that don't yet have a public hostname).
//
// Per docs/INVIOLABLE-PRINCIPLES.md #4 every operationally-meaningful
// value flows through the CR — no hardcoded gateway name, parent
// namespace, or port number in the renderer.

package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
)

// httpRouteGVK identifies the Gateway API HTTPRoute v1 resource the
// reconciler writes. Matches the GVK referenced by the existing
// marketplace-routes.yaml, httproute.yaml, and continuum/switchover
// drainers — every Cilium Gateway-API path on a Sovereign goes through
// gateway.networking.k8s.io/v1.HTTPRoute.
var httpRouteGVK = schema.GroupVersionKind{
	Group:   "gateway.networking.k8s.io",
	Version: "v1",
	Kind:    "HTTPRoute",
}

// httpRouteListGVK is the List kind for the selector-based teardown reap
// (#5848). Stated explicitly because that is the documented contract for an
// UnstructuredList, not because the alternative was observed to break: a
// mutation setting the ITEM GVK here instead left all four teardown tests green,
// so controller-runtime normalises the kind on this path. Recorded rather than
// dropped — the next reader should know this line is convention, and that a
// guard written against it would not go red.
var httpRouteListGVK = schema.GroupVersionKind{
	Group:   "gateway.networking.k8s.io",
	Version: "v1",
	Kind:    "HTTPRouteList",
}

// tenantRouteParentDefaults are the defaults the reconciler applies
// when the Organization spec doesn't override them.
//
// #4075: the per-Org console route attaches to the DEDICATED console
// Gateway (cilium-gateway-console, #4053 blast-radius isolation), NOT
// the shared `cilium-gateway`. The console Gateway is where the
// `*.<parentDomain>` TLS listener + Secret live (reconcileTenantConsoleTLS
// appends them), so the route MUST parent there for the hostname matcher
// + TLS termination to line up. Previously this defaulted to
// `cilium-gateway`, where no `*.<parentDomain>` listener exists — the
// route attached but TLS still closed the connection. The Gateway
// name/namespace are resolved via the Reconciler's consoleGatewayName /
// consoleGatewayNamespace helpers (env-overridable, Inviolable
// Principle #4).
const tenantRouteDefaultBackendPort = int32(80)

// The condition ConsoleRouteReady: True when this pass wrote the console route,
// with the browser step of the sign-in bridge (/oidc/auth) in it, in every
// region. catalyst-api reads it (package orgconsole) before it sends a browser
// to that step on the Organization's host. A True that no longer holds is
// withdrawn by the pass that finds it (withdrawServing), whatever status that
// pass writes later. A controller of an earlier release does not know the
// condition and may keep one it finds, so catalyst-api reads the routes too.
const (
	consoleRouteReadyType       = "ConsoleRouteReady"
	consoleRouteReasonWritten   = "RouteWritten"
	consoleRouteReasonNotServed = "NotServedInEveryRegion"
)

// consoleRouteConditions is ConsoleRouteReady for the outcome of
// reconcileTenantRoute; none for an Organization without a pool host, for
// which no route is written.
func consoleRouteConditions(org *orgapi.Organization, routeErr error) []orgapi.Condition {
	if strings.TrimSpace(org.Spec.TenantPublic.ParentDomain) == "" {
		return nil
	}
	cond := orgapi.Condition{
		Type: consoleRouteReadyType, Status: "True", Reason: consoleRouteReasonWritten,
		Message:            "the console route is written in every region",
		LastTransitionTime: metav1.NewTime(time.Now()),
	}
	if routeErr != nil {
		cond.Status, cond.Reason, cond.Message = "False", consoleRouteReasonNotServed, routeErr.Error()
	}
	return []orgapi.Condition{cond}
}

// reconcileTenantRoute creates or updates the per-Organization
// HTTPRoute when `spec.tenantPublic.parentDomain` is set. Returns
// (rendered=true, nil) when the route was written, (false, nil) when
// the feature is disabled (empty parentDomain), or (false, err) on a
// transient write failure (the parent reconciler requeues).
func (r *Reconciler) reconcileTenantRoute(ctx context.Context, org *orgapi.Organization) (bool, error) {
	tp := org.Spec.TenantPublic
	parentDomain := strings.TrimSpace(tp.ParentDomain)
	if parentDomain == "" {
		// Feature disabled — Orgs that don't yet have a public
		// hostname are accessed via the Sovereign-wide
		// `*.<sovFQDN>` tenant-wildcard route. No-op + no condition
		// surfacing (matches the existing reconciler's quiet-mode
		// for unset optional fields).
		return false, nil
	}

	subdomain := strings.TrimSpace(tp.Subdomain)
	if subdomain == "" {
		subdomain = org.Spec.Slug
	}
	// #4186: the per-Org console host (console.<slug>.<pool>) is served by
	// the catalyst-ui SPA + catalyst-api — the SAME Sovereign console + API
	// the operator front door uses — NOT by an Org-namespace product
	// backend. (The Org's PRODUCTS get their own hosts, e.g.
	// agenity.<slug>.<pool>, rendered elsewhere.) Therefore the console
	// route is INDEPENDENT of tenantPublic.backendService: it MUST land as
	// soon as the Org has a public hostname so the customer can SIGN IN and
	// land on /jobs even before any product is Ready. Gating it on
	// backendService (the old product-route model) is exactly why this route
	// never auto-rendered and had to be hand-applied per-Org
	// (`managed-by: issue-4075-live-unblock`), leaving pool Orgs bouncing
	// /jobs → /login (#4186). The marketplace→console secure handoff
	// (/auth/org-handover, #4182) is one of the catalyst-api rules below —
	// without it the customer's session is never established on the pool host.

	// TBD-A67 issue #1990: hostname is `console.<subdomain>.<parentDomain>`
	// — the `console.` infix is the canonical per-tenant console host
	// per CLAUDE.md §0 + org_tenant_gitops.go:536. Without it, the
	// runtime reconciler emitted `<slug>.<parent>` while the chart-side
	// overlay emitted `console.<slug>.<parent>` and the two drifted.
	hostname := fmt.Sprintf("console.%s.%s", subdomain, parentDomain)
	// The route + its backendRefs live in catalyst-system (where catalyst-api
	// + catalyst-ui Services are) so the refs resolve same-namespace without
	// a ReferenceGrant — matching the hand-applied route shape. The name is
	// derived from the host so each Org's console route is distinct and
	// deterministic (catalyst-ui-<host-dashed>).
	ns := r.consoleRouteNamespace()
	name := "catalyst-ui-" + dnsDashed(hostname)

	labels := map[string]string{
		"openova.io/organization":           org.Spec.Slug,
		"openova.io/sovereign":              org.Spec.SovereignRef,
		"openova.io/managed-by":             "organization-controller",
		"app.kubernetes.io/managed-by":      "catalyst",
		"catalyst.openova.io/component":     "catalyst-ui",
		"catalyst.openova.io/parent-zone":   parentDomain,
		"catalyst.openova.io/org-subdomain": subdomain,
	}
	if p := strings.TrimSpace(tp.Product); p != "" {
		labels["catalyst.openova.io/tenant-product"] = p
	}

	apiSvc, apiPort := r.consoleAPIBackend()
	uiSvc, uiPort := r.consoleUIBackend()
	apiBackendRefs := []any{
		map[string]any{"name": apiSvc, "port": int64(apiPort)},
	}
	// catalyst-api rules: health probes, BOTH handover endpoints (the
	// mothership→Sovereign /auth/handover AND the marketplace→console
	// /auth/org-handover #4182), the browser step of the sign-in bridge
	// (/oidc/auth: the member's session cookie belongs to this host alone, so
	// only here can the bridge read it; Exact, as on the Sovereign's console:
	// the bridge's other endpoints are for the sign-in server), and the
	// /api/ + /catalyst/ surfaces the
	// SPA's whoami + every authed fetch hit. The catch-all `/` →
	// catalyst-ui rule is LAST so the more-specific prefixes win.
	desiredSpec := map[string]any{
		"parentRefs": []any{
			map[string]any{
				"name":      r.consoleGatewayName(),
				"namespace": r.consoleGatewayNamespace(),
			},
		},
		"hostnames": []any{hostname},
		"rules": []any{
			map[string]any{
				"matches": []any{
					map[string]any{"path": map[string]any{"type": "Exact", "value": "/readyz"}},
					map[string]any{"path": map[string]any{"type": "Exact", "value": "/healthz"}},
				},
				"backendRefs": apiBackendRefs,
			},
			map[string]any{
				"matches": []any{
					map[string]any{"path": map[string]any{"type": "Exact", "value": "/auth/handover"}},
					map[string]any{"path": map[string]any{"type": "Exact", "value": "/auth/org-handover"}},
					map[string]any{"path": map[string]any{"type": "Exact", "value": "/oidc/auth"}},
				},
				"backendRefs": apiBackendRefs,
			},
			// CTL-205, SVC-621, SVC-629: the API's internal routes are closed as a
			// whole. The rule has no backendRefs, so the gateway forwards nothing
			// under the prefix (it is longer than /api/). The one path that a
			// caller behind this host needs, the tool identity of an agent
			// workspace, is opened by an exact match; its handler checks a signed
			// token.
			map[string]any{
				"matches": []any{
					map[string]any{"path": map[string]any{"type": "PathPrefix", "value": "/api/v1/internal"}},
				},
			},
			map[string]any{
				"matches": []any{
					map[string]any{"path": map[string]any{"type": "Exact", "value": "/api/v1/internal/agent-tokens"}},
				},
				"backendRefs": apiBackendRefs,
			},
			map[string]any{
				"matches": []any{
					map[string]any{"path": map[string]any{"type": "PathPrefix", "value": "/api/"}},
				},
				"backendRefs": apiBackendRefs,
			},
			map[string]any{
				"matches": []any{
					map[string]any{"path": map[string]any{"type": "PathPrefix", "value": "/catalyst/"}},
				},
				"backendRefs": apiBackendRefs,
			},
			map[string]any{
				"matches": []any{
					map[string]any{"path": map[string]any{"type": "PathPrefix", "value": "/"}},
				},
				"backendRefs": []any{
					map[string]any{"name": uiSvc, "port": int64(uiPort)},
				},
			},
		},
	}

	desired := unstructured.Unstructured{}
	desired.SetGroupVersionKind(httpRouteGVK)
	desired.SetName(name)
	desired.SetNamespace(ns)
	desired.SetLabels(labels)
	desired.Object["spec"] = desiredSpec

	// CTL-204 — the route goes into EVERY region the Sovereign serves, as the
	// listener pair does (#5246): the console ELB pool forwards to every
	// region's nodes, and catalyst-api's five-minute loop, which wrote the
	// route into the other regions until CTL-204, is deleted. Once the route is
	// written in a region, the route catalyst-api named for the same host
	// (catalyst-ui-<subdomain>-<parent-dashed>) is deleted there: one route per
	// host, written by one writer; the host is served throughout, by the old
	// route until the new one exists.
	legacy := legacyConsoleRouteName(subdomain, parentDomain)
	res := r.consoleRegionTargets(ctx)
	changed := false
	var errs []string
	for _, tgt := range res.Targets {
		wrote, err := writeTenantRoute(ctx, tgt.Client, &desired)
		changed = changed || wrote
		if err != nil {
			errs = append(errs, fmt.Sprintf("region %q: %s", tgt.Region, err))
			continue
		}
		gone, err := deleteRouteNamed(ctx, tgt.Client, ns, legacy)
		changed = changed || gone
		if err != nil {
			errs = append(errs, fmt.Sprintf("region %q: %s", tgt.Region, err))
		}
	}
	errs = append(errs, res.unreachedErrors()...)
	if len(errs) > 0 {
		return changed, fmt.Errorf("console HTTPRoute %s/%s: %s", ns, name, strings.Join(errs, "; "))
	}
	return changed, nil
}

// writeTenantRoute creates the route, or copies the desired spec and labels
// onto the live one (preserving resourceVersion + any operator-added
// annotations), in the cluster of one region.
func writeTenantRoute(ctx context.Context, c client.Client, desired *unstructured.Unstructured) (bool, error) {
	ns, name := desired.GetNamespace(), desired.GetName()
	current := unstructured.Unstructured{}
	current.SetGroupVersionKind(httpRouteGVK)
	if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &current); err != nil {
		if !apierrors.IsNotFound(err) {
			return false, fmt.Errorf("get HTTPRoute %s/%s: %w", ns, name, err)
		}
		if err := c.Create(ctx, desired.DeepCopy()); err != nil {
			if apierrors.IsAlreadyExists(err) {
				// Race: another reconcile created it between Get
				// and Create. Re-Get + Update on next pass.
				return true, nil
			}
			return false, fmt.Errorf("create HTTPRoute %s/%s: %w", ns, name, err)
		}
		return true, nil
	}
	current.Object["spec"] = desired.Object["spec"]
	current.SetLabels(desired.GetLabels())
	if err := c.Update(ctx, &current); err != nil {
		return false, fmt.Errorf("update HTTPRoute %s/%s: %w", ns, name, err)
	}
	return true, nil
}

// legacyConsoleRouteName is the name catalyst-api gave the console route of a
// host until CTL-204: catalyst-ui-<subdomain>-<parent-dashed>, the org zone
// dashed, where this controller dashes the console host.
func legacyConsoleRouteName(subdomain, parentDomain string) string {
	return "catalyst-ui-" + strings.ToLower(strings.TrimSpace(subdomain)) + "-" + dnsDashed(strings.ToLower(parentDomain))
}

// deleteRouteNamed deletes one HTTPRoute; absent is success.
func deleteRouteNamed(ctx context.Context, c client.Client, ns, name string) (bool, error) {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(httpRouteGVK)
	obj.SetNamespace(ns)
	obj.SetName(name)
	if err := c.Delete(ctx, obj); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("delete HTTPRoute %s/%s: %w", ns, name, err)
	}
	return true, nil
}

// teardownConsoleRoutes deletes, in every region, both routes of the console
// host of the names: this controller's and catalyst-api's former one. The TLS
// step calls it for the Organization's former host.
func (r *Reconciler) teardownConsoleRoutes(ctx context.Context, org *orgapi.Organization, names orgConsoleTLSNames) error {
	ns := r.consoleRouteNamespace()
	res := r.consoleRegionTargets(ctx)
	var errs []string
	for _, tgt := range res.Targets {
		for _, name := range []string{"catalyst-ui-" + dnsDashed("console."+names.Slug+"."+names.ParentDomain), legacyConsoleRouteName(names.Slug, names.ParentDomain)} {
			if _, err := deleteRouteNamed(ctx, tgt.Client, ns, name); err != nil {
				errs = append(errs, fmt.Sprintf("region %q: %s", tgt.Region, err))
			}
		}
	}
	errs = append(errs, res.unreachedErrors()...)
	if len(errs) > 0 {
		return fmt.Errorf("routes of the former host of %s: %s", org.Name, strings.Join(errs, "; "))
	}
	return nil
}

// tenantRouteNameNS computes the deterministic (namespace, name) of the
// per-Org console HTTPRoute the up-path renders, so the teardown targets
// exactly what reconcileTenantRoute created. Returns ok=false when the Org
// has no pool parentDomain (the feature was never engaged → nothing to
// remove). Kept in lockstep with the up-path derivation:
//
//	host = console.<subdomain>.<parentDomain>; name = catalyst-ui-<host-dashed>;
//	ns   = consoleRouteNamespace (catalyst-system).
func (r *Reconciler) tenantRouteNameNS(org *orgapi.Organization) (ns, name string, ok bool) {
	parentDomain := strings.TrimSpace(org.Spec.TenantPublic.ParentDomain)
	if parentDomain == "" {
		return "", "", false
	}
	subdomain := strings.TrimSpace(org.Spec.TenantPublic.Subdomain)
	if subdomain == "" {
		subdomain = org.Spec.Slug
	}
	hostname := fmt.Sprintf("console.%s.%s", subdomain, parentDomain)
	return r.consoleRouteNamespace(), "catalyst-ui-" + dnsDashed(hostname), true
}

// teardownTenantRoute deletes the per-Org console HTTPRoute on Org delete.
// The route lands in catalyst-system (NOT the Org's `<slug>` namespace), so
// neither the Flux `<slug>`-namespace prune nor a same-namespace ownerRef
// reaps it — it leaks unless explicitly removed (#4459). Returns (changed,
// err); changed=true iff a route was actually deleted. No-op when the Org
// had no pool parentDomain. Absent-as-success → idempotent on a re-run.
//
// CTL-204 — in EVERY region the route was written into, and both names of the
// console host: this controller's and the one catalyst-api gave it before
// CTL-204 (also for an internal Organization, whose route only catalyst-api
// wrote).
func (r *Reconciler) teardownTenantRoute(ctx context.Context, org *orgapi.Organization) (bool, error) {
	ns, name, ok := r.tenantRouteNameNS(org)
	names, hasHost := orgConsoleTLSNamesForOrg(org)
	if !ok && !hasHost {
		return false, nil
	}
	var routeNames []string
	if ok {
		routeNames = append(routeNames, name)
	}
	if hasHost {
		routeNames = append(routeNames, legacyConsoleRouteName(names.Slug, names.ParentDomain))
	}
	ns = r.consoleRouteNamespace()
	res := r.consoleRegionTargets(ctx)
	changed := false
	var errs []string
	for _, tgt := range res.Targets {
		for _, n := range routeNames {
			gone, err := deleteRouteNamed(ctx, tgt.Client, ns, n)
			changed = changed || gone
			if err != nil {
				errs = append(errs, fmt.Sprintf("region %q: %s", tgt.Region, err))
			}
		}
		reaped, err := r.reapLabelledRoutes(ctx, tgt.Client, org, ns, routeNames)
		changed = changed || reaped
		if err != nil {
			errs = append(errs, fmt.Sprintf("region %q: %s", tgt.Region, err))
		}
	}
	errs = append(errs, res.unreachedErrors()...)
	if len(errs) > 0 {
		return changed, fmt.Errorf("remove console HTTPRoute of %s: %s", org.Name, strings.Join(errs, "; "))
	}
	return changed, nil
}

// reapLabelledRoutes deletes, in one region, every route labelled with the
// Organization that is not one of the names already deleted.
//
// #5848 (UAT row R17) — ALSO reap by Org label, not only by the names this
// controller derives. A route another producer named differently is invisible
// to a name-targeted delete. The R17 walk saw precisely that: the Org CR,
// namespace, HelmReleases and Certificates all reaped cleanly while an
// HTTPRoute stayed behind, still carrying the deleted Org's hostname and still
// DNS-backed.
//
// The label is the durable identity: this controller stamps
// `openova.io/organization: <slug>` (see the create path above), whereas the
// NAME is a derivation each producer is free to choose.
//
// Scope is deliberately narrow: this namespace, this Org's slug. It cannot
// touch another Org's routes, and an empty slug short-circuits rather than
// selecting `openova.io/organization=""` (which would match nothing useful
// and is a shape worth refusing outright).
func (r *Reconciler) reapLabelledRoutes(ctx context.Context, c client.Client, org *orgapi.Organization, ns string, done []string) (bool, error) {
	slug := strings.TrimSpace(org.Spec.Slug)
	if slug == "" {
		return false, nil
	}
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(httpRouteListGVK)
	if err := c.List(ctx, list,
		client.InNamespace(ns),
		client.MatchingLabels{"openova.io/organization": slug},
	); err != nil {
		return false, fmt.Errorf("list HTTPRoutes for org %q in %s: %w", slug, ns, err)
	}
	changed := false
	for i := range list.Items {
		item := &list.Items[i]
		if slices.Contains(done, item.GetName()) {
			continue // already handled above
		}
		if err := c.Delete(ctx, item); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return changed, fmt.Errorf("delete orphaned HTTPRoute %s/%s: %w", ns, item.GetName(), err)
		}
		r.Log.Info("reaped orphaned per-Org HTTPRoute missed by name-targeted teardown",
			"organization", org.Name, "namespace", ns, "route", item.GetName())
		changed = true
	}
	return changed, nil
}
