package workspacegate

import (
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestSlug(t *testing.T) {
	for _, c := range []struct{ ref, fqdn, want string }{
		{"acme", "sov.example.com", "acme"},
		{" ACME.homes.example", "sov.example.com", "acme"},
		{"sov.example.com", "sov.example.com", "sov-example-com"},
		{"org-0b0e1c52-3f7a-4c43-9d5e-0f1e2d3c4b5a", "sov.example.com", ""},
		{"org-design", "sov.example.com", "org-design"},
		{"", "", ""},
	} {
		if got := Slug(c.ref, c.fqdn); got != c.want {
			t.Errorf("Slug(%q, %q) = %q, want %q", c.ref, c.fqdn, got, c.want)
		}
	}
}

func TestIsWorkspace(t *testing.T) {
	for in, want := range map[string]bool{"bp-agenity": true, " Agenity ": true, "bp-postgres": false, "": false} {
		if got := IsWorkspace(in); got != want {
			t.Errorf("IsWorkspace(%q) = %v", in, got)
		}
	}
}

func TestRestrictToMembers(t *testing.T) {
	callers := map[string]interface{}{"clientId": "mine", "allowedGroups": []interface{}{"openova-users"}}
	params := map[string]interface{}{"oidcGate": callers}
	RestrictToMembers(params, "acme")
	want := map[string]interface{}{"clientId": "mine", "allowedGroups": []interface{}{"acme"}}
	if !reflect.DeepEqual(params["oidcGate"], want) {
		t.Errorf("oidcGate = %v, want %v", params["oidcGate"], want)
	}
	if !reflect.DeepEqual(callers["allowedGroups"], []interface{}{"openova-users"}) {
		t.Error("the caller's own map was changed")
	}

	// An Organization that cannot be told: the caller's value goes as well.
	RestrictToMembers(params, "")
	if _, there := params["oidcGate"].(map[string]interface{})["allowedGroups"]; there {
		t.Error("a group stayed although the Organization is unknown")
	}
}

func app(blueprint string, spec map[string]interface{}) *unstructured.Unstructured {
	spec["blueprintRef"] = map[string]interface{}{"name": blueprint}
	return &unstructured.Unstructured{Object: map[string]interface{}{"spec": spec}}
}

func groups(t *testing.T, a *unstructured.Unstructured) []interface{} {
	t.Helper()
	g, _, err := unstructured.NestedSlice(a.Object, "spec", "parameters", "oidcGate", "allowedGroups")
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func TestKeep(t *testing.T) {
	t.Run("an edit cannot open the gate", func(t *testing.T) {
		a := app("bp-agenity", map[string]interface{}{"organizationRef": "acme"})
		done := Keep(a)
		_ = unstructured.SetNestedSlice(a.Object, []interface{}{"openova-users"}, "spec", "parameters", "oidcGate", "allowedGroups")
		done()
		if got := groups(t, a); !reflect.DeepEqual(got, []interface{}{"acme"}) {
			t.Errorf("groups = %v", got)
		}
	})
	t.Run("the Sovereign's own Organization keeps its name when the edit drops the domain", func(t *testing.T) {
		a := app("agenity", map[string]interface{}{
			"organizationRef": "sov.example.com",
			"parameters":      map[string]interface{}{"sovereignFqdn": "sov.example.com"},
		})
		done := Keep(a)
		_ = unstructured.SetNestedMap(a.Object, map[string]interface{}{}, "spec", "parameters")
		done()
		if got := groups(t, a); !reflect.DeepEqual(got, []interface{}{"sov-example-com"}) {
			t.Errorf("groups = %v", got)
		}
	})
	t.Run("the label stands in for a missing organizationRef", func(t *testing.T) {
		a := app("bp-agenity", map[string]interface{}{})
		a.SetLabels(map[string]string{"catalyst.openova.io/organization": "acme"})
		Keep(a)()
		if got := groups(t, a); !reflect.DeepEqual(got, []interface{}{"acme"}) {
			t.Errorf("groups = %v", got)
		}
	})
	t.Run("another Blueprint is left alone", func(t *testing.T) {
		a := app("bp-postgres", map[string]interface{}{"organizationRef": "acme"})
		Keep(a)()
		if _, found, _ := unstructured.NestedMap(a.Object, "spec", "parameters"); found {
			t.Error("parameters were written on a Blueprint without a workspace gate")
		}
	})
}
