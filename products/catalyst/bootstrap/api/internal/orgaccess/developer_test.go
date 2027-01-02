package orgaccess

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgroster"
)

// TestDeveloperLimit: only the role developer gets a limit, only for the
// change of an Application, and it is what the record names.
func TestDeveloperLimit(t *testing.T) {
	two := []string{"acme-dev", "acme-test"}
	for name, c := range map[string]struct {
		role    string
		has     []string
		request string
		want    []string
	}{
		"install":               {"developer", two, "POST /api/v1/org/applications", two},
		"install by the dialog": {"developer", two, "POST /catalyst/v1/apps/instances", two},
		"the dialog's list":     {"developer", two, "PUT /catalyst/v1/apps/instances", nil},
		"change":                {"developer", two, "PUT /api/v1/org/applications/shop", two},
		"removal":               {" Developer ", two, "DELETE /api/v1/org/applications/shop", two},
		"no Environment":        {"developer", nil, "POST /api/v1/org/applications", nil},
		"a viewer with a list":  {"viewer", two, "POST /api/v1/org/applications", nil},
		"a user with a list":    {MemberRole, two, "POST /api/v1/org/applications", nil},
		"nobody":                {"", two, "POST /api/v1/org/applications", nil},
		"the people":            {"developer", two, "POST /api/v1/org/users", nil},
		"below an Application":  {"developer", two, "PUT /api/v1/org/applications/shop/owner", nil},
		"the list as one":       {"developer", two, "DELETE /api/v1/org/applications/", nil},
		"the list":              {"developer", two, "DELETE /api/v1/org/applications", nil},
		"a longer name of it":   {"developer", two, "POST /api/v1/org/applications-export", nil},
		"another method":        {"developer", two, "PATCH /api/v1/org/applications/shop", nil},
		"a POST to one of them": {"developer", two, "POST /api/v1/org/applications/shop", nil},
	} {
		method, path, _ := strings.Cut(c.request, " ")
		if got := developerLimit(person{role: c.role, entry: orgroster.Person{Environments: c.has}}, method, path); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
	if _, limited := LimitOf(context.Background()); limited {
		t.Error("a request without a limit has one")
	}
}
