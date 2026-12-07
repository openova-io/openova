package collector

import (
	"os"
	"testing"

	"k8s.io/apimachinery/pkg/util/yaml"
)

// organizationCRD is the Organization definition whose spec.costSources[].kind
// the chargeback adapter syncs into a cost source of that kind.
const organizationCRD = "../../../catalyst/chart/crds/organization.yaml"

// The Organization definition admits exactly the kinds the registry admits:
// every served version's costSources[].kind pattern is the registry's own.
// A kind the definition admits and Register refuses could never be served;
// a kind Register admits and the definition refuses could never be declared.
func TestOrganizationKindPatternIsTheRegistrys(t *testing.T) {
	f, err := os.Open(organizationCRD)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := f.Close(); err != nil {
			t.Error(err)
		}
	}()
	var crd map[string]any
	if err := yaml.NewYAMLOrJSONDecoder(f, 4096).Decode(&crd); err != nil {
		t.Fatalf("%s: %v", organizationCRD, err)
	}
	versions, _ := at(crd, "spec", "versions").([]any)
	if len(versions) == 0 {
		t.Fatalf("%s: no spec.versions", organizationCRD)
	}
	for _, v := range versions {
		name, _ := at(v, "name").(string)
		pattern, ok := at(v, "schema", "openAPIV3Schema", "properties", "spec", "properties",
			"costSources", "items", "properties", "kind", "pattern").(string)
		if !ok {
			t.Errorf("%s version %q: spec.costSources[].kind has no pattern", organizationCRD, name)
			continue
		}
		if pattern != kindPattern.String() {
			t.Errorf("%s version %q: spec.costSources[].kind pattern %q, the registry's is %q", organizationCRD, name, pattern, kindPattern.String())
		}
	}
}

// at walks nested maps by key; nil when a key is missing.
func at(v any, keys ...string) any {
	for _, k := range keys {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[k]
	}
	return v
}
