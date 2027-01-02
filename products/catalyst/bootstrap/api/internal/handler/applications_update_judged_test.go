package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/validate"
)

// TestGetVersion_AnOlderVersionIsAnsweredFromTheRecord: the Blueprint object is
// at 1.0.0 and keeps what 0.9.0 offered. 0.9.0 is answered with its own
// schema, a version nobody recorded is not found, and neither is answered with
// the schema of 1.0.0.
func TestGetVersion_AnOlderVersionIsAnsweredFromTheRecord(t *testing.T) {
	dyn := fakeBlueprintDynClient(t, "bp-grafana")
	blueprints := dyn.Resource(blueprintCRGVR())
	obj, err := blueprints.Get(context.Background(), "bp-grafana", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	schemaOf := func(setting string) map[string]interface{} {
		return map[string]interface{}{"type": "object", "properties": map[string]interface{}{setting: map[string]interface{}{"type": "string"}}}
	}
	_ = unstructured.SetNestedMap(obj.Object, schemaOf("now"), "spec", "configSchema")
	_ = unstructured.SetNestedSlice(obj.Object, []interface{}{
		map[string]interface{}{"versions": []interface{}{"0.9.0"}, "configSchema": schemaOf("before")},
	}, "status", validate.AcceptedSettings)
	if _, err := blueprints.Update(context.Background(), obj, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	c := &chainedCatalogClient{upstream: &stubCatalogClient{getErr: ErrBlueprintNotFound}, dyn: dyn}
	for version, setting := range map[string]string{"": "now", "latest": "now", "1.0.0": "now", "0.9.0": "before"} {
		bp, err := c.GetVersion(context.Background(), "grafana", version, "")
		if err != nil {
			t.Errorf("%q: %v", version, err)
			continue
		}
		if _, ok, _ := unstructured.NestedMap(bp.Raw, "spec", "configSchema", "properties", setting); !ok {
			t.Errorf("%q is answered with %v; want the schema that offers %s", version, bp.Raw["spec"], setting)
		}
	}
	if _, err := c.GetVersion(context.Background(), "grafana", "0.8.0", ""); !errors.Is(err, ErrBlueprintNotFound) {
		t.Errorf("an unrecorded version: %v; want not found", err)
	}
}

// TestHandleApplicationUpdate_WhatCannotBeJudgedIsRefused: a change of the
// settings is taken only when the Blueprint of the Application's version was
// read and names them.
func TestHandleApplicationUpdate_WhatCannotBeJudgedIsRefused(t *testing.T) {
	named := json.RawMessage(`{"parameters":{"domain":"a.example.org","replicas":2}}`)
	broken := newFakeCatalog(sampleWordpressBlueprint())
	broken.getErr = errors.New("connection refused")
	older := sampleWordpressBlueprint()
	older.Version = "0.0.1"
	malformed := sampleWordpressBlueprint()
	malformed.Raw = map[string]interface{}{"spec": map[string]interface{}{"configSchema": map[string]interface{}{"type": "nonsense"}}}
	for name, tc := range map[string]struct {
		catalog CatalogClient
		body    json.RawMessage
		status  int
		code    string
	}{
		"no catalog":                            {nil, named, http.StatusServiceUnavailable, "catalog-not-wired"},
		"a catalog that does not answer":        {broken, named, http.StatusBadGateway, "catalog-upstream"},
		"the settings it has, sent back":        {newFakeCatalog(older), json.RawMessage(`{"parameters":{"domain":"shop.acme.example"}}`), http.StatusOK, ""},
		"a catalog that holds another version":  {newFakeCatalog(older), named, http.StatusNotFound, "blueprint-not-found"},
		"a schema that does not compile":        {newFakeCatalog(malformed), named, http.StatusBadGateway, "blueprint-schema-malformed"},
		"a setting the Blueprint does not name": {newFakeCatalog(sampleWordpressBlueprint()), json.RawMessage(`{"parameters":{"domain":"a.example.org","privileged":true}}`), http.StatusBadRequest, "privileged"},
		"a setting the Blueprint names":         {newFakeCatalog(sampleWordpressBlueprint()), named, http.StatusOK, ""},
	} {
		t.Run(name, func(t *testing.T) {
			cr := objectFormAppCR("acme", "site")
			_ = unstructured.SetNestedMap(cr.Object, map[string]interface{}{"name": "bp-wordpress", "version": "1.2.3"}, "spec", "blueprintRef")
			h := NewWithPDM(silentLogger(), &fakePDM{})
			factory, client := fakeApplicationDynamicFactory(cr)
			h.dynamicFactory = factory
			h.catalogClient = tc.catalog
			dep := installUserAccessDeployment(t, h, "dep-app-judged")
			rec := callUserAccess(t, h, http.MethodPut,
				"/api/v1/sovereigns/"+dep.ID+"/applications/site?namespace=acme", tc.body, registerApplicationUpdateRoutes)
			if rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.code) {
				t.Fatalf("%d %s; want %d with %q", rec.Code, rec.Body.String(), tc.status, tc.code)
			}
			got, err := client.Resource(ApplicationGVR()).Namespace("acme").Get(context.Background(), "site", metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			domain, _, _ := unstructured.NestedString(got.Object, "spec", "parameters", "domain")
			if written := domain == "a.example.org"; written && tc.status != http.StatusOK || !written && name == "a setting the Blueprint names" {
				t.Errorf("settings written: %v", written)
			}
		})
	}
}
