// fleet_treemap_test.go — the answer of the fleet treemap over HTTP. Its
// values are tested in internal/treemap.
package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/treemap"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/treemap/treemaptest"
)

func TestHandleFleetTreemapValidatesSizeBy(t *testing.T) {
	h := &Handler{}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/fleet/treemap?size_by=carbohydrates", nil)
	w := httptest.NewRecorder()
	h.HandleFleetTreemap(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status=%d want 400", w.Code)
	}
	// writeJSON enrichErrorBody adds a numeric status field, so the
	// body is heterogeneous — decode into map[string]any.
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if errStr, _ := body["error"].(string); !strings.Contains(errStr, "invalid-size-by") {
		t.Fatalf("error token = %q (body=%+v)", errStr, body)
	}
}

func TestHandleFleetTreemapValidatesColorBy(t *testing.T) {
	h := &Handler{}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/fleet/treemap?color_by=mood", nil)
	w := httptest.NewRecorder()
	h.HandleFleetTreemap(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status=%d want 400", w.Code)
	}
}

func TestHandleFleetTreemapEmptyFleet(t *testing.T) {
	// No deployments registered → collectFleetSovereigns returns empty
	// → response is a well-shaped empty envelope (not a 500).
	h := &Handler{}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/fleet/treemap", nil)
	w := httptest.NewRecorder()
	h.HandleFleetTreemap(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d want 200", w.Code)
	}
	var body treemap.FleetResponse
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.TotalCount != 0 || len(body.Items) != 0 {
		t.Fatalf("expected empty envelope, got %+v", body)
	}
}

// TestHandleFleetTreemapCatalystOwnerReturns200 — end-to-end regression
// for the Wave 30 401. With a `catalyst-owner` realm role on the
// request claims, the handler MUST return 200 (well-shaped envelope),
// NOT 401/403.
func TestHandleFleetTreemapCatalystOwnerReturns200(t *testing.T) {
	h := &Handler{}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/fleet/treemap", nil)
	ctx := context.WithValue(req.Context(), auth.ClaimsKey, &auth.Claims{
		Email:       "owner@openova.io",
		Sub:         "test-owner-sub",
		RealmAccess: auth.RealmAccess{Roles: []string{"catalyst-owner"}},
	})
	w := httptest.NewRecorder()
	h.HandleFleetTreemap(w, req.WithContext(ctx))
	if w.Code != http.StatusOK {
		t.Fatalf("catalyst-owner status=%d want 200 (body=%s)", w.Code, w.Body.String())
	}
	var body treemap.FleetResponse
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	// Empty fleet → well-shaped empty envelope (not nil items).
	if body.Items == nil {
		t.Fatalf("items must be non-nil even for empty fleet; got %+v", body)
	}
}

// TestHandleFleetTreemapUnprivilegedReturns403 — locks in that
// callers without Sovereign-owner / -admin tier OR an equivalent
// realm role are denied with 403 (not 200).
func TestHandleFleetTreemapUnprivilegedReturns403(t *testing.T) {
	h := &Handler{}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/fleet/treemap", nil)
	ctx := context.WithValue(req.Context(), auth.ClaimsKey, &auth.Claims{
		Email:       "viewer@openova.io",
		Sub:         "test-viewer-sub",
		Tier:        "viewer",
		RealmAccess: auth.RealmAccess{Roles: []string{"openova-user"}},
	})
	w := httptest.NewRecorder()
	h.HandleFleetTreemap(w, req.WithContext(ctx))
	if w.Code != http.StatusForbidden {
		t.Fatalf("viewer status=%d want 403 (body=%s)", w.Code, w.Body.String())
	}
}

/* ── #5613 — Organization layer ───────────────────────────────────── */

// TestHandleFleetTreemapOrganizationLayer — the falsifiable end-to-end
// proof for #5613. Builds a fake fleet with ONE Sovereign whose live
// estate holds:
//
//	(a) a customer namespace ("uatco") carrying the
//	    openova.io/organization label with a WordPress-shaped pod, and
//	(b) an infra namespace ("kube-system", in defaultInfraNamespaces)
//	    with no Org label, holding a coredns-shaped pod.
//
// Before the fix, HandleFleetTreemap ignored `layers`/`group_by`
// entirely and always returned ONE item — the Sovereign itself —
// regardless of the query string, exactly matching the issue's repro
// (`{"items":[{...1 Sovereign...}],"total_count":1}`). This test MUST
// FAIL against that pre-fix behaviour and PASS against the fix; see the
// session report for the before/after `go test` run proving
// falsifiability (temporarily reverting fleet_treemap.go's handler
// change).
func TestHandleFleetTreemapOrganizationLayer(t *testing.T) {
	h := newDashHandlerWithCache(t, "hw292dep",
		treemaptest.NamespaceOrg("uatco", "uatco"),
		treemaptest.NamespaceOrg("kube-system", ""), // infra namespace, no org label
		treemaptest.PodOnNode("uatco", "wordpress-1", "wordpress", ""),
		treemaptest.PodOnNode("kube-system", "coredns-1", "coredns", ""),
	)
	dep := &Deployment{
		ID:        "hw292dep",
		Status:    "ready",
		Request:   provisioner.Request{SovereignFQDN: "hw292.omani.works"},
		StartedAt: time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC),
	}
	h.deployments.Store(dep.ID, dep)

	for _, qs := range []string{
		"layers=organization",
		"layers=organization,kind",
		"group_by=organization",
	} {
		t.Run(qs, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/fleet/treemap?"+qs, nil)
			w := httptest.NewRecorder()
			h.HandleFleetTreemap(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("status=%d want 200 (body=%s)", w.Code, w.Body.String())
			}
			var body treemap.FleetResponse
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			// THE #5613 assertion: NOT the pre-fix single-Sovereign
			// total_count:1 shape. Customer estate must separate from
			// platform overhead.
			if body.TotalCount < 2 {
				t.Fatalf("organization layer must separate customer estate from platform overhead: got total_count=%d items=%+v (this is the exact pre-fix #5613 repro shape: one Sovereign item, total_count:1)", body.TotalCount, body.Items)
			}
			names := map[string]bool{}
			for _, it := range body.Items {
				names[it.Name] = true
			}
			if !names["uatco"] {
				t.Errorf("expected a customer Org item named 'uatco'; got %+v", body.Items)
			}
			if !names["Platform overhead"] {
				t.Errorf("expected a 'Platform overhead' item; got %+v", body.Items)
			}
		})
	}
}

// TestHandleFleetTreemapDefaultLayerUnchanged — no `layers`/`group_by`
// param must keep the pre-#5613 single-row-per-Sovereign behaviour
// (backward compatibility for every existing caller).
func TestHandleFleetTreemapDefaultLayerUnchanged(t *testing.T) {
	h := newDashHandlerWithCache(t, "hw292dep",
		treemaptest.NamespaceOrg("uatco", "uatco"),
		treemaptest.PodOnNode("uatco", "wordpress-1", "wordpress", ""),
	)
	dep := &Deployment{
		ID:      "hw292dep",
		Status:  "ready",
		Request: provisioner.Request{SovereignFQDN: "hw292.omani.works"},
	}
	h.deployments.Store(dep.ID, dep)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/fleet/treemap", nil)
	w := httptest.NewRecorder()
	h.HandleFleetTreemap(w, req)
	var body treemap.FleetResponse
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.TotalCount != 1 || len(body.Items) != 1 || body.Items[0].Name != "hw292.omani.works" {
		t.Fatalf("default (no layers param) must stay the single Sovereign row; got %+v", body)
	}
}
