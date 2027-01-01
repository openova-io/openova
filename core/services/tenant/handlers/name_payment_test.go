package handlers

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// fakeBilling is billing's internal route. It says "not paid" about every
// Organization until answer is set.
type fakeBilling struct {
	server *httptest.Server
	mu     sync.Mutex
	answer func(w http.ResponseWriter, r *http.Request, id string)
	asked  []string // the Authorization of each question
}

const organizationsToken = "the-organizations-service"

// newBilling connects h to a fake billing, with a token file as the kubelet
// writes it.
func newBilling(t *testing.T, h *Handler) *fakeBilling {
	t.Helper()
	b := &fakeBilling{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /billing/internal/organizations/{id}/paid", func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		b.asked = append(b.asked, r.Header.Get("Authorization"))
		answer := b.answer
		b.mu.Unlock()
		if answer == nil {
			answer = saysPaid(false)
		}
		answer(w, r, r.PathValue("id"))
	})
	b.server = httptest.NewServer(mux)
	t.Cleanup(b.server.Close)
	h.BillingURL = b.server.URL
	h.BillingTokenFile = filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(h.BillingTokenFile, []byte(organizationsToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return b
}

func saysPaid(paid bool) func(http.ResponseWriter, *http.Request, string) {
	word := map[bool]string{true: "true", false: "false"}[paid]
	return func(w http.ResponseWriter, _ *http.Request, id string) {
		_, _ = io.WriteString(w, `{"organization_id":"`+id+`","paid":`+word+`}`)
	}
}

func answers(status int, body string) func(http.ResponseWriter, *http.Request, string) {
	return func(w http.ResponseWriter, _ *http.Request, _ string) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

// wantKept: the first order is still there with its owner's row, and nothing else.
func (f *storefront) wantKept(t *testing.T, id string) {
	t.Helper()
	rows, members := f.db.all("tenants"), f.db.all("members")
	if len(rows) != 1 || rows[0]["_id"] != id || len(members) != 1 || members[0]["tenant_id"] != id {
		t.Errorf("records %v, members %v; want those of the first order alone", rows, members)
	}
}

// The hold of an order is over and it carries no mark of a launch. Billing
// holds it as paid: the name stays the payer's, a stranger hears what he hears
// of every name in use, and the launch that arrives late finds its record.
func TestName_OfAPaidOrderThatWasNeverLaunched(t *testing.T) {
	f := newStorefront(t, 200, platformFree)
	_, id := f.order(t, "payer")
	f.wait(id, 1000*time.Hour)
	f.billing.answer = saysPaid(true)

	f.wantCheck(t, false, nameHeld)
	rec := f.place("stranger", true)
	if answer := decode(t, rec); rec.Code != http.StatusConflict || answer["error"] != slugTaken {
		t.Errorf("the stranger's order: %d %v; want 409 %q", rec.Code, answer, slugTaken)
	}
	f.wantKept(t, id)
	for _, as := range f.billing.asked {
		if as != "Bearer "+organizationsToken {
			t.Errorf("billing was asked as %q; want this service's own token", as)
		}
	}
	if len(f.billing.asked) != 2 {
		t.Errorf("billing was asked %d times; want once for the check and once for the order", len(f.billing.asked))
	}
	if launched := f.launch(t, id); launched != true {
		t.Errorf("the payer's launch: %v", launched)
	}
}

// Without a clear answer of billing nobody gets the name and nothing is
// removed; the next try, with an answer, succeeds.
func TestName_WhenBillingDoesNotSay(t *testing.T) {
	for name, broken := range map[string]func(t *testing.T, f *storefront){
		"unreachable": func(_ *testing.T, f *storefront) { f.billing.server.Close() },
		"no answer in time": func(_ *testing.T, f *storefront) {
			f.billing.answer = func(_ http.ResponseWriter, r *http.Request, _ string) { <-r.Context().Done() }
		},
		"no token to ask with": func(t *testing.T, f *storefront) { f.h.BillingTokenFile = filepath.Join(t.TempDir(), "none") },
		"it refuses the token": func(_ *testing.T, f *storefront) { f.billing.answer = answers(401, `{"error":"unauthenticated"}`) },
		"it has no such route": func(_ *testing.T, f *storefront) { f.billing.answer = answers(404, `{"error":"no paid order"}`) },
		"its orders cannot be read": func(_ *testing.T, f *storefront) {
			f.billing.answer = func(w http.ResponseWriter, r *http.Request, id string) {
				w.WriteHeader(http.StatusInternalServerError)
				saysPaid(false)(w, r, id)
			}
		},
		"nonsense": func(_ *testing.T, f *storefront) { f.billing.answer = answers(200, `<html>`) },
		"no word on it": func(_ *testing.T, f *storefront) {
			f.billing.answer = func(w http.ResponseWriter, _ *http.Request, id string) {
				_, _ = io.WriteString(w, `{"organization_id":"`+id+`"}`)
			}
		},
		"about another Organization": func(_ *testing.T, f *storefront) {
			f.billing.answer = answers(200, `{"organization_id":"other","paid":false}`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newStorefront(t, 200, platformFree)
			_, id := f.order(t, "payer")
			f.wait(id, nameHeldFor+time.Minute)
			broken(t, f)
			began := time.Now()
			if code, answer := f.check(t, "acme"); code != http.StatusServiceUnavailable || answer["available"] != nil {
				t.Errorf("the check: %d %v; want 503 without an answer", code, answer)
			}
			rec := f.place("stranger", true)
			if answer := decode(t, rec); rec.Code != http.StatusServiceUnavailable || answer["error"] != nameNotChecked {
				t.Errorf("the stranger's order: %d %v; want 503 %q", rec.Code, answer, nameNotChecked)
			}
			if took := time.Since(began); took > 2*paymentWait+2*time.Second {
				t.Errorf("two answers took %s", took)
			}
			f.wantKept(t, id)

			f.billing = newBilling(t, f.h)
			if code, next := f.order(t, "stranger"); code != http.StatusCreated || next == id {
				t.Errorf("the next try: %d %s; want 201 and a new order", code, next)
			}
		})
	}
}

// Two ended orders have the name and only the second was paid: the first is not
// removed on the way to that answer.
func TestName_NothingIsRemovedBeforeEveryAnswer(t *testing.T) {
	f := newStorefront(t, 200, platformFree)
	_, first := f.order(t, "u-1")
	second := &store.Tenant{Slug: "acme", OwnerID: "payer", Status: statusPendingPayment}
	if err := f.h.Store.(*store.Store).CreateTenant(context.Background(), second); err != nil {
		t.Fatal(err)
	}
	f.wait(first, nameHeldFor+time.Minute)
	f.wait(second.ID, nameHeldFor+time.Minute)
	f.billing.answer = func(w http.ResponseWriter, r *http.Request, id string) {
		saysPaid(id == second.ID)(w, r, id)
	}
	if code, _ := f.order(t, "stranger"); code != http.StatusConflict {
		t.Errorf("the stranger's order: %d; want 409", code)
	}
	if rows := f.db.all("tenants"); len(rows) != 2 {
		t.Errorf("%d records; want both", len(rows))
	}
}

// Billing is asked only about an order whose hold is over, and the owner's own
// is never in question.
func TestName_BillingIsAskedOnlyAfterTheHold(t *testing.T) {
	f := newStorefront(t, 200, platformFree)
	_, id := f.order(t, "u-1")
	f.wait(id, nameHeldFor-time.Minute)
	f.wantCheck(t, false, nameHeld)
	f.order(t, "u-2")
	f.wait(id, nameHeldFor+time.Minute)
	if code, again := f.order(t, "u-1"); code != http.StatusOK || again != id {
		t.Errorf("placed again: %d %s", code, again)
	}
	if len(f.billing.asked) != 0 {
		t.Errorf("billing was asked %d times; want none", len(f.billing.asked))
	}
}

// A paid order whose launch was taken back is placed again by its payer: it
// stays marked as launched, and no later answer of billing gives its name away.
func TestName_ThePaidOrderPlacedAgainKeepsItsMark(t *testing.T) {
	f := newStorefront(t, 200, platformFree)
	_, id := f.order(t, "payer")
	f.h.Producer = failingProducer{}
	f.launch(t, id)
	taken := func(when string) {
		t.Helper()
		row, err := f.h.organizations().GetTenant(context.Background(), id)
		if err != nil || row == nil || row.Status != statusPendingPayment || !row.LaunchedOnce() {
			t.Fatalf("%s: %+v, %v; want a marked order that waits for its launch", when, row, err)
		}
	}
	taken("the launch was taken back")
	f.h.Producer = f.sent
	if code, again := f.order(t, "payer"); code != http.StatusOK || again != id {
		t.Fatalf("placed again: %d %s; want 200 and the same order", code, again)
	}
	taken("placed again")

	f.wait(id, 1000*time.Hour)
	if code, _ := f.order(t, "stranger"); code != http.StatusConflict {
		t.Errorf("the stranger's order: %d; want 409", code)
	}
	f.wantKept(t, id)
	if launched := f.launch(t, id); launched != true {
		t.Errorf("the next launch: %v", launched)
	}
	if row, err := f.h.organizations().GetTenant(context.Background(), id); err != nil || row.LaunchedOnce() {
		t.Errorf("after the launch: %+v, %v; want no mark of the one before", row, err)
	}
}

// An order that got a record of the same name beside it while it was stored is
// taken back, also when the hold of that record is over: nobody asked billing
// about it.
func TestName_AnEndedOrderThatWasNotRemovedStillCounts(t *testing.T) {
	f := newStorefront(t, 200, platformFree)
	other := &store.Tenant{Slug: "acme", OwnerID: "payer", Status: statusPendingPayment}
	var once sync.Once
	f.db.onInsert = func(collection string) {
		if collection != "tenants" {
			return
		}
		once.Do(func() {
			f.db.onInsert = nil
			if err := f.h.Store.(*store.Store).CreateTenant(context.Background(), other); err != nil {
				t.Error(err)
			}
			f.wait(other.ID, 1000*time.Hour)
		})
	}
	if code, _ := f.order(t, "stranger"); code != http.StatusConflict {
		t.Errorf("the stranger's order: %d; want 409", code)
	}
	if rows := f.db.all("tenants"); len(rows) != 1 || rows[0]["_id"] != other.ID {
		t.Errorf("the records are %v; want the other order's alone", rows)
	}
}

// afterAWhile answers as next does, after d or when the caller has gone.
func afterAWhile(d time.Duration, next func(http.ResponseWriter, *http.Request, string)) func(http.ResponseWriter, *http.Request, string) {
	return func(w http.ResponseWriter, r *http.Request, id string) {
		select {
		case <-time.After(d):
			next(w, r, id)
		case <-r.Context().Done():
		}
	}
}

// Billing has two seconds. An answer within them counts; a later one, also
// "not paid", gives no name away. The times are written out here: another
// paymentWait fails this test.
func TestName_BillingHasTwoSeconds(t *testing.T) {
	for name, tc := range map[string]struct {
		after time.Duration
		want  int
	}{
		"in time":  {1700 * time.Millisecond, http.StatusCreated},
		"too late": {2300 * time.Millisecond, http.StatusServiceUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newStorefront(t, 200, platformFree)
			_, id := f.order(t, "payer")
			f.wait(id, nameHeldFor+time.Minute)
			f.billing.answer = afterAWhile(tc.after, saysPaid(false))
			if code, _ := f.order(t, "stranger"); code != tc.want {
				t.Errorf("the stranger's order: %d; want %d", code, tc.want)
			}
			if tc.want != http.StatusCreated {
				f.wantKept(t, id)
			}
		})
	}
}

// list is what user reads in his own list of Organizations.
func (f *storefront) list(t *testing.T, user string) []map[string]any {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/organizations", nil)
	req = req.WithContext(middleware.WithClaims(context.Background(), map[string]any{"sub": user}))
	rec := httptest.NewRecorder()
	f.h.ListOrgs(rec, req)
	var list []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &list); rec.Code != http.StatusOK || err != nil {
		t.Fatalf("the list: %d %s", rec.Code, rec.Body)
	}
	return list
}

