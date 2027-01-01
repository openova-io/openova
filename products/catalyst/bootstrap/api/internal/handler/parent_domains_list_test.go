package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/powerdns"
)

// pdListGit is the Sovereign's repository with one region, as first boot seeds it.
func pdListGit(t *testing.T, fqdn string) *fake.Writer {
	git := fake.New()
	t.Cleanup(git.Close)
	git.Put(lifecycle.FleetRepo, "clusters/"+fqdn+"/regions/alpha/"+lifecycle.VariablesFile, []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: sovereign-variables\ndata:\n"+
		"  PARENT_DOMAINS_YAML: '[{name: \""+fqdn+"\", role: \"primary\"}]'\n"))
	return git
}

// A domain added through the API stands in the list the kit's charts read, and
// a domain that cannot be listed is not added at all (SVC-677).
func TestAddParentDomain_ListsItForTheInstallation(t *testing.T) {
	const fqdn = "sov.example.test"
	const path = "clusters/" + fqdn + "/regions/alpha/" + lifecycle.VariablesFile
	t.Setenv("CATALYST_PRIMARY_DOMAIN", "")
	t.Setenv("POOL_DOMAIN_MANAGER_URL", "")
	git := pdListGit(t, fqdn)
	h := NewWithPDM(silentLogger(), &fakePDM{})
	dep := seedActiveDeployment(t, h, fqdn)
	h.ParentDomainList = &lifecycle.ParentDomainList{Git: git, FQDN: fqdn}
	add := func(name string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/sovereign/parent-domains", strings.NewReader(`{"name":"`+name+`","role":"org-pool"}`))
		newParentDomainsRouter(h).ServeHTTP(rec, req)
		return rec
	}

	if rec := add("Pool.Example."); rec.Code != http.StatusCreated {
		t.Fatalf("add: %d %s", rec.Code, rec.Body)
	}
	doc, _, err := git.Read(context.Background(), gitwrite.Catalog(), lifecycle.FleetRepo, path)
	if err != nil || !strings.Contains(string(doc), `{"name":"pool.example","role":"org-pool"}`) || !strings.Contains(string(doc), fqdn) {
		t.Fatalf("the list does not hold the added domain beside the own one (%v):\n%s", err, doc)
	}
	if rec := add("b\u00fccher.example"); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("a name outside ASCII: %d %s", rec.Code, rec.Body)
	}

	git.Close() // the repository cannot be reached
	if rec := add("late.example"); rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "installation-domain-list") {
		t.Errorf("a domain that cannot be listed: %d %s", rec.Code, rec.Body)
	}
	if _, kept := findParentDomain(dep, "late.example"); kept {
		t.Error("a domain that no service knows was recorded")
	}
	if pd, kept := findParentDomain(dep, "pool.example"); !kept || pd.Name != "pool.example" {
		t.Errorf("recorded as %+v", pd)
	}
}

// An added domain is reserved against every product and written to every region,
// so only a sovereign-admin adds one (SVC-677): every lower tier, a session of
// one Organization and a call without a session get a 403 and change nothing.
func TestAddParentDomain_NeedsASovereignAdmin(t *testing.T) {
	const fqdn = "sov.example.test"
	t.Setenv("CATALYST_PRIMARY_DOMAIN", "")
	t.Setenv("POOL_DOMAIN_MANAGER_URL", "")
	git := pdListGit(t, fqdn)
	h := NewWithPDM(silentLogger(), &fakePDM{})
	dep := seedActiveDeployment(t, h, fqdn)
	h.ParentDomainList = &lifecycle.ParentDomainList{Git: git, FQDN: fqdn}
	add := func(claims *auth.Claims) int {
		rec := httptest.NewRecorder()
		h.AddParentDomain(rec, reqWithClaims(http.MethodPost, "/api/v1/sovereign/parent-domains", `{"name":"pool.example","role":"org-pool"}`, claims))
		return rec.Code
	}
	for name, claims := range map[string]*auth.Claims{
		"no session":                nil,
		"no tier":                   {},
		"viewer":                    {Tier: "viewer"},
		"developer":                 {Tier: "developer"},
		"operator":                  {Tier: "operator"},
		"operator realm role":       {RealmAccess: auth.RealmAccess{Roles: []string{"catalyst-operator"}}},
		"owner of one Organization": {Tier: auth.OrgScopedTier, RealmAccess: auth.RealmAccess{Roles: []string{"catalyst-owner"}}},
	} {
		if code := add(claims); code != http.StatusForbidden {
			t.Errorf("%s: status %d, want 403", name, code)
		}
	}
	if _, kept := findParentDomain(dep, "pool.example"); kept || len(git.Commits()) != 0 {
		t.Fatalf("a refused caller changed something: recorded %v, commits %+v", kept, git.Commits())
	}
	if code := add(&auth.Claims{Tier: "owner"}); code != http.StatusCreated || len(git.Commits()) != 1 {
		t.Fatalf("owner: status %d, %d commits, want 201 and one commit", code, len(git.Commits()))
	}
}

