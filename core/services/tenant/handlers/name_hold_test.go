package handlers

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/openova-io/openova/core/services/shared/middleware"
)

// storefront is the tenant service over a database in memory, beside a platform
// that gives one answer about every name and a billing that holds no paid order.
type storefront struct {
	h       *Handler
	billing *fakeBilling
	db      *fakeDatabase
	sent    *recordingProducer
	askedAs []string // the Authorization of each question to the platform
}

const (
	platformFree = `{"taken":false}`
	platformHas  = `{"taken":true}`
)

func newStorefront(t *testing.T, status int, platform string) *storefront {
	t.Helper()
	f := &storefront{sent: &recordingProducer{}}
	var mu sync.Mutex
	provisioning := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		f.askedAs = append(f.askedAs, r.Header.Get("Authorization"))
		mu.Unlock()
		w.WriteHeader(status)
		_, _ = io.WriteString(w, platform)
	}))
	t.Cleanup(provisioning.Close)
	s, db := newStore(t)
	f.db, f.h = db, &Handler{Pool: testPool, Store: s, Producer: f.sent, ProvisioningURL: provisioning.URL, Offer: soldOffer(t)}
	f.billing = newBilling(t, f.h)
	return f
}

// check is the storefront's name check of a visitor who has not signed in.
func (f *storefront) check(t *testing.T, slug string) (code int, answer map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/tenant/check-slug/"+slug, nil)
	req.SetPathValue("slug", slug)
	rec := httptest.NewRecorder()
	f.h.CheckSlug(rec, req)
	return rec.Code, decode(t, rec)
}

// order places the storefront's order of the name acme for user.
func (f *storefront) order(t *testing.T, user string) (code int, id string) {
	t.Helper()
	rec := f.place(user, true)
	id, _ = decode(t, rec)["id"].(string)
	return rec.Code, id
}

// place sends the storefront's order with its old field, or without it.
func (f *storefront) place(user string, oldField bool) *httptest.ResponseRecorder {
	body := `{"slug":"acme","name":"Acme","plan_id":"s"}`
	if oldField {
		body = `{"slug":"acme","name":"Acme","plan_id":"s","defer_launch":true}`
	}
	req := httptest.NewRequest(http.MethodPost, "/tenant/orgs", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+user)
	req = req.WithContext(middleware.WithClaims(context.Background(), map[string]any{"sub": user}))
	rec := httptest.NewRecorder()
	f.h.CreateOrg(rec, req)
	return rec
}

// refusal is what billing is told when it asks whether the order may be paid.
func (f *storefront) refusal(t *testing.T, id string) (code int, sentence any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.SetPathValue("id", id)
	rec := httptest.NewRecorder()
	f.h.InternalGetSubdomain(rec, req)
	return rec.Code, decode(t, rec)["payment_refusal"]
}

