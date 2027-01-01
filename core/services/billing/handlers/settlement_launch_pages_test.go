package handlers

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/openova-io/openova/core/services/billing/store"
)

// backlog is a billing service on a real database with paid orders whose launch
// never arrived, and the organizations service they are offered to.
type backlog struct {
	*keyShop
	rec *SettlementLaunchReconciler
	mu  sync.Mutex
	// offers counts the launches asked for by Organization.
	offers map[string]int
	total  int
	// says answers the n-th launch; "" is an organizations service that is away.
	says func(n int) string
}

func newBacklog(t *testing.T, paid int) *backlog {
	t.Helper()
	b := &backlog{keyShop: newKeyShop(t), offers: map[string]int{}}
	b.says = func(int) string { return "provisioning" }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/tenant/internal/tenants/"), "/launch")
		b.mu.Lock()
		b.offers[id]++
		b.total++
		status := b.says(b.total)
		b.mu.Unlock()
		if status == "" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = fmt.Fprintf(w, `{"id":%q,"launched":true,"status":%q}`, id, status)
	}))
	t.Cleanup(srv.Close)
	b.h.TenantURL = srv.URL
	b.rec = &SettlementLaunchReconciler{Store: b.h.Store, Launcher: b.h}
	for i := range paid {
		b.pay(fmt.Sprintf("org-%03d", i), "1 hour")
	}
	return b
}

func (b *backlog) pay(organization, ago string) {
	b.Helper()
	var customer string
	b.scan(&customer, `SELECT id FROM customers LIMIT 1`)
	o := &store.Order{CustomerID: customer, TenantID: organization, PlanID: "plan-of-" + organization, AmountOMR: 1, Status: "completed", PriceSource: "offer:0"}
	if err := b.h.Store.CreateOrder(context.Background(), o); err != nil {
		b.Fatal(err)
	}
	b.exec(`UPDATE orders SET created_at = now() - $1::interval WHERE id = $2`, ago, o.ID)
}

// wantEachOnce: every one of the paid orders was offered, and once.
func (b *backlog) wantEachOnce(paid int) {
	b.Helper()
	if len(b.offers) != paid || b.total != paid {
		b.Errorf("%d launches of %d Organizations; want one for each of %d", b.total, len(b.offers), paid)
	}
}

// One pass offers every paid order, not only the first hundred, and each once.
func TestSettlementLaunch_APassReadsEveryPaidOrder(t *testing.T) {
	for _, paid := range []int{0, 1, 99, 100, 101, 200, 250} {
		t.Run(fmt.Sprint(paid), func(t *testing.T) {
			b := newBacklog(t, paid)
			if delivered := b.rec.Sweep(context.Background()); delivered != paid {
				t.Errorf("delivered %d; want %d", delivered, paid)
			}
			b.wantEachOnce(paid)
		})
	}
}

// No age of a paid order keeps it out, behind a hundred newer ones as well.
func TestSettlementLaunch_APassReadsOldOrdersToo(t *testing.T) {
	b := newBacklog(t, 100)
	b.pay("org-almost-a-day", "23 hours 59 minutes")
	b.pay("org-a-day", "24 hours 1 minute")
	b.rec.Sweep(context.Background())
	b.wantEachOnce(102)
}

// The organizations service is away: a pass ends with its first page, and the
// next one begins with the orders it did not reach.
func TestSettlementLaunch_APassEndsWhenNobodyAnswers(t *testing.T) {
	b := newBacklog(t, 150)
	b.says = func(int) string { return "" }
	if delivered := b.rec.Sweep(context.Background()); delivered != 0 || b.total != 100 {
		t.Errorf("delivered %d after %d launches; want 0 after one page", delivered, b.total)
	}
	before := b.total
	b.says = func(n int) string {
		if n > before+50 {
			return ""
		}
		return "provisioning"
	}
	b.rec.Sweep(context.Background())
	if len(b.offers) != 150 {
		t.Errorf("%d Organizations were offered after two passes; want 150", len(b.offers))
	}
}

// An order is paid while a pass runs: the pass ends, and the order is offered by
// it or by the next one.
func TestSettlementLaunch_APaymentArrivesDuringAPass(t *testing.T) {
	b := newBacklog(t, 101)
	b.says = func(n int) string {
		if n == 50 {
			b.pay("org-new", "0 seconds")
		}
		return "active"
	}
	b.rec.Sweep(context.Background())
	b.rec.Sweep(context.Background())
	b.wantEachOnce(102)
}

// What the pass did cannot be written down, so the same page comes again: the
// pass ends and offers nothing twice.
func TestSettlementLaunch_APassEndsWhenNothingIsWrittenDown(t *testing.T) {
	tenantSvc, srv := newFlakyTenantService(true)
	defer srv.Close()
	full := make([]store.Order, DefaultSettlementLaunchBatch)
	for i := range full {
		full[i] = store.Order{ID: fmt.Sprint("o-", i), TenantID: fmt.Sprint("t-", i), Status: "completed"}
	}
	same := &fakeAwaitingLaunchStore{orders: full}
	rec := &SettlementLaunchReconciler{Store: same, Launcher: &Handler{TenantURL: srv.URL}}
	if delivered := rec.Sweep(context.Background()); delivered != len(full) || len(tenantSvc.launches()) != len(full) || same.calls != 2 {
		t.Errorf("delivered %d with %d launches from %d pages; want %d, each once, from 2", delivered, len(tenantSvc.launches()), same.calls, len(full))
	}
}
