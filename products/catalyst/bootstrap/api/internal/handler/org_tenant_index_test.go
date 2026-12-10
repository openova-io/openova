package handler

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// orgCR builds a minimal Organization CR unstructured with the fields the
// registry reconcile reads (slug, tenantPublic.{parentDomain,subdomain}, and
// the openova.io/tenant-id label).
func orgCR(slug, parentDomain, subdomain, tenantID string) *unstructured.Unstructured {
	spec := map[string]any{"slug": slug}
	if parentDomain != "" {
		tp := map[string]any{"parentDomain": parentDomain}
		if subdomain != "" {
			tp["subdomain"] = subdomain
		}
		spec["tenantPublic"] = tp
	}
	meta := map[string]any{"name": slug}
	if tenantID != "" {
		meta["labels"] = map[string]any{"openova.io/tenant-id": tenantID}
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "orgs.openova.io/v1",
		"kind":       "Organization",
		"metadata":   meta,
		"spec":       spec,
	}}
}

// newRegistryReconcileHandler wires a Handler with an empty tenant registry +
// org-tenant OTECHFQDN + a fake dynamic client seeded with the supplied Org CRs.
func newRegistryReconcileHandler(t *testing.T, orgs ...*unstructured.Unstructured) (*Handler, *TenantIndex) {
	t.Helper()
	dir := t.TempDir()
	registry, err := newTestTenantIndex(dir)
	if err != nil {
		t.Fatalf("tenant registry: %v", err)
	}
	h := &Handler{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	h.SetTenantIndex(registry)
	h.SetOrganizationDeps(OrganizationDeps{OTECHFQDN: "omantel.biz"})

	scheme := runtime.NewScheme()
	gvrToList := map[schema.GroupVersionResource]string{
		organizationGVR(): "OrganizationList",
	}
	seed := make([]runtime.Object, 0, len(orgs))
	for _, o := range orgs {
		seed = append(seed, o)
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, gvrToList, seed...)
	h.SetSovereignDepsFactory(func() (*sovereignDeps, error) {
		return &sovereignDeps{core: nil, dyn: dyn}, nil
	})
	return h, registry
}

// TestReconcileOrgConsolesOnce_RegistersFunnelOrg is the #4179 criterion-4d
// binary DoD at the unit level: a marketplace-funnel Org CR (pool parentDomain,
// no BSS-pipeline run) gets its console host registered as tenant_kind=org —
// the exact row /auth/org-handover → resolveOrgScope needs to ACCEPT the
// session. A single-domain Org in the same list is correctly skipped.
func TestReconcileOrgConsolesOnce_RegistersFunnelOrg(t *testing.T) {
	h, registry := newRegistryReconcileHandler(t,
		orgCR("funnelorg", "omani.works", "", "tnt-funnel"),
		orgCR("legacyorg", "", "", "tnt-legacy"), // no pool parent → skipped
	)

	h.ReconcileOrgConsolesOnce(context.Background())

	got, ok := registry.Get("console.funnelorg.omani.works")
	if !ok {
		t.Fatal("funnel Org console host was not registered")
	}
	if got.TenantKind != store.TenantKindOrg {
		t.Errorf("kind: want org got %q", got.TenantKind)
	}
	if got.TenantID != "tnt-funnel" {
		t.Errorf("tenant_id: want tnt-funnel got %q", got.TenantID)
	}
	// resolveOrgScope keys off the host + tenant_kind=org; assert the single-
	// domain Org produced no console.legacyorg.* row.
	for _, r := range registry.List() {
		if r.OrganizationNamespace == "legacyorg" {
			t.Errorf("single-domain Org should not be registered: %+v", r)
		}
	}
}

// TestReconcileOrgConsolesOnce_Idempotent asserts a second pass over the same
// Org CRs is a no-op (the row is unchanged), so the steady-state ticker never
// churns the flat file.
func TestReconcileOrgConsolesOnce_Idempotent(t *testing.T) {
	h, registry := newRegistryReconcileHandler(t,
		orgCR("acme", "omani.works", "", "tnt-1"),
	)
	h.ReconcileOrgConsolesOnce(context.Background())
	first, ok := registry.Get("console.acme.omani.works")
	if !ok {
		t.Fatal("first pass did not register the Org")
	}
	h.ReconcileOrgConsolesOnce(context.Background())
	second, ok := registry.Get("console.acme.omani.works")
	if !ok {
		t.Fatal("second pass dropped the Org")
	}
	if first != second {
		t.Errorf("idempotency: row changed across passes\nfirst=%+v\nsecond=%+v", first, second)
	}
}

// TestEnsureOrgConsoleKnown is the #3376 terminal-step race fix at the
// unit level: a fresh funnel Org's row is NOT yet in the registry (the periodic
// reconcile tick has not fired), but its Organization CR exists. An on-demand
// sync for the exact console host must resolve + register it immediately so the
// very next resolveOrgScope ACCEPTS the org-handover.
func TestEnsureOrgConsoleKnown(t *testing.T) {
	t.Run("on-demand registers the matching host", func(t *testing.T) {
		h, registry := newRegistryReconcileHandler(t,
			orgCR("funnelorg", "omani.works", "", "tnt-funnel"),
			orgCR("other", "omani.rest", "", "tnt-other"),
		)
		// Registry starts empty (no periodic tick has run).
		if n := len(registry.List()); n != 0 {
			t.Fatalf("registry should start empty, has %d", n)
		}

		if !h.tenants.Ensure(context.Background(), "console.funnelorg.omani.works", h.tenantSources(), h.log) {
			t.Fatal("Ensure should have registered the funnel Org host")
		}
		got, ok := registry.Get("console.funnelorg.omani.works")
		if !ok {
			t.Fatal("funnel Org host not in registry after on-demand sync")
		}
		if got.TenantKind != store.TenantKindOrg || got.TenantID != "tnt-funnel" {
			t.Errorf("unexpected row: %+v", got)
		}
		// The rebuild is wholesale: every listed Organization is indexed in
		// the same pass, the unrelated one included.
		if _, ok := registry.Get("console.other.omani.rest"); !ok {
			t.Error("the on-demand rebuild should index every listed Organization")
		}
	})

	t.Run("already-registered host is a fast no-op true", func(t *testing.T) {
		h, registry := newRegistryReconcileHandler(t,
			orgCR("acme", "omani.works", "", "tnt-1"),
		)
		if err := seedIndex(registry, store.TenantRegistration{
			Host: "console.acme.omani.works", TenantID: "tnt-1", TenantKind: store.TenantKindOrg,
		}); err != nil {
			t.Fatalf("seed put: %v", err)
		}
		if !h.tenants.Ensure(context.Background(), "console.acme.omani.works", h.tenantSources(), h.log) {
			t.Fatal("already-registered host should return true")
		}
	})

	t.Run("no matching Org CR → false (caller refuses)", func(t *testing.T) {
		h, _ := newRegistryReconcileHandler(t,
			orgCR("acme", "omani.works", "", "tnt-1"),
		)
		if h.tenants.Ensure(context.Background(), "console.ghost.omani.works", h.tenantSources(), h.log) {
			t.Fatal("a host with no Organization CR must NOT register")
		}
	})

	t.Run("no dynamic client → false, no panic", func(t *testing.T) {
		dir := t.TempDir()
		registry, err := newTestTenantIndex(dir)
		if err != nil {
			t.Fatalf("tenant registry: %v", err)
		}
		h := &Handler{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
		h.SetTenantIndex(registry)
		h.SetSovereignDepsFactory(func() (*sovereignDeps, error) {
			return &sovereignDeps{core: nil, dyn: nil}, nil
		})
		if h.tenants.Ensure(context.Background(), "console.acme.omani.works", h.tenantSources(), h.log) {
			t.Fatal("out-of-cluster ensure must return false")
		}
	})
}

// TestReconcileOrgConsolesOnce_NoDynamicClientIsNoop confirms the out-of-
// cluster / CI degrade path: no dynamic client → no crash, registry untouched.
func TestReconcileOrgConsolesOnce_NoDynamicClientIsNoop(t *testing.T) {
	dir := t.TempDir()
	registry, err := newTestTenantIndex(dir)
	if err != nil {
		t.Fatalf("tenant registry: %v", err)
	}
	h := &Handler{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	h.SetTenantIndex(registry)
	h.SetSovereignDepsFactory(func() (*sovereignDeps, error) {
		return &sovereignDeps{core: nil, dyn: nil}, nil
	})
	// Must not panic; registry stays empty.
	h.ReconcileOrgConsolesOnce(context.Background())
	if n := len(registry.List()); n != 0 {
		t.Errorf("registry should be empty, has %d rows", n)
	}
}
