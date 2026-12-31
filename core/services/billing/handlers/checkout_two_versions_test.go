package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/openova-io/openova/core/services/billing/store"
)

// olderBilling places an order the way the release before the checkout key does:
// the same statements in one transaction, under the same customer row lock, and
// without a look at the customer's earlier orders. During a rolling update such
// an instance serves beside this one, on the same database. Its code is out
// already, so this copy does not follow later changes.
func (s *keyShop) olderBilling(req checkoutRequest) error { return s.olderBillingFor(s.user, req) }

func (s *keyShop) olderBillingFor(user string, req checkoutRequest) error {
	ctx := context.Background()
	topology, err := normalizeTopology(req.Topology)
	if err != nil {
		return err
	}
	priced, err := s.h.priceOrder(ctx, req.pricing(topology))
	if err != nil {
		return err
	}
	cust, err := s.h.checkoutCustomer(ctx, user, req.TenantID)
	if err != nil {
		return err
	}
	o := req.order(cust.ID, topology, priced)
	for _, list := range []*json.RawMessage{&o.Apps, &o.Addons, &o.AddonLines} {
		if *list == nil {
			*list = json.RawMessage(`[]`)
		}
	}
	var ceiling, limit any
	if len(o.GrowCeiling) > 0 {
		ceiling = []byte(o.GrowCeiling)
	}
	if o.SpendLimitMonth != "" {
		limit = o.SpendLimitMonth
	}
	overage := o.OverageMode
	if overage == "" {
		overage = store.OverageModeCapped
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var id string
	if err := tx.QueryRowContext(ctx, `SELECT id FROM customers WHERE id = $1 FOR UPDATE`, o.CustomerID).Scan(&id); err != nil {
		return err
	}
	if err := tx.QueryRowContext(ctx,
		`INSERT INTO orders (customer_id, tenant_id, plan_id, apps, addons, topology, amount_omr, amount_baisa, status, stripe_session_id, promo_code, package_sku, price_source, addon_lines, overage_mode, grow_ceiling, spend_limit_month, prepaid_baisa, offer_version)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, NULL, NULL, NULLIF($10, ''), $11, $12, $13, $14, $15, $16, $17)
		 RETURNING id`,
		o.CustomerID, o.TenantID, o.PlanID, o.Apps, o.Addons, topology, o.AmountOMR, o.AmountBaisa, o.Status,
		o.PackageSKU, o.PriceSource, o.AddonLines, overage, ceiling, limit, o.PrepaidBaisa, o.OfferVersion,
	).Scan(&id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO credit_ledger (customer_id, amount_omr, amount_micro_omr, reason, order_id)
		 VALUES ($1, 0, $2, $3, $4)`,
		o.CustomerID, -o.AmountBaisa*store.MicroPerBaisa, "order-payment", id,
	); err != nil {
		return err
	}
	return tx.Commit()
}

// mustOlder places an order at the older billing that has to go through.
func (s *keyShop) mustOlder(req checkoutRequest) {
	s.Helper()
	if err := s.olderBilling(req); err != nil {
		s.Fatalf("the older billing refused: %v", err)
	}
}

// debited asserts how many orders were paid, by both versions together.
func (s *keyShop) debited(orders int) {
	s.Helper()
	var got, debits int
	s.scan(&got, `SELECT count(*) FROM orders`)
	s.scan(&debits, `SELECT count(*) FROM credit_ledger WHERE reason = 'order-payment'`)
	if got != orders || debits != orders {
		s.Fatalf("%d orders and %d debits, want %d of each", got, debits, orders)
	}
}

// The answer of this version is lost and the repeat reaches the older one: for
// the same Organization, or from a second device for another one, with the lists
// written in another order.
func TestTwoVersions_TheOlderOneDoesNotTakeTheMoneyAgain(t *testing.T) {
	for _, tc := range []struct {
		name          string
		first, repeat checkoutRequest
	}{
		{"the same Organization", xlFor("org-a"), xlFor("org-a")},
		{"another Organization", xlFor("org-a"), xlFor("org-b")},
		{
			"another Organization, the lists in another order",
			checkoutRequest{PlanID: "xl", TenantID: "org-a", Apps: []string{"one", "two"}},
			checkoutRequest{PlanID: "xl", TenantID: "org-b", Apps: []string{"two", "one", "two"}},
		},
		{
			"the same Organization with another cart",
			xlFor("org-a"),
			checkoutRequest{PlanID: "xl", TenantID: "org-a", Apps: []string{"one"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newKeyShop(t)
			if rec := s.post("attempt-1", tc.first); rec.Code != http.StatusOK {
				t.Fatalf("status %d %s", rec.Code, rec.Body)
			}
			if err := s.olderBilling(tc.repeat); err == nil || !strings.Contains(err.Error(), "already ordered") {
				t.Errorf("the older billing said %v, want a refusal", err)
			}
			s.debited(1)
		})
	}
}

// The older one paid and its answer is lost: this version recognises the repeat,
// and the question about the key says that the order went through.
func TestTwoVersions_AnOrderOfTheOlderOneIsKnown(t *testing.T) {
	s := newKeyShop(t)
	s.mustOlder(xlFor("org-a"))
	question := xlFor("org-a")
	question.AsksOnly = true
	s.saysOrdered(s.post("attempt-1", question), "org-a")
	s.saysOrdered(s.post("attempt-1", xlFor("org-a")), "org-a")
	s.saysOrdered(s.post("device-2", xlFor("org-b")), "org-a")
	s.debited(1)
}

// A key of its own was not paid by an order that this version placed under
// another one: the question is still answered "not placed".
func TestTwoVersions_AnOrderOfThisOneAnswersOnlyItsOwnKey(t *testing.T) {
	s := newKeyShop(t)
	if rec := s.post("attempt-1", xlFor("org-a")); rec.Code != http.StatusOK {
		t.Fatalf("status %d %s", rec.Code, rec.Body)
	}
	question := xlFor("org-a")
	question.AsksOnly = true
	if rec := s.post("attempt-2", question); !strings.Contains(rec.Body.String(), "order-not-placed") {
		t.Errorf("status %d %s, want order-not-placed", rec.Code, rec.Body)
	}
}

// The same purchase reaches both versions at the same moment.
func TestTwoVersions_BothAtOnce_OnePayment(t *testing.T) {
	noCheckoutLimit(t)
	for _, repeat := range []string{"org-a", "org-b"} {
		t.Run(repeat, func(t *testing.T) {
			s := newKeyShop(t)
			for range 25 {
				s.exec(`DELETE FROM checkout_keys`)
				s.exec(`DELETE FROM credit_ledger WHERE reason = 'order-payment'`)
				s.exec(`DELETE FROM orders`)
				request := s.request("attempt-1", s.user, xlFor("org-a"))
				var both sync.WaitGroup
				start := make(chan struct{})
				both.Add(2)
				go func() {
					defer both.Done()
					<-start
					s.h.Checkout(httptest.NewRecorder(), request)
				}()
				go func() {
					defer both.Done()
					<-start
					_ = s.olderBilling(xlFor(repeat)) // whichever comes second is refused
				}()
				close(start)
				both.Wait()
				s.debited(1)
			}
		})
	}
}

// What is no repeat goes through at both versions.
func TestTwoVersions_AnotherPurchaseGoesThrough(t *testing.T) {
	for _, tc := range []struct {
		name   string
		before func(s *keyShop)
		second checkoutRequest
	}{
		{"another cart", func(*keyShop) {}, checkoutRequest{PlanID: "xl", TenantID: "org-b", Apps: []string{"one"}}},
		// The older version cannot be told that the customer wants one more. An
		// hour after the first order it is taken for that, so that the rule does
		// not stand in the way after a return to the older release.
		{"the same one, an hour later", func(s *keyShop) {
			s.exec(`UPDATE orders SET created_at = now() - interval '61 minutes'`)
		}, xlFor("org-b")},
		{"the first Organization was deleted", func(s *keyShop) {
			s.exec(`INSERT INTO deleted_organizations (tenant_id) VALUES ('org-a')`)
		}, xlFor("org-b")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newKeyShop(t)
			if rec := s.post("attempt-1", xlFor("org-a")); rec.Code != http.StatusOK {
				t.Fatalf("status %d %s", rec.Code, rec.Body)
			}
			tc.before(s)
			s.mustOlder(tc.second)
			s.debited(2)
		})
	}

	t.Run("one more on purpose, at this version", func(t *testing.T) {
		s := newKeyShop(t)
		s.mustOlder(xlFor("org-a"))
		again := xlFor("org-b")
		again.BesidesOrder = s.saysOrdered(s.post("attempt-1", again), "org-a")
		if rec := s.post("attempt-2", again); rec.Code != http.StatusOK {
			t.Fatalf("status %d %s", rec.Code, rec.Body)
		}
		s.debited(2)
	})

	t.Run("another customer", func(t *testing.T) {
		s := newKeyShop(t)
		s.mustOlder(xlFor("org-a"))
		if err := s.olderBillingFor(s.stranger, xlFor("org-a")); err != nil {
			t.Fatalf("the older billing refused: %v", err)
		}
		s.debited(2)
	})
}

// Every instance migrates when it starts, also a database that is migrated
// already, and several may start at once.
func TestTwoVersions_MigrateAgain(t *testing.T) {
	s := newKeyShop(t)
	for range 10 {
		var starting sync.WaitGroup
		for range 4 {
			starting.Add(1)
			go func() {
				defer starting.Done()
				if err := s.h.Store.Migrate(context.Background()); err != nil {
					t.Errorf("an instance that starts beside others: %v", err)
				}
			}()
		}
		starting.Wait()
	}
	s.mustOlder(xlFor("org-a"))
	if err := s.olderBilling(xlFor("org-a")); err == nil {
		t.Error("the older billing took the money twice after a second migration")
	}
	s.debited(1)
}
