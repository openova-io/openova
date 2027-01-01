package recordoverlap

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/shared/orgpool"
	"github.com/openova-io/openova/core/services/tenant/catalog"
	"github.com/openova-io/openova/core/services/tenant/handlers"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// held is how long an unpaid order holds its name (nameHeldFor); past is the
// age of one whose hold is over.
const (
	held = 72 * time.Hour
	past = held + time.Hour
)

// shop is the tenant service over s, beside a platform that has no
// Organization and a billing that holds the orders in paid as paid.
func shop(t *testing.T, s *store.Store, paid ...string) *handlers.Handler {
	t.Helper()
	platform := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"taken":false}`)
	}))
	t.Cleanup(platform.Close)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /billing/internal/organizations/{id}/paid", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		_ = json.NewEncoder(w).Encode(map[string]any{"organization_id": id, "paid": slices.Contains(paid, id)})
	})
	// What an administrator's launch asks, with his own sign-in.
	mux.HandleFunc("GET /billing/tenants/{id}/paid-order", func(w http.ResponseWriter, r *http.Request) {
		if !slices.Contains(paid, r.PathValue("id")) {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = io.WriteString(w, `{"order_id":"o-1"}`)
	})
	billing := httptest.NewServer(mux)
	t.Cleanup(billing.Close)
	token := filepath.Join(t.TempDir(), "token")
	must(t, os.WriteFile(token, []byte("organizations"), 0o600))
	return &handlers.Handler{Pool: orgpool.New("homes.example"), Store: s, Producer: &broker{created: map[string]int{}}, ProvisioningURL: platform.URL,
		BillingURL: billing.URL, BillingTokenFile: token, Offer: soldOffer(t)}
}

// soldOffer is billing's offer with one plan, s: an order names a plan of it.
func soldOffer(t *testing.T) *catalog.Offer {
	t.Helper()
	billing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"packages":[{"sku":"plan.s"}]}`)
	}))
	t.Cleanup(billing.Close)
	return catalog.NewOffer(billing.URL)
}

// place is the storefront's order of the name acme.
func place(h *handlers.Handler, user string) (int, string) {
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"slug":"acme","name":"Acme","plan_id":"s","defer_launch":true}`))
	w := httptest.NewRecorder()
	h.CreateOrg(w, r.WithContext(middleware.WithClaims(context.Background(), map[string]any{"sub": user})))
	var b struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &b)
	return w.Code, b.ID
}

// offer is billing's launch of the paid order id.
func offer(h *handlers.Handler, id string) int {
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"order_id":"o-1"}`))
	r.SetPathValue("id", id)
	w := httptest.NewRecorder()
	h.InternalLaunchTenant(w, r)
	return w.Code
}

func change(t *testing.T, db, id string, set bson.D) {
	t.Helper()
	_, err := client.Database(db).Collection("tenants").UpdateByID(context.Background(), id, bson.D{{Key: "$set", Value: set}})
	must(t, err)
}

func age(t *testing.T, db, id string, by time.Duration) {
	t.Helper()
	change(t, db, id, bson.D{{Key: "updated_at", Value: time.Now().Add(-by)}})
}

func count(t *testing.T, db, collection string, filter bson.D) int64 {
	t.Helper()
	n, err := client.Database(db).Collection(collection).CountDocuments(context.Background(), filter)
	must(t, err)
	return n
}

// The removal of an order whose hold is over, with each of its conditions.
func TestEndOrderRemovesOnlyAnUnlaunchedOldOrder(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct {
		set  bson.D
		gone bool
	}{
		"never paid":               {nil, true},
		"changed before":           {bson.D{{Key: "version", Value: int64(4)}}, true},
		"its launch was given up":  {bson.D{{Key: "launch_given_up", Value: true}}, false},
		"launched again":           {bson.D{{Key: "launch_run", Value: "1"}}, false},
		"its launch failed":        {bson.D{{Key: "failure_reason", Value: "x"}}, false},
		"launched, without a mark": {bson.D{{Key: "status", Value: launched}}, false},
		"placed again":             {bson.D{{Key: "updated_at", Value: time.Now()}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			db := newDatabase(t)
			s := store.New(client, db)
			o := newOrganization(t, s, unpaid)
			must(t, s.AddMember(ctx, &store.Member{TenantID: o.ID, UserID: "owner", Role: "owner"}))
			age(t, db, o.ID, past)
			if c.set != nil {
				change(t, db, o.ID, c.set)
			}
			gone, err := s.EndOrder(ctx, o.ID, unpaid, time.Now().Add(-held))
			must(t, err)
			left := int64(1)
			if c.gone {
				left = 0
			}
			if n, m := count(t, db, "tenants", bson.D{}), count(t, db, "members", bson.D{}); gone != c.gone || n != left || m != left {
				t.Errorf("gone %v, records %d, member rows %d; want gone %v and %d of each", gone, n, m, c.gone, left)
			}
		})
	}
}

