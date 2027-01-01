package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/openova-io/openova/core/services/billing/store"
)

// TestLaunchPaidOrg_LaunchesDeferredOrgOnSettlement is the billing half
// of the #4956 settlement gate. launchPaidOrg is the SINGLE point the
// settlement path (credit-only checkout) reaches, so it must POST the
// tenant-service internal launch endpoint — the ONLY caller that can launch a deferred (pending_payment)
// funnel Org. If this call were missing, a paid funnel Org would never
// provision (on a Sovereign the order.placed event alone is a no-op observer).
//
// A checkout that 400s never reaches this function, so the Org stays parked —
// that is the integrity guarantee this test locks in from the billing side.
func TestLaunchPaidOrg_LaunchesDeferredOrgOnSettlement(t *testing.T) {
	const tenantID = "tid-235"

	var (
		mu         sync.Mutex
		launchHits int
		launchPath string
		launchVerb string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/launch"):
			mu.Lock()
			launchHits++
			launchPath = r.URL.Path
			launchVerb = r.Method
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"` + tenantID + `","launched":true,"status":"provisioning"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	h := &Handler{TenantURL: srv.URL}

	order := &store.Order{
		ID: "order-1", CustomerID: "cust-1", TenantID: tenantID,
		PlanID: "plan-m", AmountOMR: 0, Status: "completed",
	}

	if got, err := h.launchPaidOrg(order); err != nil || got != launchStarts {
		t.Fatalf("launch = %v, %v; want it taken", got, err)
	}

	// The deferred Org was launched via the internal endpoint.
	mu.Lock()
	defer mu.Unlock()
	if launchHits != 1 {
		t.Fatalf("expected exactly 1 launch POST on settlement, got %d", launchHits)
	}
	if launchVerb != http.MethodPost {
		t.Errorf("launch must be a POST, got %s", launchVerb)
	}
	wantPath := "/tenant/internal/tenants/" + tenantID + "/launch"
	if launchPath != wantPath {
		t.Errorf("launch path: got %q, want %q", launchPath, wantPath)
	}
}

// TestLaunchTenant_NoopWhenTenantURLUnset proves the settlement launch call is
// inert when the tenant URL isn't wired (Catalyst-Zero / tests) — it must never
// panic or block, mirroring the guard of the other calls to the tenant service.
func TestLaunchTenant_NoopWhenTenantURLUnset(t *testing.T) {
	h := &Handler{}
	// TenantURL empty → no-op, must not panic. #6242: the no-op reports nil,
	// not an error — an unwired Catalyst-Zero loop has nothing to retry, and
	// reporting failure here would make the reconciler log an outage forever.
	if _, err := h.launchTenant(context.Background(), &store.Order{ID: "o", TenantID: "tid"}); err != nil {
		t.Fatalf("launchTenant with empty TenantURL = %v, want nil", err)
	}
	// A nil order (nothing settled) is the same no-op, never a panic.
	if _, err := (&Handler{TenantURL: "http://tenant.invalid"}).launchTenant(context.Background(), nil); err != nil {
		t.Fatalf("launchTenant with nil order = %v, want nil", err)
	}
}
