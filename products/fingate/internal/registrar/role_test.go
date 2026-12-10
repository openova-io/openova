package registrar

import (
	"reflect"
	"slices"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
)

// TestRoleRules holds the registrar's Role to exactly its written rules: the PartnerClient kind
// with create, get, list, watch, update and delete, and get and watch of the one definitions
// ConfigMap by name, never list and never another ConfigMap; no wildcard, no Secret, no status and
// no other kind.
func TestRoleRules(t *testing.T) {
	want := []rbacv1.PolicyRule{
		{APIGroups: []string{"orgs.openova.io"}, Resources: []string{"partnerclients"}, Verbs: []string{"create", "get", "list", "watch", "update", "delete"}},
		{APIGroups: []string{""}, Resources: []string{"configmaps"}, ResourceNames: []string{"fingate-definitions"}, Verbs: []string{"get", "watch"}},
	}
	got := RoleRules()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("the registrar's Role\n got %+v\nwant %+v", got, want)
	}
	for _, r := range got {
		for _, s := range slices.Concat(r.APIGroups, r.Resources, r.Verbs, r.ResourceNames) {
			if s == "*" || s == "secrets" || s == "partnerclients/status" || s == "patch" || s == "deletecollection" {
				t.Fatalf("the rule %+v holds %q", r, s)
			}
		}
		if len(r.NonResourceURLs) != 0 {
			t.Fatalf("the rule %+v names URLs", r)
		}
	}
}
