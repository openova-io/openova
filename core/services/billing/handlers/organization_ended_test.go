package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/shared/events"
)

// reportOf is the Organization controller's report of a deletion: its id is the
// slug, and tenant_id, when the Organization carried one, the record's id.
func reportOf(slug, tenantID string) *events.Event {
	body := map[string]string{"id": slug, "slug": slug}
	if tenantID != "" {
		body["tenant_id"] = tenantID
	}
	payload, _ := json.Marshal(body)
	return &events.Event{ID: "uid-1-start", Type: "tenant.deleted", Source: organizationController,
		TenantID: slug, Timestamp: time.Now(), Data: payload}
}

func (s *keyShop) hear(e *events.Event) {
	s.Helper()
	if err := (&TenantConsumer{Store: s.h.Store}).handleTenantDeleted(context.Background(), e); err != nil {
		s.Fatal(err)
	}
}

// money is everything billing keeps of what was bought and paid, but the mark
// of a deletion.
func (s *keyShop) money() (kept string) {
	s.Helper()
	s.scan(&kept, `SELECT
		(SELECT string_agg(row_to_json(o)::text, E'\n' ORDER BY o.id) FROM orders o) || E'\n' ||
		(SELECT string_agg((to_jsonb(l) - 'status')::text, E'\n' ORDER BY l.id) FROM credit_ledger l)`)
	return kept
}

func (s *keyShop) marked(org string) (n int) {
	s.Helper()
	s.scan(&n, `SELECT count(*) FROM credit_ledger l JOIN customers c ON c.id = l.customer_id
		WHERE c.tenant_id = $1 AND l.status = 'tenant_deleted'`, org)
	return n
}

// An Organization deleted in the console: its bill is closed by the id of its
// record, every row of it stays readable, and the customer of another
// Organization keeps an open one. A second delivery changes nothing.
func TestEndedElsewhere_TheBillIsClosedAndKept(t *testing.T) {
	s := newKeyShop(t)
	if rec := s.post("k1", xlFor("org-a")); rec.Code != http.StatusOK {
		t.Fatalf("the order: %d %s", rec.Code, rec.Body)
	}
	s.exec(`UPDATE customers SET tenant_id = 'org-a'`)
	s.exec(`INSERT INTO customers (user_id, tenant_id, email) VALUES ('neighbour', 'org-of-acme-2', 'neighbour@example.com')`)
	s.exec(`INSERT INTO credit_ledger (customer_id, amount_omr, amount_micro_omr, reason)
		SELECT id, 5, 5000000, 'grant' FROM customers WHERE user_id = 'neighbour'`)
	before := s.money()

	for range 2 {
		s.hear(reportOf("acme", "org-a"))
		deleted, err := s.h.Store.OrganizationDeleted(context.Background(), "org-a")
		if err != nil || !deleted {
			t.Fatalf("billing does not know the deletion: %v, %v", deleted, err)
		}
		var ids int
		if s.scan(&ids, `SELECT count(*) FROM deleted_organizations`); ids != 1 {
			t.Errorf("%d Organizations are marked as deleted, want the one", ids)
		}
		if s.marked("org-a") == 0 || s.marked("org-of-acme-2") != 0 {
			t.Errorf("%d rows of the deleted Organization marked and %d of the other, want all and none", s.marked("org-a"), s.marked("org-of-acme-2"))
		}
		if after := s.money(); after != before {
			t.Errorf("the orders and the credit account changed:\n%s\nwere\n%s", after, before)
		}
	}
	// The closed order is no purchase the customer still has.
	s.status["org-a"] = answers(http.StatusOK, `{"status":"deleted"}`)
	if rec := s.post("k2", xlFor("org-b")); rec.Code != http.StatusOK {
		t.Errorf("the customer cannot order again: %d %s", rec.Code, rec.Body)
	}
	s.paid(2)
}

// A report by the name alone marks nothing: the mark is for good, and the next
// Organization of the name would carry it. An Organization billing never knew
// ends quietly.
func TestEndedElsewhere_ANameMarksNobody(t *testing.T) {
	s := newKeyShop(t)
	s.post("k1", xlFor("org-a"))
	s.exec(`UPDATE customers SET tenant_id = 'acme'`) // whatever is kept by a name
	s.hear(reportOf("acme", ""))
	var ids int
	if s.scan(&ids, `SELECT count(*) FROM deleted_organizations`); ids != 0 || s.marked("acme") != 0 {
		t.Errorf("%d Organizations and %d rows marked by a name, want none", ids, s.marked("acme"))
	}
	before := s.money()
	s.hear(reportOf("other", "no-such-record"))
	if s.marked("acme") != 0 || s.money() != before {
		t.Error("an unknown Organization changed the bill of another one")
	}
}

// The order of the tenant service names the record as its id, as before.
func TestEndedElsewhere_TheOrderStillClosesByItsID(t *testing.T) {
	s := newKeyShop(t)
	order := mkTenantDeletedEvent("org-a", "acme")
	order.Source = "tenant-service"
	s.hear(order)
	if deleted, err := s.h.Store.OrganizationDeleted(context.Background(), "org-a"); err != nil || !deleted {
		t.Errorf("deleted %v, %v; want it recorded", deleted, err)
	}
}
