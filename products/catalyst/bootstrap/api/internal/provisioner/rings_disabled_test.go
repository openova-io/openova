package provisioner

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// SOV-765: the create request names the rings switched off (ringsDisabled);
// the parent writes them as RINGS_DISABLED_JSON of the child's variables
// document, "[]" when the request names none, and Validate refuses a name that
// is not a switchable ring of the kit.
func TestChildVariablesRingsDisabled(t *testing.T) {
	var req Request
	if err := json.Unmarshal([]byte(`{"sovereignFQDN":"t31.omani.works","ringsDisabled":["commerce","ai"]}`), &req); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		rings []string
		want  string
	}{
		{"no ring in the request", nil, "[]"},
		{"the rings of the request", req.RingsDisabled, `["ai","commerce"]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := Request{SovereignFQDN: req.SovereignFQDN, RingsDisabled: tc.rings}
			doc, err := childVariables(r, "https://console.openova.io/sovereign")
			if err != nil {
				t.Fatalf("childVariables: %v", err)
			}
			checkVariablesDocument(t, tc.name, doc, r.SovereignFQDN)
			if got := doc["RINGS_DISABLED_JSON"]; got != tc.want {
				t.Errorf("RINGS_DISABLED_JSON = %q, want %q", got, tc.want)
			}
		})
	}
	for _, list := range [][]string{{"foundation"}, {"web"}, {"ai", "ai"}} {
		r := baseValidateRequest(t)
		r.RingsDisabled = list
		var fe *providers.FieldError
		if err := r.Validate(); !errors.As(err, &fe) || fe.Field != "ringsDisabled" || !strings.Contains(fe.Message, "ring ") {
			t.Errorf("rings %q: Validate = %v, want the ringsDisabled field error", list, err)
		}
	}
	for _, list := range [][]string{nil, {}, {"ai", "commerce", "observability"}} {
		r := baseValidateRequest(t)
		r.RingsDisabled = list
		if err := r.Validate(); err != nil {
			t.Errorf("rings %q: Validate = %v", list, err)
		}
	}
	// The local pack cannot switch a ring off: its own kit patch already sits
	// in the spec of sovereign-root, named at the top level or by every region.
	for _, tc := range []struct {
		name     string
		provider string
		regions  []RegionSpec
		rings    []string
		refused  bool
	}{
		{"local at the top level", "Local", nil, []string{"ai"}, true},
		{"local in every region", "", []RegionSpec{{Provider: "local", CloudRegion: "lab"}, {Provider: "local", CloudRegion: "lab2"}}, []string{"commerce"}, true},
		{"local with no ring", "local", nil, nil, false},
		{"local with an empty list", "local", nil, []string{}, false},
	} {
		r := baseValidateRequest(t)
		r.Provider, r.Regions, r.RingsDisabled = tc.provider, tc.regions, tc.rings
		var fe *providers.FieldError
		got := errors.As(r.Validate(), &fe) && fe.Field == "ringsDisabled"
		if got != tc.refused || (got && !strings.Contains(fe.Message, "local pack")) {
			t.Errorf("%s: ringsDisabled refused = %v (%v), want %v", tc.name, got, fe, tc.refused)
		}
	}
}