func (f *storefront) launch(t *testing.T, id string) any {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"order_id":"o-1"}`))
	req.SetPathValue("id", id)
	rec := httptest.NewRecorder()
	f.h.InternalLaunchTenant(rec, req)
	return decode(t, rec)["launched"]
}

func (f *storefront) wait(id string, passed time.Duration) {
	f.db.set("tenants", id, "updated_at", bson.NewDateTimeFromTime(time.Now().Add(-passed)))
}

func (f *storefront) wantCheck(t *testing.T, available bool, reason any) {
	t.Helper()
	code, answer := f.check(t, "acme")
	if code != http.StatusOK || answer["available"] != available || answer["reason"] != reason {
		t.Errorf("the check answers %d %v; want 200 available=%v reason=%v", code, answer, available, reason)
	}
}

// The platform holds the name and this service has no row for it: the
// storefront says "taken" to a visitor who has not signed in, and an order is
// refused; no record is written, under this name or another.
func TestName_HeldByThePlatform(t *testing.T) {
	f := newStorefront(t, 200, platformHas)
	f.wantCheck(t, false, nameTaken)
	if code, _ := f.order(t, "u-1"); code != http.StatusConflict {
		t.Errorf("the order: %d; want 409", code)
	}
	if rows := f.db.all("tenants"); len(rows) != 0 {
		t.Errorf("the refused order left %v", rows)
	}
	if len(f.askedAs) != 2 || f.askedAs[0] != "" {
		t.Errorf("the platform was asked as %q", f.askedAs)
	}
}

// A name nobody can tell about is never called available, and a name no
// Organization can have is not asked about.
func TestCheckSlug_WithoutAClearAnswer(t *testing.T) {
	for name, c := range map[string]struct {
		status int
		answer string
	}{
		"the platform cannot tell": {503, `{"error":"the Organizations cannot be read"}`},
		"no answer in it":          {200, `{}`},
	} {
		t.Run(name, func(t *testing.T) {
			f := newStorefront(t, c.status, c.answer)
			if code, answer := f.check(t, "acme"); code != http.StatusServiceUnavailable || answer["available"] != nil {
				t.Errorf("%d %v; want 503 without an answer", code, answer)
			}
			if code, answer := f.check(t, "ab"); code != http.StatusOK || answer["available"] != false || answer["reason"] != nameInvalid {
				t.Errorf("a name that is too short: %d %v", code, answer)
			}
			if code, answer := f.check(t, "admin"); code != http.StatusOK || answer["reason"] != nameReserved {
				t.Errorf("a name of the platform: %d %v", code, answer)
			}
		})
	}
}

// An order that is paid later finds its name still held for it, for as long as
// a payment can come and be launched.
func TestName_IsTheOrdersUntilItIsPaid(t *testing.T) {
	f := newStorefront(t, 200, platformFree)
	f.wantCheck(t, true, nil)
	code, id := f.order(t, "u-1")
	if code != http.StatusCreated {
		t.Fatalf("the order: %d", code)
	}
	// 47 hours: paid at the last moment, launched at the last offer of billing.
	for _, passed := range []time.Duration{0, payableFor - time.Hour, payableFor + 23*time.Hour} {
		f.wait(id, passed)
		f.wantCheck(t, false, nameHeld)
		if code, _ := f.order(t, "u-2"); code != http.StatusConflict {
			t.Errorf("another customer's order after %s: %d; want 409", passed, code)
		}
	}
	f.wait(id, payableFor-time.Hour)
	if code, refusal := f.refusal(t, id); code != http.StatusOK || refusal != "" {
		t.Errorf("the payment after a day: %d %v; want no refusal", code, refusal)
	}
	if launched := f.launch(t, id); launched != true {
		t.Fatalf("the paid order is not launched: %v", launched)
	}
	rows := f.db.all("tenants")
	if len(rows) != 1 || rows[0]["slug"] != "acme" || rows[0]["owner_id"] != "u-1" || rows[0]["status"] != statusProvisioning {
		t.Errorf("the records are %v", rows)
	}
	// A launched Organization never loses its name.
	f.wait(id, 1000*time.Hour)
	f.wantCheck(t, false, nameHeld)
}

// The hold of an unpaid order ends: first it can no longer be paid, then the
// name is free, and the next customer gets it with nothing left of the old order.
func TestName_IsFreeAfterTheHold(t *testing.T) {
	f := newStorefront(t, 200, platformFree)
	_, old := f.order(t, "u-1")

	f.wait(old, payableFor+time.Minute)
	f.wantCheck(t, false, nameHeld)
	if _, refusal := f.refusal(t, old); refusal != paymentRefusedTooLate {
		t.Errorf("the late payment: %v; want %q", refusal, paymentRefusedTooLate)
	}

	f.wait(old, nameHeldFor+time.Minute)
	f.wantCheck(t, true, nil)
	code, id := f.order(t, "u-2")
	if code != http.StatusCreated || id == old {
		t.Fatalf("the next customer's order: %d %s; want 201 and a new one", code, id)
	}
	rows, members := f.db.all("tenants"), f.db.all("members")
	if len(rows) != 1 || rows[0]["_id"] != id || len(members) != 1 || members[0]["tenant_id"] != id {
		t.Errorf("records %v, members %v; want those of the new order alone", rows, members)
	}
	if code, _ := f.refusal(t, old); code != http.StatusNotFound {
		t.Errorf("the old order still answers billing: %d", code)
	}
}

// The owner who comes back takes up his own order, also after its hold, and it
// can be paid and holds the name again.
func TestName_TheOwnerRenewsTheHold(t *testing.T) {
	for name, passed := range map[string]time.Duration{"payable no more": payableFor + time.Hour, "held no more": nameHeldFor + time.Hour} {
		t.Run(name, func(t *testing.T) {
			f := newStorefront(t, 200, platformFree)
			_, id := f.order(t, "u-1")
			f.wait(id, passed)
			if code, again := f.order(t, "u-1"); code != http.StatusOK || again != id {
				t.Fatalf("placed again: %d %s; want 200 and the same order", code, again)
			}
			if _, refusal := f.refusal(t, id); refusal != "" {
				t.Errorf("the payment is refused: %v", refusal)
			}
			f.wantCheck(t, false, nameHeld)
		})
	}
}

// An order that was launched once was paid. It waits at the unpaid status when
// the launch was taken back or given up, and never loses its name or its launch,
// also when billing says otherwise.
func TestName_APaidOrderNeverLosesIt(t *testing.T) {
	for field, value := range map[string]any{
		"launch_given_up": true, "launch_run": "1767000000000", "failure_reason": "the launch could not be announced",
	} {
		t.Run(field, func(t *testing.T) {
			f := newStorefront(t, 200, platformFree)
			_, id := f.order(t, "u-1")
			f.db.set("tenants", id, field, value)
			f.wait(id, 1000*time.Hour)
			f.wantCheck(t, false, nameHeld)
			if code, _ := f.order(t, "u-2"); code != http.StatusConflict {
				t.Errorf("another customer's order: %d; want 409", code)
			}
			// The store itself refuses, whoever asks.
			if ended, err := f.h.organizations().EndOrder(context.Background(), id, statusPendingPayment, time.Now()); ended || err != nil {
				t.Errorf("ended %v, %v; want the order kept", ended, err)
			}
			if _, refusal := f.refusal(t, id); refusal != "" {
				t.Errorf("billing is told %v", refusal)
			}
		})
	}
}

// Between the reading of an ended hold and its removal the owner places the
// order again: it is kept.
func TestEndOrder_KeepsAnOrderPlacedAgain(t *testing.T) {
	f := newStorefront(t, 200, platformFree)
	_, id := f.order(t, "u-1")
	if ended, err := f.h.organizations().EndOrder(context.Background(), id, statusPendingPayment, time.Now().Add(-nameHeldFor)); ended || err != nil {
		t.Errorf("ended %v, %v; want the order kept", ended, err)
	}
	if len(f.db.all("tenants")) != 1 || len(f.db.all("members")) != 1 {
		t.Error("the order or its owner row is gone")
	}
}

// Between the reading of an ended hold and its removal the order is launched:
// the record is as old as before and has no mark, only another status.
func TestEndOrder_KeepsALaunchedOrder(t *testing.T) {
	f := newStorefront(t, 200, platformFree)
	_, id := f.order(t, "u-1")
	f.wait(id, nameHeldFor+time.Minute)
	f.db.set("tenants", id, "status", statusProvisioning)
	if ended, err := f.h.organizations().EndOrder(context.Background(), id, statusPendingPayment, time.Now().Add(-nameHeldFor)); ended || err != nil {
		t.Errorf("ended %v, %v; want the launched Organization kept", ended, err)
	}
	f.wantKept(t, id)
}

// Two customers order one name in the same moment: both found it free and both
// records are stored before either looks again. Never do both keep it, a refused
// order leaves nothing, and neither launches anything before it is settled.
func TestName_TwoOrdersInTheSameMoment(t *testing.T) {
	for name, oldField := range map[string]bool{"with the old field": true, "without it": false} {
		t.Run(name, func(t *testing.T) {
			f := newStorefront(t, 200, platformFree)
			// The first two readings of the name are one of each order: neither
			// goes on before the other has read. The later ones look again.
			var bothRead, bothStored sync.WaitGroup
			bothRead.Add(2)
			bothStored.Add(2)
			var readings atomic.Int32
			f.db.onFind = func(collection string, filter bson.M) {
				if _, byName := filter["slug"]; collection == "tenants" && byName && readings.Add(1) <= 2 {
					bothRead.Done()
					bothRead.Wait()
				}
			}
			f.db.onInsert = func(collection string) {
				if collection == "tenants" {
					bothStored.Done()
					bothStored.Wait()
				}
			}
			codes := make([]int, 2)
			var done sync.WaitGroup
			for i, user := range []string{"u-1", "u-2"} {
				done.Add(1)
				go func() {
					defer done.Done()
					codes[i] = f.place(user, oldField).Code
				}()
			}
			done.Wait()
			created := 0
			for _, code := range codes {
				if code == http.StatusCreated {
					created++
				} else if code != http.StatusConflict {
					t.Errorf("answers %v; want 201 or 409", codes)
				}
			}
			rows, members := f.db.all("tenants"), f.db.all("members")
			if created > 1 || len(rows) != created || len(members) != created {
				t.Errorf("answers %v, %d records, %d members", codes, len(rows), len(members))
			}
			if sent := len(eventsByType(f.sent.published, "tenant.created")); sent != 0 {
				t.Errorf("%d launches of orders that nobody settled", sent)
			}
		})
	}
}
