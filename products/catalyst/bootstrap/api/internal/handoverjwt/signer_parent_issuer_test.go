package handoverjwt

import (
	"reflect"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler/sovvars"
)

// TestVariableIsTheDocumentReader: the seam TestParentIssuer replaces is, in
// the built program, the reader of the variables document.
func TestVariableIsTheDocumentReader(t *testing.T) {
	if reflect.ValueOf(variable).Pointer() != reflect.ValueOf(sovvars.Value).Pointer() {
		t.Fatal("variable is not wired to sovvars.Value")
	}
}

// TestParentIssuer: the parent's console origin is built from
// ORIGIN_PARENT_FQDN of the variables document.
func TestParentIssuer(t *testing.T) {
	cases := []struct {
		name  string
		value string
		held  bool
		want  string
		err   error
	}{
		{"the document does not hold the key: the mothership provisioned it", "", false, "https://console.openova.io", nil},
		{"empty: a root Sovereign has no parent", "", true, "", nil},
		{"a lone dot is empty too", ".", true, "", nil},
		{"a parent's name", "alpha.example.org", true, "https://console.alpha.example.org", nil},
		{"case and the trailing dot are dropped", "Alpha.Example.ORG.", true, "https://console.alpha.example.org", nil},
		{"the mothership's name", "openova.io", true, "https://console.openova.io", nil},
		{"the document cannot be read: no parent is accepted", "openova.io", true, "", sovvars.ErrUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prev := variable
			variable = func(key string) (string, bool, error) {
				if key != "ORIGIN_PARENT_FQDN" {
					t.Errorf("read key %q, want ORIGIN_PARENT_FQDN", key)
				}
				return tc.value, tc.held, tc.err
			}
			t.Cleanup(func() { variable = prev })

			if got := ParentIssuer(); got != tc.want {
				t.Errorf("ParentIssuer() = %q, want %q", got, tc.want)
			}
		})
	}
}
