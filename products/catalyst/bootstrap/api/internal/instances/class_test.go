package instances

import (
	"errors"
	"net/http"
	"testing"
)

func TestClassLifecycleRefusal(t *testing.T) {
	cases := []struct {
		name, class, lifecycle string
		admin                  bool
		status                 int
		code                   string
	}{
		{"a platform component for a caller who is not a sovereign-admin", "platform-component", "experimental", false, http.StatusForbidden, "class-not-installable"},
		{"a platform component for a sovereign-admin", "platform-component", "experimental", true, 0, ""},
		{"a deprecated Blueprint for a sovereign-admin", "application", "deprecated", true, http.StatusConflict, "blueprint-deprecated"},
		{"a deprecated platform component for a caller who is not a sovereign-admin", "platform-component", "deprecated", false, http.StatusForbidden, "class-not-installable"},
		{"an experimental application", "application", "experimental", false, 0, ""},
		{"a supported data service", "data-service", "supported", false, 0, ""},
		{"an object written before contract C1", "", "", false, 0, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ClassLifecycleRefusal("bp-x", tc.class, tc.lifecycle, tc.admin)
			if tc.status == 0 {
				if got != nil {
					t.Fatalf("want no refusal, got %+v", got)
				}
				return
			}
			if got == nil || got.Status != tc.status || got.Code != tc.code {
				t.Fatalf("want %d %s, got %+v", tc.status, tc.code, got)
			}
		})
	}
}

func TestChangeRefusal(t *testing.T) {
	document := func(class, lifecycle string) map[string]interface{} {
		return map[string]interface{}{"spec": map[string]interface{}{"class": class, "lifecycle": lifecycle}}
	}
	live := map[string]interface{}{"spec": map[string]interface{}{
		"blueprintRef": map[string]interface{}{"name": "bp-x", "version": "1.0.0"}}}
	for _, tc := range []struct {
		name      string
		toVersion string
		newValues bool
		document  map[string]interface{}
		err       error
		read      string // the Blueprint and version that are read; empty: none
		code      string
	}{
		{"neither version nor values", " ", false, document("platform-component", ""), nil, "", ""},
		{"values of a platform component", "", true, document("platform-component", ""), nil, "bp-x@1.0.0", "class-not-installable"},
		{"version of a platform component", "2.0.0", false, document("platform-component", ""), nil, "bp-x@2.0.0", "class-not-installable"},
		{"values of a deprecated application", "", true, document("application", "deprecated"), nil, "bp-x@1.0.0", ""},
		{"a Blueprint that left the catalog", "", true, nil, nil, "bp-x@1.0.0", ""},
		{"a catalog that does not answer", "", true, nil, errors.New("connection refused"), "bp-x@1.0.0", "catalog-upstream"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read, code := "", ""
			got := ChangeRefusal(live, tc.toVersion, tc.newValues, func(blueprint, version string) (map[string]interface{}, error) {
				read = blueprint + "@" + version
				return tc.document, tc.err
			})
			if got != nil {
				code = got.Code
			}
			if read != tc.read || code != tc.code {
				t.Fatalf("read %q, code %q; want %q, %q", read, code, tc.read, tc.code)
			}
		})
	}
}
