package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
)

// A domain added through the API stands in the list the kit's charts read, and
// a domain that cannot be listed is not added at all (SVC-677).
func TestAddParentDomain_ListsItForTheInstallation(t *testing.T) {
	const fqdn = "sov.example.test"
	const path = "clusters/" + fqdn + "/regions/alpha/" + lifecycle.VariablesFile
	t.Setenv("CATALYST_PRIMARY_DOMAIN", "")
	t.Setenv("POOL_DOMAIN_MANAGER_URL", "")
	git := fake.New()
	t.Cleanup(git.Close)
	git.Put(lifecycle.FleetRepo, path, []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: sovereign-variables\ndata:\n"+
		"  PARENT_DOMAINS_YAML: '[{name: \""+fqdn+"\", role: \"primary\"}]'\n"))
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