// The customer comes back to an order that is paid and not installed: his list
// says so and his next order is answered with it, whether its launch arrived or
// not. A stranger hears of a name in use, and an Organization that runs is taken.
func TestName_ThePayerReadsThatItIsPaid(t *testing.T) {
	for name, tc := range map[string]struct {
		prepare func(f *storefront, id string)
		payer   string
		listed  any
	}{
		"its launch has not arrived, and its domain is another": {func(f *storefront, id string) {
			f.billing.answer = saysPaid(true)
			f.db.set("tenants", id, "parent_domain", "gone.example")
		}, slugPaid, true},
		"being installed": {func(f *storefront, id string) { f.launch(t, id) }, slugPaid, true},
		"its installation failed": {func(f *storefront, id string) {
			f.launch(t, id)
			f.db.set("tenants", id, "status", statusFailed)
		}, slugPaid, true},
		"installed": {func(f *storefront, id string) {
			f.launch(t, id)
			f.db.set("tenants", id, "status", statusActive)
		}, slugTaken, nil},
		"not paid, under another domain": {func(f *storefront, id string) { f.db.set("tenants", id, "parent_domain", "gone.example") },
			`You already hold "acme" from an order that is not paid yet, under a domain that is no longer offered. Choose another name.`, nil},
	} {
		t.Run(name, func(t *testing.T) {
			f := newStorefront(t, 200, platformFree)
			_, id := f.order(t, "payer")
			tc.prepare(f, id)
			rec := f.place("payer", true)
			answer := decode(t, rec)
			if rec.Code != http.StatusConflict || answer["error"] != tc.payer || (answer["code"] == orderPaid) != (tc.payer == slugPaid) {
				t.Errorf("the payer's order: %d %v; want 409 %q", rec.Code, answer, tc.payer)
			}
			if list := f.list(t, "payer"); len(list) != 1 || list[0]["paid_not_installed"] != tc.listed {
				t.Errorf("his list: %v; want paid_not_installed %v", list, tc.listed)
			}
			if answer := decode(t, f.place("stranger", true)); answer["error"] != slugTaken {
				t.Errorf("the stranger reads %v; want %q", answer, slugTaken)
			}
			f.wantKept(t, id)
		})
	}
}

// Without an answer of billing nobody tells the payer that his order is not
// paid, and his list still comes, within billing's two seconds.
func TestName_ThePayerWhenBillingDoesNotSay(t *testing.T) {
	f := newStorefront(t, 200, platformFree)
	_, id := f.order(t, "payer")
	f.db.set("tenants", id, "parent_domain", "gone.example")
	f.billing.answer = afterAWhile(time.Minute, saysPaid(true))
	rec := f.place("payer", true)
	if answer := decode(t, rec); rec.Code != http.StatusServiceUnavailable || answer["error"] != nameNotChecked {
		t.Errorf("the payer's order: %d %v; want 503 %q", rec.Code, answer, nameNotChecked)
	}
	began := time.Now()
	if list := f.list(t, "payer"); len(list) != 1 || list[0]["paid_not_installed"] != nil {
		t.Errorf("his list: %v; want the order without a word on its payment", list)
	}
	if took := time.Since(began); took > 4*time.Second {
		t.Errorf("his list took %s", took)
	}
	f.wantKept(t, id)
}
