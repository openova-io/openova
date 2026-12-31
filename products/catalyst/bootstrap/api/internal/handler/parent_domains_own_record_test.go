package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// handedOver is an adopted record with one domain of its own in the pool.
func handedOver(id, fqdn, pool, lbIP string) *Deployment {
	dep := recordOf(id, fqdn)
	now := time.Now()
	dep.AdoptedAt = &now
	dep.Request.ParentDomains = []provisioner.ParentDomain{{Name: pool, Role: provisioner.ParentDomainRoleOrgPool}}
	dep.Result = &provisioner.Result{LoadBalancerIP: lbIP}
	return dep
}

func parentDomainNames(t *testing.T, h *Handler) (names []string) {
	t.Helper()
	w := httptest.NewRecorder()
	newParentDomainsRouter(h).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/sovereign/parent-domains", nil))
	var page struct {
		Items []ParentDomain `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || w.Code != http.StatusOK {
		t.Fatalf("%d %v %s", w.Code, err, w.Body.String())
	}
	for _, it := range page.Items {
		names = append(names, it.Name)
	}
	return names
}

// TestTheParentDomainsAreTheSovereignsOwn: a handed-over child whose name
// sorts first is never taken for the parent, whether the parent's own record
// is there or not, and a removal leaves the child's record alone.
func TestTheParentDomainsAreTheSovereignsOwn(t *testing.T) {
	t.Setenv("CATALYST_PRIMARY_DOMAIN", "")
	t.Setenv("CATALYST_EXPECTED_NS", "")
	t.Setenv("SOVEREIGN_LB_IP", "")
	t.Setenv("SOVEREIGN_FQDN", parentFQDN)
	h := NewWithPDM(silentLogger(), &fakePDM{})
	child := handedOver("child1", "a-child.example.test", "pool-of-child.example", "192.0.2.1")
	h.deployments.Store("child1", child)

	if got := parentDomainNames(t, h); !slices.Equal(got, []string{parentFQDN}) {
		t.Errorf("without its own record the page shows %v", got)
	}
	if got := h.lookupSovereignLBIP(); got != "" {
		t.Errorf("without its own record the address is %q", got)
	}

	h.deployments.Store("own", handedOver("own", parentFQDN, "pool-of-parent.example", "192.0.2.2"))
	if got := parentDomainNames(t, h); !slices.Equal(got, []string{parentFQDN, "pool-of-parent.example"}) {
		t.Errorf("the page shows %v", got)
	}
	if got := h.expectedNSFor(""); !slices.Equal(got, []string{"ns1." + parentFQDN, "ns2." + parentFQDN}) {
		t.Errorf("the name servers: %v", got)
	}
	if got := h.lookupSovereignLBIP(); got != "192.0.2.2" {
		t.Errorf("the address of the name servers: %q", got)
	}

	w := httptest.NewRecorder()
	newParentDomainsRouter(h).ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/api/v1/sovereign/parent-domains/pool-of-child.example", nil))
	if w.Code != http.StatusNotFound || len(child.Request.ParentDomains) != 1 {
		t.Errorf("a removal reached the child's record: %d, %v", w.Code, child.Request.ParentDomains)
	}
}

// TestTheFirstParentTakesNoChildForItself: it runs on none of its deployments.
func TestTheFirstParentTakesNoChildForItself(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "")
	t.Setenv("CATALYST_PRIMARY_DOMAIN", "first.example.test")
	h := NewWithPDM(silentLogger(), &fakePDM{})
	h.deployments.Store("child1", handedOver("child1", "a-child.example.test", "pool-of-child.example", ""))
	if got := parentDomainNames(t, h); !slices.Equal(got, []string{"first.example.test"}) {
		t.Errorf("the page shows %v", got)
	}
}
