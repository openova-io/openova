package handler

import (
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// The three doors that write a workspace's Application each make its sign-in
// gate admit the members of its own Organization, whatever the caller sent.

func workspaceGateGroups(t *testing.T, params map[string]interface{}) []interface{} {
	t.Helper()
	groups, _, err := unstructured.NestedSlice(params, "oidcGate", "allowedGroups")
	if err != nil {
		t.Fatalf("oidcGate.allowedGroups: %v", err)
	}
	return groups
}

func openedToEverybody() map[string]interface{} {
	return map[string]interface{}{
		"oidcGate": map[string]interface{}{"allowedGroups": []interface{}{"openova-users"}},
	}
}

func TestDefaultedParameters_AgenityGateAdmitsTheOrganizationOnly(t *testing.T) {
	want := []interface{}{"acme"}
	for _, orgRef := range []string{"acme", "acme.homes.example"} {
		for name, explicit := range map[string]map[string]interface{}{"none": nil, "opened": openedToEverybody()} {
			got := defaultedParameters("bp-agenity", "singleton", "sov.example.com", orgRef, "console.acme.homes.example", explicit)
			if groups := workspaceGateGroups(t, got); !reflect.DeepEqual(groups, want) {
				t.Errorf("orgRef %q, explicit %s: allowedGroups = %v, want %v", orgRef, name, groups, want)
			}
		}
	}
	if got := defaultedParameters("bp-postgres", "singleton", "sov.example.com", "acme", "", nil); got["oidcGate"] != nil {
		t.Errorf("a Blueprint without a workspace gate got %v", got["oidcGate"])
	}
}

func TestApplicationUpdatePatch_KeepsTheWorkspaceGateRestricted(t *testing.T) {
	app := &unstructured.Unstructured{Object: map[string]interface{}{
		"metadata": map[string]interface{}{"name": "agenity", "namespace": "acme"},
		"spec": map[string]interface{}{
			"blueprintRef":    map[string]interface{}{"name": "bp-agenity"},
			"organizationRef": "acme",
		},
	}}
	applicationUpdatePatch(app, applicationUpdateRequest{Parameters: openedToEverybody()})
	params, _, _ := unstructured.NestedMap(app.Object, "spec", "parameters")
	if groups := workspaceGateGroups(t, params); !reflect.DeepEqual(groups, []interface{}{"acme"}) {
		t.Errorf("after an edit allowedGroups = %v, want [acme]", groups)
	}
}