// pdZones creates a zone once and answers as the DNS server does when it exists.
type pdZones struct {
	stubZoneClient
	zones []string
}

func (z *pdZones) CreateZone(_ context.Context, s powerdns.ZoneSpec) error {
	if slices.Contains(z.zones, s.Name) {
		return powerdns.ErrZoneAlreadyExists
	}
	z.zones = append(z.zones, s.Name)
	return nil
}

// pdNoCommit is a repository that can be read and refuses a commit while down.
type pdNoCommit struct {
	*fake.Writer
	down bool
}

func (g *pdNoCommit) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	if g.down {
		return gitwrite.Result{}, gitwrite.ErrUnavailable
	}
	return g.Writer.Commit(ctx, c)
}

// On a parent the registrar is switched by the add. A domain that the list
// cannot take is refused before that; when only the last commit fails, the
// answer says what stays, and the same request again completes the add.
func TestAddParentDomain_ChecksTheListBeforeAnythingOutside(t *testing.T) {
	const fqdn = "sov.example.test"
	t.Setenv("CATALYST_PRIMARY_DOMAIN", "")
	t.Setenv("CATALYST_EXPECTED_NS", "ns1.sov.example.test,ns2.sov.example.test")
	t.Setenv("SOVEREIGN_LB_IP", "")
	t.Setenv("POOL_DOMAIN_MANAGER_URL", "http://pool-domain-manager.parent.test")
	registrar, zones := &nsPDM{}, &pdZones{}
	h := NewWithPDM(silentLogger(), registrar)
	h.SetPowerDNSZoneClient(zones)
	dep := seedActiveDeployment(t, h, fqdn)
	add := func(git gitwrite.Writer) (int, string) {
		h.ParentDomainList = &lifecycle.ParentDomainList{Git: git, FQDN: fqdn}
		rec := httptest.NewRecorder()
		h.AddParentDomain(rec, adminRequest(http.MethodPost, "/api/v1/sovereign/parent-domains",
			strings.NewReader(`{"name":"pool.invalid","role":"org-pool","registrarKind":"dynadot","registrarToken":"tok"}`)))
		return rec.Code, rec.Body.String()
	}

	unseeded, unreadable := fake.New(), pdListGit(t, fqdn)
	t.Cleanup(unseeded.Close)
	unreadable.Put(lifecycle.FleetRepo, "clusters/"+fqdn+"/regions/beta/"+lifecycle.VariablesFile, []byte("kind: ConfigMap\ndata:\n  PARENT_DOMAINS_YAML: '{a: b}'\n"))
	for name, git := range map[string]gitwrite.Writer{"no region in the repository": unseeded, "a list that cannot be read": unreadable, "no commit library": nil} {
		if code, body := add(git); code != http.StatusBadGateway || !strings.Contains(body, "nothing was changed") {
			t.Errorf("%s: %d %s, want 502 that says nothing was changed", name, code, body)
		}
		if len(registrar.got()) != 0 || len(zones.zones) != 0 {
			t.Fatalf("%s: refused after the registrar %q and the zones %q were changed", name, registrar.got(), zones.zones)
		}
	}

	git := &pdNoCommit{Writer: pdListGit(t, fqdn), down: true}
	if code, body := add(git); code != http.StatusBadGateway || !strings.Contains(body, "add it again to complete it") {
		t.Fatalf("the last commit fails: %d %s", code, body)
	}
	if _, kept := findParentDomain(dep, "pool.invalid"); kept || len(registrar.got()) != 1 || len(zones.zones) != 1 {
		t.Fatalf("recorded %v, registrar %q, zones %q: want the outside steps done and no record", kept, registrar.got(), zones.zones)
	}
	git.down = false
	if code, body := add(git); code != http.StatusCreated {
		t.Fatalf("the second try: %d %s", code, body)
	}
	if _, kept := findParentDomain(dep, "pool.invalid"); !kept || len(git.Commits()) != 1 || len(zones.zones) != 1 {
		t.Fatalf("after the second try: recorded %v, commits %+v, zones %q", kept, git.Commits(), zones.zones)
	}
}
