package v1alpha1_test

import (
	"context"
	"os"
	"strings"
	"testing"

	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	apivalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"sigs.k8s.io/yaml"
)

// crdFile is the kind's definition as the chart installs it.
const crdFile = "../../../../../../products/catalyst/chart/crds/partnerclient.yaml"

// kindSchema reads the definition's v1alpha1 schema and returns the two
// validators the API server runs on a write: the OpenAPI schema (patterns,
// item and length bounds) and the CEL rules (the transition rules included).
type kindSchema struct {
	openapi apivalidation.SchemaValidator
	rules   *cel.Validator
}

func readKindSchema(t *testing.T) kindSchema {
	t.Helper()
	raw, err := os.ReadFile(crdFile)
	if err != nil {
		t.Fatal(err)
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.Unmarshal(raw, &crd); err != nil {
		t.Fatal(err)
	}
	for _, v := range crd.Spec.Versions {
		if v.Name != "v1alpha1" || v.Schema == nil {
			continue
		}
		internal := &apiextensions.JSONSchemaProps{}
		if err := apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(v.Schema.OpenAPIV3Schema, internal, nil); err != nil {
			t.Fatal(err)
		}
		structural, err := structuralschema.NewStructural(internal)
		if err != nil {
			t.Fatal(err)
		}
		openapi, _, err := apivalidation.NewSchemaValidator(internal)
		if err != nil {
			t.Fatal(err)
		}
		rules := cel.NewValidator(structural, true, celconfig.PerCallLimit)
		if rules == nil {
			t.Fatal("the definition carries no CEL rule")
		}
		return kindSchema{openapi: openapi, rules: rules}
	}
	t.Fatalf("%s has no v1alpha1 schema", crdFile)
	return kindSchema{}
}

// check returns what the API server's schema and rules refuse in a write of
// obj over old (old nil: a create).
func (k kindSchema) check(obj, old map[string]any) field.ErrorList {
	var errs field.ErrorList
	if old == nil {
		errs = apivalidation.ValidateCustomResource(nil, obj, k.openapi)
	} else {
		errs = apivalidation.ValidateCustomResourceUpdate(nil, obj, old, k.openapi)
	}
	celErrs, _ := k.rules.Validate(context.Background(), nil, nil, obj, old, celconfig.RuntimeCELCostBudget)
	return append(errs, celErrs...)
}

func sample(mut func(spec map[string]any)) map[string]any {
	spec := map[string]any{
		"partnerId":     "acme",
		"applicationId": "pay",
		"redirectUris":  []any{"https://acme.example/cb"},
		"state":         "active",
	}
	if mut != nil {
		mut(spec)
	}
	return map[string]any{
		"apiVersion": "catalyst.openova.io/v1alpha1",
		"kind":       "PartnerClient",
		"metadata":   map[string]any{"name": "acme.pay", "namespace": "bank-one"},
		"spec":       spec,
	}
}

func uris(n int) []any {
	out := make([]any, n)
	for i := range out {
		out[i] = "https://acme.example/cb/" + strings.Repeat("a", i+1)
	}
	return out
}

// TestKindRules proves each rule of the kind can fail: a write that breaks
// it is refused with the rule's own words, and the same write without the
// break passes, so no rule is dead.
func TestKindRules(t *testing.T) {
	k := readKindSchema(t)
	base := sample(nil)
	if errs := k.check(base, nil); len(errs) != 0 {
		t.Fatalf("a valid create is refused: %v", errs)
	}
	if errs := k.check(sample(func(s map[string]any) { s["state"] = "suspended"; s["redirectUris"] = uris(8) }), base); len(errs) != 0 {
		t.Fatalf("an update that keeps both names is refused: %v", errs)
	}
	refused := map[string]struct {
		obj, old map[string]any
		want     string
	}{
		"the partner renamed":     {sample(func(s map[string]any) { s["partnerId"] = "other" }), base, "partnerId cannot change"},
		"the application renamed": {sample(func(s map[string]any) { s["applicationId"] = "other" }), base, "applicationId cannot change"},
		"a plain-http redirect":   {sample(func(s map[string]any) { s["redirectUris"] = []any{"http://acme.example/cb"} }), nil, "spec.redirectUris[0]"},
		"a wildcard redirect":     {sample(func(s map[string]any) { s["redirectUris"] = []any{"https://*.acme.example/cb"} }), nil, "spec.redirectUris[0]"},
		"a fragment redirect":     {sample(func(s map[string]any) { s["redirectUris"] = []any{"https://acme.example/cb#x"} }), nil, "spec.redirectUris[0]"},
		"a redirect with a space": {sample(func(s map[string]any) { s["redirectUris"] = []any{"https://acme.example/c b"} }), nil, "spec.redirectUris[0]"},
		"nine redirects":          {sample(func(s map[string]any) { s["redirectUris"] = uris(9) }), nil, "must have at most 8 items"},
		"a redirect too long":     {sample(func(s map[string]any) { s["redirectUris"] = []any{"https://acme.example/" + strings.Repeat("a", 492)} }), nil, "may not be longer than 512"},
		"no redirect":             {sample(func(s map[string]any) { s["redirectUris"] = []any{} }), nil, "should have at least 1 items"},
		"a partner id upper case": {sample(func(s map[string]any) { s["partnerId"] = "Acme" }), nil, "spec.partnerId"},
		"an unknown state":        {sample(func(s map[string]any) { s["state"] = "paused" }), nil, "spec.state"},
		"a thumbprint too short":  {sample(func(s map[string]any) { s["certificateThumbprint"] = "abc" }), nil, "spec.certificateThumbprint"},
	}
	for name, c := range refused {
		errs := k.check(c.obj, c.old)
		if len(errs) == 0 {
			t.Errorf("%s: accepted", name)
			continue
		}
		if !strings.Contains(errs.ToAggregate().Error(), c.want) {
			t.Errorf("%s: refused without %q: %v", name, c.want, errs)
		}
	}
	// The bounds sit where the definition says: 512 characters and 8 items pass.
	long := sample(func(s map[string]any) { s["redirectUris"] = []any{"https://acme.example/" + strings.Repeat("a", 491)} })
	if errs := k.check(long, nil); len(errs) != 0 {
		t.Errorf("a redirect of 512 characters is refused: %v", errs)
	}
	thumb := sample(func(s map[string]any) { s["certificateThumbprint"] = strings.Repeat("A", 43) })
	if errs := k.check(thumb, nil); len(errs) != 0 {
		t.Errorf("a thumbprint of 43 characters is refused: %v", errs)
	}
}
