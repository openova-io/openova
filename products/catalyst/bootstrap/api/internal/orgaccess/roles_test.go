package orgaccess

import (
	"net/http"
	"os"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestRightOf(t *testing.T) {
	for role, want := range map[string]right{
		"owner": rightChange, "admin": rightChange, " Admin ": rightChange,
		"developer": rightRead, "viewer": rightRead, MemberRole: rightRead,
		"": rightNone, " ": rightNone, "org-admin": rightNone, "superuser": rightNone, "administrator": rightNone,
	} {
		if got := rightOf(role); got != want {
			t.Errorf("rightOf(%q) = %d, want %d", role, got, want)
		}
	}
}

func TestNeeds(t *testing.T) {
	for method, want := range map[string]right{
		http.MethodGet: rightRead, http.MethodHead: rightRead, http.MethodOptions: rightRead,
		http.MethodPost: rightChange, http.MethodPut: rightChange, http.MethodPatch: rightChange, http.MethodDelete: rightChange,
		http.MethodTrace: rightChange, "PURGE": rightChange, "get": rightChange, "": rightChange,
	} {
		if got := needs(method, "/api/v1/org/applications/shop"); got != want {
			t.Errorf("needs(%q) = %d, want %d", method, got, want)
		}
	}
	for request, want := range map[string]right{
		"POST /api/v1/org/applications/shop/upgrade/preview":      rightRead,
		"POST /api/v1/org/applications/shop/topology/preview":     rightRead,
		"PUT /api/v1/org/applications/shop/upgrade/preview":       rightChange,
		"POST /api/v1/org/applications//upgrade/preview":          rightChange,
		"POST /api/v1/org/applications/shop/upgrade/preview/more": rightChange,
		"POST /api/v1/org/applications/shop/backup/preview":       rightChange,
		"POST /api/v1/org/applications/shop/upgrade":              rightChange,
		"POST /api/v1/org/users/shop/upgrade/preview":             rightChange,
	} {
		method, path, _ := strings.Cut(request, " ")
		if got := needs(method, path); got != want {
			t.Errorf("needs(%s) = %d, want %d", request, got, want)
		}
	}
}

// TestRoleRightsNameTheRolesOfTheRecord: the table has the roles that the
// Organization CRD lets spec.owners name, and MemberRole.
func TestRoleRightsNameTheRolesOfTheRecord(t *testing.T) {
	const path = "../../../../chart/crds/organization.yaml"
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var crd map[string]any
	if err := yaml.Unmarshal(raw, &crd); err != nil {
		t.Fatal(err)
	}
	enums := ownerRoleEnums(crd)
	if len(enums) == 0 {
		t.Fatalf("no roles of spec.owners in %s", path)
	}
	have := []string{}
	for role := range roleRights {
		if role != MemberRole {
			have = append(have, role)
		}
	}
	sort.Strings(have)
	for _, enum := range enums {
		sort.Strings(enum)
		if strings.Join(enum, " ") != strings.Join(have, " ") {
			t.Errorf("the CRD knows %v, the table %v", enum, have)
		}
	}
}

// ownerRoleEnums finds owners.items.properties.role.enum anywhere below node.
func ownerRoleEnums(node any) [][]string {
	var found [][]string
	switch n := node.(type) {
	case []any:
		for _, v := range n {
			found = append(found, ownerRoleEnums(v)...)
		}
	case map[string]any:
		for key, v := range n {
			if key != "owners" {
				found = append(found, ownerRoleEnums(v)...)
				continue
			}
			at := v
			for _, step := range []string{"items", "properties", "role", "enum"} {
				m, _ := at.(map[string]any)
				at = m[step]
			}
			values, _ := at.([]any)
			var enum []string
			for _, value := range values {
				if s, ok := value.(string); ok {
					enum = append(enum, s)
				}
			}
			if len(enum) > 0 {
				found = append(found, enum)
			}
		}
	}
	return found
}
