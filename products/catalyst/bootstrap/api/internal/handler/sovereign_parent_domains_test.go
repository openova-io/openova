// sovereign_parent_domains_test.go — the parent domains an Organization can be
// created under are the ones this Sovereign was given, never a set in the code:
// the loader's entries, and what the console's form is offered
// (GET /api/v1/sovereign/parent-domains?role=org-pool).
package handler

import (
	"encoding/json"
	"log/slog"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

func TestLoadOrganizationParentDomainsFromEnv(t *testing.T) {
	primary := OrganizationParentDomain{Name: "sov.example", Role: "primary", NSFlipReady: true}
	for name, tc := range map[string]struct {
		pool, own string
		want      []OrganizationParentDomain
	}{
		"nothing given":       {"", "", nil},
		"only its own domain": {"", "Sov.example", []OrganizationParentDomain{primary}},
		"a set with a primary": {"sov.example:primary,Second.example", "", []OrganizationParentDomain{
			primary, {Name: "second.example", Role: "org-pool", NSFlipReady: true},
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("CATALYST_ORG_POOL_DOMAINS", tc.pool)
			t.Setenv("CATALYST_OTECH_FQDN", tc.own)
			if got := LoadOrganizationParentDomainsFromEnv(); !slices.Equal(got, tc.want) {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

// The form offers exactly what the create handler accepts, also on a Sovereign
// whose adopted record lists its own domain as the primary.
func TestListParentDomains_OrgPoolIsWhatTheCreateHandlerAccepts(t *testing.T) {
	for name, tc := range map[string]struct {
		pool     string
		recorded bool
		want     []string
	}{
		"local names":                      {"sov.example", false, []string{"sov.example"}},
		"local names, adopted record":      {"sov.example", true, []string{"sov.example"}},
		"no set given":                     {"", false, []string{"sov.example"}},
		"no set given, adopted record":     {"", true, []string{"sov.example"}},
		"given pool zones":                 {"a.example,b.example", false, []string{"a.example", "b.example"}},
		"given pool zones, adopted record": {"a.example,b.example", true, []string{"a.example", "b.example"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("CATALYST_PRIMARY_DOMAIN", "")
			t.Setenv("SOVEREIGN_FQDN", "sov.example")
			t.Setenv("CATALYST_OTECH_FQDN", "sov.example")
			t.Setenv("CATALYST_ORG_POOL_DOMAINS", tc.pool)
			h := &Handler{log: slog.Default()}
			if tc.recorded {
				seedActiveDeployment(t, h, "sov.example").Request.ParentDomains = []provisioner.ParentDomain{
					{Name: "sov.example", Role: provisioner.ParentDomainRolePrimary},
				}
			}
			h.SetOrganizationDeps(OrganizationDeps{
				OTECHFQDN: "sov.example", ParentDomains: LoadOrganizationParentDomainsFromEnv(),
			})
			rec := httptest.NewRecorder()
			newParentDomainsRouter(h).ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/sovereign/parent-domains?role=org-pool", nil))
			var body struct{ Items []ParentDomain }
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode %d %s: %v", rec.Code, rec.Body, err)
			}
			var got []string
			for _, p := range body.Items {
				if p.Role != RoleOrgPool || p.FlipStatus != FlipStatusReady {
					t.Errorf("not an entry the form can offer: %+v", p)
				}
				got = append(got, p.Name)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("offered %v, want %v", got, tc.want)
			}
			for _, d := range got {
				if _, ok := findParentInPool(d, h.poolDomainsForOrgCreate(h.orgTenantDeps)); !ok {
					t.Errorf("%s is offered and refused by create", d)
				}
			}
		})
	}
}
