package intent

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// TestOrganizationCostSourceKind: spec.costSources[].kind takes any name of
// the pattern a chargeback collector registers its kind under, and the
// schema refuses every other string. The chargeback application, not the
// schema, decides whether a collector serves the kind.
func TestOrganizationCostSourceKind(t *testing.T) {
	cases := []struct {
		kind string
		ok   bool
	}{
		{"huawei-project", true},
		{"acme-bill", true},                    // a kind no fixed list names
		{"ab", true},                           // the shortest
		{"a" + strings.Repeat("b", 30), true},  // the longest, 31 characters
		{"a" + strings.Repeat("b", 31), false}, // one longer
		{"a", false},
		{"", false},
		{"Acme-bill", false},
		{"acme_bill", false},
		{"1acme", false},
		{"-acme", false},
	}
	for _, tc := range cases {
		org := readSample(t, "organization-sample-valid.yaml")
		sources, found, err := unstructured.NestedSlice(org.Object, "spec", "costSources")
		if err != nil || !found || len(sources) == 0 {
			t.Fatalf("the valid sample has no spec.costSources: found %v error %v", found, err)
		}
		sources[0].(map[string]interface{})["kind"] = tc.kind
		if err := unstructured.SetNestedSlice(org.Object, sources, "spec", "costSources"); err != nil {
			t.Fatal(err)
		}
		errs := Validate(org)
		switch {
		case tc.ok && len(errs) != 0:
			t.Errorf("kind %q refused: %v", tc.kind, errs)
		case !tc.ok && len(errs) == 0:
			t.Errorf("kind %q accepted", tc.kind)
		case !tc.ok && !strings.Contains(errs.ToAggregate().Error(), "spec.costSources[0].kind"):
			t.Errorf("kind %q refused for another field: %v", tc.kind, errs)
		}
	}
}
