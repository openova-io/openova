package handler

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// sovereignSelf is the Sovereign object of these tests with the catalogue choices given.
func sovereignSelf(choices ...map[string]interface{}) *unstructured.Unstructured {
	caps := make([]interface{}, 0, len(choices))
	for _, c := range choices {
		caps = append(caps, c)
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "catalyst.openova.io/v1alpha1",
		"kind":       "Sovereign",
		"metadata":   map[string]interface{}{"name": "sovereign-self"},
		"spec": map[string]interface{}{
			"fqdn":    "t01.omani.works",
			"catalog": map[string]interface{}{"capabilities": caps},
		},
	}}
}

func refusalOf(t *testing.T, rec interface{ Bytes() []byte }) (code, message string) {
	t.Helper()
	var resp struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(rec.Bytes(), &resp)
	return resp.Code, resp.Message
}

// TestCreateInstance_SovereignCatalogFixesTheChoice — the install route reads the catalogue choices from the
// Sovereign object: object-storage fixed to bp-object-bucket refuses an Organization's request for the other
// implementation with the fixed reason, and nothing is written.
func TestCreateInstance_SovereignCatalogFixesTheChoice(t *testing.T) {
	_, post, apps := newCapabilityTestHandler(t, sovereignSelf(map[string]interface{}{
		"name": "object-storage", "offered": []interface{}{"bp-object-bucket"}, "default": "bp-object-bucket", "organizationChoice": "fixed",
	}))
	rec := post(`[{"capability":"object-storage","alias":"objects","implementation":"bp-object-bucket-managed"}]`)
	code, message := refusalOf(t, rec.Body)
	if rec.Code != http.StatusUnprocessableEntity || code != "implementation-not-offered" || !strings.Contains(message, "fixed to bp-object-bucket on this Sovereign") {
		t.Fatalf("got %d %q %q, want 422 implementation-not-offered with the fixed reason", rec.Code, code, message)
	}
	if got := apps(); len(got) != 0 {
		t.Fatalf("a refused request wrote Applications %v", got)
	}
}

// TestCreateInstance_SovereignCatalogNarrowsTheDefault — a Sovereign that offers only the cloud bucket (not
// available on this test cloud) leaves no implementation to resolve: the request that names none is refused,
// where without the Sovereign's choice it resolves to the in-cluster bucket (TestCreateInstance_CapabilityBackingCreate).
func TestCreateInstance_SovereignCatalogNarrowsTheDefault(t *testing.T) {
	_, post, apps := newCapabilityTestHandler(t, sovereignSelf(map[string]interface{}{
		"name": "object-storage", "offered": []interface{}{"bp-object-bucket-managed"}, "default": "bp-object-bucket-managed", "organizationChoice": "allowed",
	}))
	rec := post(`[{"capability":"object-storage","alias":"objects"}]`)
	code, message := refusalOf(t, rec.Body)
	if rec.Code != http.StatusUnprocessableEntity || code != "implementation-not-offered" || !strings.Contains(message, "no implementation available") {
		t.Fatalf("got %d %q %q, want 422 implementation-not-offered: no implementation available", rec.Code, code, message)
	}
	if got := apps(); len(got) != 0 {
		t.Fatalf("a refused request wrote Applications %v", got)
	}
}
