// BSS-605 — a Blueprint that is not offered in the catalog but runs on this
// Sovereign has a row in GET /api/v1/sovereign/apps.
//
// The defect: bp-chargeback is unlisted and not in the embedded bootstrap
// kit, so the list had no row for it although its HelmRelease was Ready. The
// console's menu entry "Chargeback" leads to /apps/bp-chargeback/dashboard,
// which opens what this list names, so it answered that no such Blueprint is
// available on this Sovereign.
package handler

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/catalog"
)

const unlistedRunningID = "bp-chargeback"

// requireUnlistedOutsideKit fails when the embedded catalogue no longer has
// the shape these tests are about.
func requireUnlistedOutsideKit(t *testing.T) {
	t.Helper()
	bp, ok := catalog.BlueprintByID(unlistedRunningID)
	if !ok || bp.Visibility != catalog.VisibilityUnlisted {
		t.Fatalf("%s must be an unlisted Blueprint of the embedded catalogue for this test to mean anything", unlistedRunningID)
	}
	kit, err := catalog.BootstrapKit()
	if err != nil {
		t.Fatalf("bootstrap kit: %v", err)
	}
	for _, b := range kit {
		if b.ID == unlistedRunningID {
			t.Fatalf("%s is in the embedded bootstrap kit; this test needs one that is not", unlistedRunningID)
		}
	}
}

// chargebackHR is the HelmRelease of the bootstrap-kit slot: the object is
// bp-chargeback, the release and its namespace are chargeback.
func chargebackHR(ready string) *unstructured.Unstructured {
	u := makeHR(unlistedRunningID, "flux-system", ready)
	_ = unstructured.SetNestedField(u.Object, "chargeback", "spec", "releaseName")
	_ = unstructured.SetNestedField(u.Object, "chargeback", "spec", "targetNamespace")
	return u
}

func TestSovereignApps_UnlistedBlueprintThatRunsHasARowToOpen(t *testing.T) {
	requireUnlistedOutsideKit(t)
	h := newSovereignHandler(t, nil, []runtime.Object{
		chargebackHR("True"),
		makeHTTPRoute("chargeback", "chargeback", []string{"chargeback.sovereign.example"}),
		makeBlueprintCR(unlistedRunningID, "9.9.9"),
	})
	rows := 0
	for _, a := range sovereignAppsOf(t, h) {
		if a.ID != unlistedRunningID {
			continue
		}
		rows++
		if a.Instance || a.BootstrapKit || a.Status != "installed" {
			t.Errorf("row = instance %v, bootstrapKit %v, status %q; want a Blueprint row with status installed", a.Instance, a.BootstrapKit, a.Status)
		}
		if a.ExternalURL != "https://chargeback.sovereign.example" {
			t.Errorf("externalURL = %q; want the address of its route", a.ExternalURL)
		}
		if a.Class != "platform-component" {
			t.Errorf("class = %q; want platform-component, by which the Apps page tells platform rows", a.Class)
		}
		if a.Version != "9.9.9" {
			t.Errorf("version = %q; want the Blueprint CR's 9.9.9", a.Version)
		}
	}
	if rows != 1 {
		t.Fatalf("%d rows for the running %s; want exactly 1", rows, unlistedRunningID)
	}
}

func TestSovereignApps_UnlistedBlueprintStillComingUpIsInstalling(t *testing.T) {
	requireUnlistedOutsideKit(t)
	h := newSovereignHandler(t, nil, []runtime.Object{chargebackHR("False")})
	if got := sovereignAppsRows(t, h)[unlistedRunningID].Status; got != "installing" {
		t.Fatalf("status = %q; want installing", got)
	}
}

// An unlisted Blueprint is not offered: without its HelmRelease no row says
// "available". The listed neighbour proves that the list itself is served.
func TestSovereignApps_UnlistedBlueprintThatDoesNotRunHasNoRow(t *testing.T) {
	requireUnlistedOutsideKit(t)
	embeddedListedVersion(t, "bp-wordpress-tenant")
	rows := sovereignAppsRows(t, newSovereignHandler(t, nil, []runtime.Object{
		makeBlueprintCR(unlistedRunningID, "9.9.9"),
	}))
	if got := rows["bp-wordpress-tenant"].Status; got != "available" {
		t.Errorf("listed bp-wordpress-tenant status = %q; want available", got)
	}
	for id := range rows {
		if bp, ok := catalog.BlueprintByID(id); ok && bp.Visibility != catalog.VisibilityListed && !rows[id].BootstrapKit {
			t.Errorf("%s (%s) has a row with status %q but nothing of it runs", id, bp.Visibility, rows[id].Status)
		}
	}
}

// One running instance is one card: a HelmRelease an Application CR has
// adopted is that Application's card and gets no second row.
func TestSovereignApps_UnlistedBlueprintAdoptedByAnApplicationHasOneCard(t *testing.T) {
	requireUnlistedOutsideKit(t)
	app := makeBlueprintApplication("billing", "flux-system", "acme-prod", unlistedRunningID)
	_ = unstructured.SetNestedField(app.Object, unlistedRunningID, "spec", "helmRelease", "name")
	apps := sovereignAppsOf(t, newSovereignHandler(t, nil, []runtime.Object{chargebackHR("True"), app}))
	cards := 0
	for _, a := range apps {
		if a.ID == unlistedRunningID {
			t.Errorf("a second row for the adopted %s", unlistedRunningID)
		}
		if a.Instance && a.ID == "billing" {
			cards++
		}
	}
	if cards != 1 {
		t.Fatalf("%d cards for the Application; want 1", cards)
	}
}
