package handler

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/planstorage"
)

// planHasLeft gives the Organization acme a counted quota with 25Gi left, and
// the Sovereign the Blueprint of a website.
func planHasLeft(t *testing.T, client dynamic.Interface) {
	t.Helper()
	q := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ResourceQuota", "metadata": map[string]any{"name": planstorage.QuotaName, "namespace": "acme"},
		"spec":   map[string]any{"hard": map[string]any{"requests.storage": "84Gi"}},
		"status": map[string]any{"used": map[string]any{"requests.storage": "59Gi"}},
	}}
	if _, err := client.Resource(blueprintCRGVR()).Get(context.Background(), "bp-wordpress-tenant", metav1.GetOptions{}); apierrors.IsNotFound(err) {
		if _, err := client.Resource(blueprintCRGVR()).Create(context.Background(), refTestBlueprintAt("1.2.3", "bp-wordpress-tenant"), metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := client.Resource(schema.GroupVersionResource{Version: "v1", Resource: "resourcequotas"}).Namespace("acme").Create(context.Background(), q, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func websiteOf(size string) map[string]interface{} {
	return map[string]interface{}{"domain": "shop.acme.com", "database": map[string]interface{}{"cluster": map[string]interface{}{"storageSize": size}}}
}

func websiteBlueprint() *CatalogBlueprint {
	bp := openWordpressBlueprint()
	bp.Name = "bp-wordpress-tenant"
	return bp
}

func wantStorageRefused(t *testing.T, door string, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "plan-storage-exceeded") || !strings.Contains(rec.Body.String(), "your plan has 25Gi left") {
		t.Fatalf("%s: %d %s; want 400 plan-storage-exceeded naming the 25Gi left", door, rec.Code, rec.Body.String())
	}
}

// Every door that orders a website's storage answers before anything is
// written (SVC-672); a size that fits passes each of them.
func TestInstallAndPreviewRefuseStorageThePlanDoesNotHave(t *testing.T) {
	h, client, sim, base := intentFixture(t, false)
	h.SetCatalogClient(newFakeCatalog(websiteBlueprint()))
	planHasLeft(t, client)
	order := installWP
	order.BlueprintRef.Name = "bp-wordpress-tenant"
	order.Parameters = websiteOf("40Gi")
	wantStorageRefused(t, "install", intentRequest(h, http.MethodPost, base, order, nil))
	wantStorageRefused(t, "preview", intentRequest(h, http.MethodPost, base+"/preview", order, nil))
	if n := len(sim.Commits()); n != 0 {
		t.Fatalf("the refused install made %d commits; want none", n)
	}
	order.Parameters = websiteOf("25Gi")
	if rec := intentRequest(h, http.MethodPost, base+"/preview", order, nil); rec.Code != http.StatusOK {
		t.Fatalf("preview of a size that fits: %d %s", rec.Code, rec.Body.String())
	}
	if rec := intentRequest(h, http.MethodPost, base, order, nil); rec.Code != http.StatusCreated {
		t.Fatalf("install of a size that fits: %d %s", rec.Code, rec.Body.String())
	}
}

func TestUpdateAndItsPreviewRefuseStorageThePlanDoesNotHave(t *testing.T) {
	h, client, sim, base := intentFixture(t, false)
	h.SetCatalogClient(newFakeCatalog(websiteBlueprint()))
	planHasLeft(t, client)
	apps := client.Resource(ApplicationGVR()).Namespace("acme")
	cur, err := apps.Get(context.Background(), "wp-prod", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedField(cur.Object, "bp-wordpress-tenant", "spec", "blueprintRef", "name")
	if _, err := apps.Update(context.Background(), cur, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	larger := applicationUpdateRequest{Parameters: websiteOf("40Gi")}
	wantStorageRefused(t, "update", intentRequest(h, http.MethodPut, base+"/wp-prod?namespace=acme", larger, nil))
	wantStorageRefused(t, "preview of an update", intentRequest(h, http.MethodPost, base+"/wp-prod/topology/preview?namespace=acme", larger, nil))
	if n := len(sim.Commits()); n != 0 {
		t.Fatalf("the refused update made %d commits; want none", n)
	}
	if rec := intentRequest(h, http.MethodPut, base+"/wp-prod?namespace=acme", applicationUpdateRequest{Parameters: websiteOf("25Gi")}, nil); rec.Code != http.StatusOK {
		t.Fatalf("update to a size that fits: %d %s", rec.Code, rec.Body.String())
	}
}

func TestCreateInstanceRefusesStorageThePlanDoesNotHave(t *testing.T) {
	h, dyn := newTestHandlerWithEndpoint(t, refTestBlueprint("bp-wordpress-tenant"))
	h.SetCatalogClient(newFakeCatalog(taking(fakeBlueprintInCatalog("bp-wordpress-tenant", []map[string]interface{}{}, true, []string{"singleton"}).byKey["bp-wordpress-tenant@1.0.0"], "database")))
	planHasLeft(t, dyn)
	create := func(size string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/catalyst/v1/apps/instances", bytes.NewReader([]byte(
			`{"blueprint":"bp-wordpress-tenant","org":"acme","name":"shop","topology":"singleton","values":{"database":{"cluster":{"storageSize":"`+size+`"}}}}`)))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		newTestRouter(h).ServeHTTP(rec, req)
		return rec
	}
	wantStorageRefused(t, "create instance", create("40Gi"))
	if rec := create("25Gi"); rec.Code >= http.StatusBadRequest {
		t.Fatalf("create of a size that fits: %d %s", rec.Code, rec.Body.String())
	}
}
