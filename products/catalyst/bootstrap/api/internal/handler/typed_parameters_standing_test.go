package handler

import (
	"net/http"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// A standing Application holds values its Blueprint does not name: the platform
// wrote them. The edit route and the two previews take each one back as it is
// stored, and refuse a new one, a changed one, and one that stood under another
// Blueprint.
func TestStandingApplication_UnchangedValuesPassAndOthersAreRefused(t *testing.T) {
	const app = "/applications/wp-prod"
	gateway := func(host string) map[string]interface{} { return map[string]interface{}{"host": host} }
	with := func(extra map[string]interface{}) map[string]interface{} {
		params := map[string]interface{}{"domain": "shop.acme.com", "replicas": float64(2)}
		for k, v := range extra {
			params[k] = v
		}
		return params
	}
	sameVersion := &applicationBlueprintRef{Name: "bp-wordpress", Version: "1.2.3"}
	for _, route := range []struct {
		name, method, path string
		body               func(map[string]interface{}) any
	}{
		{"edit", http.MethodPut, app + "?namespace=acme", func(p map[string]interface{}) any {
			return applicationUpdateRequest{Parameters: p}
		}},
		{"edit with a version", http.MethodPut, app + "?namespace=acme", func(p map[string]interface{}) any {
			return applicationUpdateRequest{Parameters: p, BlueprintRef: sameVersion}
		}},
		{"topology preview", http.MethodPost, app + "/topology/preview?namespace=acme", func(p map[string]interface{}) any {
			return applicationChangePreviewRequest{Parameters: p}
		}},
		{"upgrade preview", http.MethodPost, app + "/upgrade/preview?namespace=acme&targetVersion=1.2.3", func(p map[string]interface{}) any {
			return applicationChangePreviewRequest{Parameters: p}
		}},
	} {
		call := func(body any) (int, string) {
			t.Helper()
			cr := makeAppCR("acme", "wp-prod", "1.2.3", "single-region", []string{"hz-fsn-rtz-prod"})
			_ = unstructured.SetNestedField(cr.Object, with(map[string]interface{}{"gateway": gateway("acme.omani.homes")}), "spec", "parameters")
			bp, other := sampleWordpressBlueprint(), sampleWordpressBlueprint()
			other.Name = "bp-other"
			for _, b := range []*CatalogBlueprint{bp, other} {
				// The schema says nothing about other names, as most do.
				delete(b.Raw["spec"].(map[string]interface{})["configSchema"].(map[string]interface{}), "additionalProperties")
			}
			h := NewWithPDM(silentLogger(), &fakePDM{})
			h.dynamicFactory, _ = fakeApplicationDynamicFactory(cr)
			h.SetCatalogClient(newFakeCatalog(bp, other))
			dep := installUserAccessDeployment(t, h, "dep-standing")
			rec := callUserAccess(t, h, route.method, "/api/v1/sovereigns/"+dep.ID+route.path, body, registerApplicationUpdateRoutes)
			return rec.Code, rec.Body.String()
		}
		passes := map[string]map[string]interface{}{
			"nothing sent":        nil,
			"sent back unchanged": with(map[string]interface{}{"gateway": gateway("acme.omani.homes")}),
			"left out":            with(nil),
		}
		for name, params := range passes {
			if code, body := call(route.body(params)); code != http.StatusOK {
				t.Errorf("%s, %s: %d %s", route.name, name, code, body)
			}
		}
		refused := map[string]struct {
			params map[string]interface{}
			says   string
		}{
			"a new one":            {with(map[string]interface{}{"gateway": gateway("acme.omani.homes"), "hostNetwork": true}), `hostNetwork`},
			"a changed one":        {with(map[string]interface{}{"gateway": gateway("other.omani.homes")}), `gateway`},
			"one more value in it": {with(map[string]interface{}{"gateway": map[string]interface{}{"host": "acme.omani.homes", "enabled": true}}), `gateway`},
		}
		for name, tc := range refused {
			code, body := call(route.body(tc.params))
			if code != http.StatusBadRequest || !strings.Contains(body, `"invalid-parameters"`) || !strings.Contains(body, `the Blueprint bp-wordpress has no parameter named \"`+tc.says+`\"`) {
				t.Errorf("%s, %s: %d %s", route.name, name, code, body)
			}
		}
		if route.method != http.MethodPost {
			continue // an edit does not change the Blueprint
		}
		code, body := call(applicationChangePreviewRequest{BlueprintRef: &applicationBlueprintRef{Name: "bp-other", Version: "1.2.3"}})
		if code != http.StatusBadRequest || !strings.Contains(body, `the Blueprint bp-other has no parameter named \"gateway\"`) {
			t.Errorf("%s, another Blueprint: %d %s", route.name, code, body)
		}
	}
}
