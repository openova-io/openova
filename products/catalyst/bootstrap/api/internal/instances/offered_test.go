package instances

import (
	"net/http"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/typedparams"
)

func TestOfferRefusal(t *testing.T) {
	for _, tc := range []struct {
		name, blueprint, visibility string
		notBuilt, admin             bool
		status                      int
		code                        string
	}{
		{"listed", "bp-x", "listed", false, false, 0, ""},
		{"unlisted", "bp-x", "unlisted", false, false, http.StatusForbidden, typedparams.CodeNotOffered},
		{"private", "bp-x", "private", false, false, http.StatusForbidden, typedparams.CodeNotOffered},
		{"unlisted, sovereign-admin", "bp-x", "unlisted", false, true, 0, ""},
		{"not built", "bp-x", "listed", true, false, http.StatusConflict, CodeNotBuilt},
		{"not built, sovereign-admin", "bp-x", "unlisted", true, true, http.StatusConflict, CodeNotBuilt},
		{"the catalog says nothing, built and listed here", "bp-postgres", "", false, false, 0, ""},
		{"the catalog says nothing, unlisted here", "valkey", "", false, false, http.StatusForbidden, typedparams.CodeNotOffered},
		{"the catalog says nothing, not built here", "arsvp", "", false, true, http.StatusConflict, CodeNotBuilt},
		{"the catalog's word wins over this program's", "bp-arsvp", "listed", false, false, 0, ""},
		{"known nowhere", "bp-x", "", false, false, 0, ""},
	} {
		got := OfferRefusal(tc.blueprint, tc.visibility, tc.notBuilt, tc.admin)
		if tc.status == 0 {
			if got != nil {
				t.Errorf("%s: refused with %+v", tc.name, got)
			}
			continue
		}
		if got == nil || got.Status != tc.status || got.Code != tc.code || got.Message == "" || !OfferFinal(got.Code) {
			t.Errorf("%s: %+v, want %d %s", tc.name, got, tc.status, tc.code)
		}
	}
	if OfferFinal("blueprint-unavailable") || OfferFinal("") {
		t.Error("a catalog that does not answer is asked again")
	}
}

// The second install door refuses a Blueprint whose images are not built too;
// whether it is listed stays the door's own question.
func TestInstallRefusal_NotBuilt(t *testing.T) {
	document := func(annotations interface{}) map[string]interface{} {
		return map[string]interface{}{
			"metadata": map[string]interface{}{"annotations": annotations},
			"spec":     map[string]interface{}{"class": "application", "visibility": "unlisted"},
		}
	}
	got := InstallRefusal("bp-x", document(map[string]interface{}{"catalyst.openova.io/image-state": "not-built"}), true)
	if got == nil || got.Code != CodeNotBuilt {
		t.Errorf("not built: %+v", got)
	}
	for _, doc := range []map[string]interface{}{nil, document(nil), document("text"), document(map[string]interface{}{"catalyst.openova.io/image-state": "built"})} {
		if got := InstallRefusal("bp-x", doc, false); got != nil {
			t.Errorf("%v: %+v", doc, got)
		}
	}
}
