package controller

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel/model"
	apivalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/apiserver/pkg/cel/common"
	"sigs.k8s.io/yaml"
)

// TestADefinitionThatReservesANameLetsTheOldOrganizationGo: the definition
// refuses an Organization named like one of the platform's own realms. One that
// was made before the name was reserved must still take the writes of its
// deletion (its finalizer goes, its status is written), or it could never be
// deleted. The API server judges an update by what the update changes; this
// test runs the same validator with the same rule over the installed
// definition.
func TestADefinitionThatReservesANameLetsTheOldOrganizationGo(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "products", "catalyst", "chart", "crds", "organization.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.Unmarshal(raw, &crd); err != nil {
		t.Fatal(err)
	}
	if len(crd.Spec.Versions) == 0 {
		t.Fatal("the Organization definition has no version")
	}
	organization := func(slug string, metadata map[string]any) map[string]any {
		meta := map[string]any{"name": slug}
		maps.Copy(meta, metadata)
		return map[string]any{
			"apiVersion": "orgs.openova.io/v1", "kind": "Organization", "metadata": meta,
			"spec": map[string]any{
				"slug": slug, "displayName": "Acme", "sovereignRef": "example.test", "tier": "org", "billingMode": "real",
				"ownerEmail": "owner@example.test", "kind": "customer",
			},
		}
	}
	for _, v := range crd.Spec.Versions {
		internal := &apiextensions.JSONSchemaProps{}
		if err := apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(v.Schema.OpenAPIV3Schema, internal, nil); err != nil {
			t.Fatal(err)
		}
		structural, err := structuralschema.NewStructural(internal)
		if err != nil {
			t.Fatal(err)
		}
		validator, _, err := apivalidation.NewSchemaValidator(internal)
		if err != nil {
			t.Fatal(err)
		}
		update := func(now, old map[string]any) field.ErrorList {
			changed := common.NewCorrelatedObject(now, old, &model.Structural{Structural: structural})
			return apivalidation.ValidateCustomResourceUpdate(nil, now, old, validator, apivalidation.WithRatcheting(changed))
		}
		if errs := apivalidation.ValidateCustomResource(nil, organization("acme", nil), validator); len(errs) != 0 {
			t.Fatalf("%s refuses an ordinary Organization, so this test proves nothing: %v", v.Name, errs)
		}
		for _, slug := range []string{"sovereign", "master"} {
			errs := apivalidation.ValidateCustomResource(nil, organization(slug, nil), validator)
			if len(errs) != 1 || !strings.Contains(errs[0].Error(), "spec.slug") {
				t.Errorf("%s: a new Organization %s gets %v, want one refusal of spec.slug", v.Name, slug, errs)
			}
			old := organization(slug, map[string]any{
				"finalizers": []any{"orgs.openova.io/teardown"}, "deletionTimestamp": "2026-01-01T00:00:00Z",
			})
			if errs := update(organization(slug, map[string]any{"deletionTimestamp": "2026-01-01T00:00:00Z"}), old); len(errs) != 0 {
				t.Errorf("%s: the finalizer of an old Organization %s cannot go: %v", v.Name, slug, errs)
			}
			if errs := update(organization(slug, nil), organization("acme", nil)); len(errs) == 0 {
				t.Errorf("%s: an update to the reserved name %s passes", v.Name, slug)
			}
		}
	}
}
