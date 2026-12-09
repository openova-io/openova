package handler

import (
	"errors"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler/sovvars"
)

// TestPopulateVersionsAlias_ChartBaseFromVariables: the chart reference is
// built on the registry the variables document names, and on the compiled
// base only when no document is found; a present document always names one.
// A document that cannot be read, or is invalid, is an error, and nothing is stamped.
func TestPopulateVersionsAlias_ChartBaseFromVariables(t *testing.T) {
	cases := []struct {
		name string
		base string
		ok   bool
		err  error
		want string
	}{
		{"registry with a port and a path", "registry.alpha.example.org:5000/openova-io/", true, nil, "registry.alpha.example.org:5000/openova-io/bp-alloy:1.0.2"},
		{"charts at the root of the registry", "harbor.alpha.example.org/", true, nil, "harbor.alpha.example.org/bp-alloy:1.0.2"},
		{"no document found", "", false, nil, "ghcr.io/openova-io/bp-alloy:1.0.2"},
		{"the document cannot be read", "", false, sovvars.ErrUnknown, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prev := chartBase
			chartBase = func() (string, bool, error) { return tc.base, tc.ok, tc.err }
			t.Cleanup(func() { chartBase = prev })

			b := &CatalogBlueprint{Name: "alloy", Version: "1.0.2"}
			err := b.PopulateVersionsAlias()
			if !errors.Is(err, tc.err) || (err == nil) != (tc.err == nil) {
				t.Fatalf("PopulateVersionsAlias() = %v, want %v", err, tc.err)
			}
			if b.ChartRef != tc.want {
				t.Errorf("ChartRef = %q, want %q", b.ChartRef, tc.want)
			}
			if tc.err != nil {
				if len(b.Versions) != 0 || strings.Contains(b.ChartRef, catalogBlueprintChartRef) {
					t.Errorf("stamped %q and %+v from a document that cannot be read", b.ChartRef, b.Versions)
				}
				return
			}
			if len(b.Versions) != 1 || b.Versions[0].ChartRef != tc.want {
				t.Errorf("Versions = %+v, want one entry with ChartRef %q", b.Versions, tc.want)
			}
		})
	}
}
