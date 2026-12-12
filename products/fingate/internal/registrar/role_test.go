package registrar

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"strings"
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

// TestChartRoleIsRoleRules holds the chart's Role to RoleRules(): products/fingate/chart/tests/render.sh
// compares the rendered Role fingate-registrar with its REGISTRAR_ROLE line, and this test reads that
// line and compares it with RoleRules(), so the chart grants the registrar what the code declares,
// nothing more.
func TestChartRoleIsRoleRules(t *testing.T) {
	b, err := os.ReadFile("../../chart/tests/render.sh")
	if err != nil {
		t.Fatal(err)
	}
	var literal string
	for line := range strings.Lines(string(b)) {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "REGISTRAR_ROLE='"); ok {
			literal = strings.TrimSuffix(v, "'")
		}
	}
	if literal == "" {
		t.Fatal("render.sh holds no REGISTRAR_ROLE='...' line")
	}
	var chart []rbacv1.PolicyRule
	if err := json.Unmarshal([]byte(literal), &chart); err != nil {
		t.Fatalf("REGISTRAR_ROLE: %v", err)
	}
	if got := RoleRules(); !reflect.DeepEqual(chart, got) {
		t.Fatalf("the chart's Role\n%+v\nis not RoleRules()\n%+v", chart, got)
	}
}