// Two processes: the owner places the order again, or billing launches it, or
// another customer's order removes it too, while this one removes it. Exactly
// one of them wins, and the record is what the winner made of it.
func TestEndOrderMeetsAnotherChange(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []string{"placed again", "launched", "removed"} {
		t.Run(kind, func(t *testing.T) {
			db := newDatabase(t)
			one, other := store.New(client, db), store.New(client, db)
			ended, wrong := 0, 0
			for range rounds {
				o := newOrganization(t, one, unpaid)
				age(t, db, o.ID, past)
				var a, b bool
				atOnce(func() {
					var err error
					if a, err = one.EndOrder(ctx, o.ID, unpaid, time.Now().Add(-held)); err != nil {
						t.Error(err)
					}
				}, func() {
					var err error
					switch kind {
					case "placed again":
						again := *o
						b, err = other.ReplaceUnpaidTenant(ctx, &again, unpaid)
					case "launched":
						launch(t, other, o.ID, unpaid, "", &b)()
					default:
						b, err = other.EndOrder(ctx, o.ID, unpaid, time.Now().Add(-held))
					}
					if err != nil {
						t.Error(err)
					}
				})
				got, err := one.GetTenant(ctx, o.ID)
				must(t, err)
				if a {
					ended++
				}
				if a == b || kind != "removed" && (got == nil) != a {
					wrong++
				}
			}
			t.Logf("%d rounds: ended in %d, two winners, none or another record in %d", rounds, ended, wrong)
			if wrong > 0 {
				t.Errorf("wrong in %d rounds", wrong)
			}
		})
	}
}

// Two processes take an order of one name in the same moment, with and without
// an order whose hold is over: never do two keep it, and no refused order
// leaves a record.
func TestNeverTwoOrdersKeepOneName(t *testing.T) {
	for name, before := range map[string]bool{"a free name": false, "an ended order has it": true} {
		t.Run(name, func(t *testing.T) {
			wrong := 0
			for range 100 {
				db := newDatabase(t)
				h, g := shop(t, store.New(client, db)), shop(t, store.New(client, db))
				if before {
					_, id := place(h, "u-1")
					age(t, db, id, past)
				}
				var a, b int
				atOnce(func() { a, _ = place(h, "u-1") }, func() { b, _ = place(g, "u-2") })
				kept := 0
				for _, code := range []int{a, b} {
					switch code {
					case http.StatusOK, http.StatusCreated:
						kept++
					case http.StatusConflict:
					default:
						t.Errorf("answers %d %d; want an order or 409", a, b)
					}
				}
				if n := count(t, db, "tenants", bson.D{}); kept > 1 || int(n) != kept {
					wrong++
					t.Logf("answers %d %d, records %d", a, b, n)
				}
			}
			if wrong > 0 {
				t.Errorf("two orders, or another number of records than orders, in %d rounds", wrong)
			}
		})
	}
}

// A paid order whose launch never reached this service has no mark. Billing
// holds it as paid: a stranger does not get the name, and the payer's record
// and member row are there for the launch, by billing or by an administrator.
func TestAPaidOrderWithoutAMarkKeepsItsRecord(t *testing.T) {
	for name, launchIt := range map[string]func(h *handlers.Handler, id string) int{
		"billing launches it":          offer,
		"an administrator launches it": func(h *handlers.Handler, id string) int { return press(h, id, launched) },
	} {
		t.Run(name, func(t *testing.T) {
			db := newDatabase(t)
			s := store.New(client, db)
			_, id := place(shop(t, s), "payer")
			age(t, db, id, past)
			h := shop(t, s, id)
			if code, _ := place(h, "stranger"); code != http.StatusConflict {
				t.Errorf("the stranger's order: %d; want 409", code)
			}
			if n, m := count(t, db, "tenants", bson.D{{Key: "_id", Value: id}}), count(t, db, "members", bson.D{{Key: "tenant_id", Value: id}}); n != 1 || m != 1 {
				t.Fatalf("the payer's records %d, member rows %d; want one of each", n, m)
			}
			code := launchIt(h, id)
			if o := read(t, s, id); code != http.StatusOK || o.Status != launched || o.OwnerID != "payer" {
				t.Errorf("the launch: %d, status %q of %q; want 200, %q of the payer", code, o.Status, o.OwnerID, launched)
			}
		})
	}
}

// A paid order whose launch was taken back is placed again by its payer: the
// mark of the launch stays, so its name is not given away even where billing's
// answer were wrong.
func TestTheMarkOfAPaidOrderOutlivesAnotherPlacing(t *testing.T) {
	db := newDatabase(t)
	s := store.New(client, db)
	h := shop(t, s)
	_, id := place(h, "payer")
	h.Producer = noBroker{}
	offer(h, id)
	before := read(t, s, id)
	h.Producer = &broker{created: map[string]int{}}
	code, again := place(h, "payer")
	after := read(t, s, id)
	if code != http.StatusOK || again != id || !before.LaunchedOnce() || after.FailureReason != before.FailureReason || !after.LaunchedOnce() {
		t.Errorf("placed again: %d, the same order %v; the reason %q became %q", code, again == id, before.FailureReason, after.FailureReason)
	}
	age(t, db, id, past)
	if code, _ := place(h, "stranger"); code != http.StatusConflict {
		t.Errorf("the stranger's order: %d; want 409", code)
	}
	if count(t, db, "tenants", bson.D{{Key: "_id", Value: id}}) != 1 {
		t.Error("the record of a paid and once launched order was removed")
	}
}
