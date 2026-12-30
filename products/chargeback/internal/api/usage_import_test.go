package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/openova-io/openova/products/chargeback/internal/collector"
	"github.com/openova-io/openova/products/chargeback/internal/collector/focusfile"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// The handler reaches the file kind only through the collector registry, so
// the tests register it the way the main program does. Its writer is the
// store of the test that runs, which setupAPI's caller hands over with
// useUsageStore: the registry is process-wide and outlives one test's store.
type usageForwarder struct{}

var (
	usageMu          sync.Mutex
	activeUsageStore *store.Store
)

func (usageForwarder) ImportUsage(ctx context.Context, sourceID string, recs []store.UsageRecord) (int, error) {
	usageMu.Lock()
	st := activeUsageStore
	usageMu.Unlock()
	if st == nil {
		return 0, errors.New("this test gave the file kind no store to write the bill file to")
	}
	return st.ImportUsage(ctx, sourceID, recs)
}

// useUsageStore makes st the store the file kind writes to.
func useUsageStore(st *store.Store) {
	usageMu.Lock()
	activeUsageStore = st
	usageMu.Unlock()
}

func init() { collector.Register(&focusfile.Plugin{Store: usageForwarder{}}) }

// Importing a bill file writes a source's ledger, which is customers.manage:
// every role without it is refused before any query runs (nil store), and
// the refusal names the permission. A request without a session is 401.
func TestAuthorizationUsageImportRefusals(t *testing.T) {
	h := newAuthzHandler()
	a := "11111111-1111-1111-1111-111111111111"
	sov := func(role string) *store.Session {
		return &store.Session{Email: role + "@nc.example", Role: role, Roles: []store.RoleBinding{{Role: role, ScopeKind: store.ScopeKindSovereign}}}
	}
	cust := func(role string) *store.Session {
		return &store.Session{Email: role + "@a.example", Role: role, CustomerID: &a, Roles: []store.RoleBinding{{Role: role, ScopeKind: store.ScopeKindCustomer, CustomerID: &a}}}
	}
	path := "/api/v1/sources/22222222-2222-2222-2222-222222222222/usage/import"
	for _, tc := range []struct {
		name string
		sess *store.Session
	}{
		{"finance-viewer", sov(store.RoleFinanceViewer)},
		{"customer-owner", cust(store.RoleCustomerOwner)},
		{"customer-billing", cust(store.RoleCustomerBilling)},
		{"customer-viewer", cust(store.RoleCustomerViewer)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := do(t, h, tc.sess, "POST", path, "")
			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "customers.manage") {
				t.Fatalf("%s imports a bill file = %d %s; want 403 naming customers.manage", tc.name, rec.Code, rec.Body.String())
			}
		})
	}
	if rec := do(t, h, nil, "POST", path, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("an import without a session = %d %s; want 401", rec.Code, rec.Body.String())
	}
}
