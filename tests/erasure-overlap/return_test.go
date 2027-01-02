// Package erasureoverlap proves over the sign-in service and billing together
// that a person whose data was erased can come back as a new customer, and that
// nothing is written for the former one any more. Both services run with their
// own handlers and schemas; the test carries the events of each outbox to the
// consumers of the other, in the bytes the relay sends. The Organization
// service, the offer's address and the identity provider are stand-ins.
package erasureoverlap

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	_ "github.com/lib/pq"

	authhandlers "github.com/openova-io/openova/core/services/auth/handlers"
	authstore "github.com/openova-io/openova/core/services/auth/store"
	"github.com/openova-io/openova/core/services/billing/handlers"
	"github.com/openova-io/openova/core/services/billing/packages"
	"github.com/openova-io/openova/core/services/billing/store"
	"github.com/openova-io/openova/core/services/shared/endedsessions"
	"github.com/openova-io/openova/core/services/shared/endedsessions/endedsessionstest"
	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/shared/outbox"
	"github.com/openova-io/openova/core/services/shared/outbox/outboxtest"
)

const (
	email  = "lin@example.com"
	offer  = "../../core/controllers/pkg/offer/default-offer.json"
	secret = "test-secret"
)

// schema is an empty schema of its own on the server of the variable. The check
// round sets it and lets no test be skipped.
func schema(t *testing.T, of string) *sql.DB {
	t.Helper()
	base := os.Getenv("ERASURE_OVERLAP_TEST_DSN")
	if base == "" {
		t.Skip("ERASURE_OVERLAP_TEST_DSN names no PostgreSQL (with-postgres)")
	}
	server, err := sql.Open("postgres", base)
	if err != nil {
		t.Fatal(err)
	}
	name := of + "_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := server.Exec("CREATE SCHEMA " + name); err != nil {
		t.Fatal(err)
	}
	sep := "?"
	if strings.Contains(base, "?") {
		sep = "&"
	}
	db, err := sql.Open("postgres", base+sep+"options=-c%20search_path="+name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = db.Close()
		_, _ = server.Exec("DROP SCHEMA " + name + " CASCADE")
		_ = server.Close()
	})
	return db
}

// provider stands for the identity provider: every code is the person's.
type provider struct{ next http.RoundTripper }

func (p provider) RoundTrip(r *http.Request) (*http.Response, error) {
	if !strings.HasSuffix(r.URL.Hostname(), "googleapis.com") {
		return p.next.RoundTrip(r)
	}
	body := `{"access_token":"a","id":"g-1","email":"` + email + `","verified_email":true,"name":"Lin"}`
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}, Request: r}, nil
}

// wires is the bus: it keeps what a relay sends.
type wires struct {
	subjects []string
	bodies   []outboxtest.Wire
}

func (w *wires) PublishRaw(_ context.Context, subject, _ string, body []byte) error {
	w.subjects, w.bodies = append(w.subjects, subject), append(w.bodies, bytes.Clone(body))
	return nil
}

type rig struct {
	*testing.T
	auth      http.Handler
	authStore *authstore.Store
	billing   http.Handler
	routes    http.Handler // billing's, without the check of the session
	store     *store.Store
	db        *sql.DB
	ended     *endedsessions.Record

	mu     sync.Mutex
	owners map[string]string // Organization to its owner's id
}

func newRig(t *testing.T) *rig {
	t.Helper()
	real := http.DefaultTransport
	http.DefaultTransport = provider{real}
	t.Cleanup(func() { http.DefaultTransport = real })

	r := &rig{T: t, db: schema(t, "billing"), ended: endedsessions.New(endedsessionstest.NewMemory()), owners: map[string]string{}}
	r.authStore = authstore.New(schema(t, "auth"))
	r.auth = (&authhandlers.Handler{Store: r.authStore, Ended: r.ended, JWTSecret: []byte(secret)}).Routes()
	r.store = store.New(r.db)
	ctx := context.Background()
	if err := r.store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := r.store.SetPurchaseRecordsKeepMonths(ctx, 12); err != nil {
		t.Fatal(err)
	}
	organizations := httptest.NewServer(http.HandlerFunc(r.organizations))
	t.Cleanup(organizations.Close)
	sealed := sealedOffer(t)
	offers := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(sealed) }))
	t.Cleanup(offers.Close)
	r.routes = (&handlers.Handler{Store: r.store, TenantURL: organizations.URL, Packages: packages.NewClient(offers.URL, nil)}).Routes()
	r.billing = middleware.JWTAuth([]byte(secret), r.ended)(r.routes)
	return r
}

// sealedOffer is the default offer, as its publisher sends it.
func sealedOffer(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile(offer)
	if err != nil {
		t.Fatal(err)
	}
	hash, err := packages.Hash(raw)
	if err != nil {
		t.Fatal(err)
	}
	doc := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	doc["content_hash"], _ = json.Marshal(hash)
	sealed, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return sealed
}

// organizations answers billing like the Organization service.
func (r *rig) organizations(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	path := req.URL.Path
	switch {
	case strings.HasSuffix(path, "/launch"):
		_, _ = w.Write([]byte(`{"launched":true}`))
	case strings.HasSuffix(path, "/subdomain"):
		_, _ = w.Write([]byte(`{"id":"x","subdomain":"x","status":"active"}`))
	case strings.HasSuffix(path, "/organizations"): // none that runs
		_, _ = w.Write([]byte(`{"organizations":[]}`))
	case strings.HasSuffix(path, "/members"):
		claims := jwt.MapClaims{}
		_, _, err := jwt.NewParser().ParseUnverified(strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer "), claims)
		owner := r.owners[strings.TrimSuffix(strings.TrimPrefix(path, "/tenant/orgs/"), "/members")]
		if err != nil || owner == "" || claims["sub"] != owner {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_ = json.NewEncoder(w).Encode([]map[string]string{{"user_id": owner, "role": "owner"}})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

type person struct {
	AccessToken  string `json:"token"`
	RefreshToken string `json:"refresh_token"`
	User         struct {
		ID string `json:"id"`
	} `json:"user"`
}

func (r *rig) signIn() (p person) {
	r.Helper()
	w := call(r.auth, http.MethodPost, "/auth/google/callback", "", map[string]any{"code": "c", "redirect_uri": "https://shop.example/back"})
	if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil || w.Code != http.StatusOK || p.AccessToken == "" {
		r.Fatalf("the sign-in answers %d %s (%v)", w.Code, w.Body, err)
	}
	return p
}

// admin is a session of a sovereign-admin.
func (r *rig) admin() string { return r.token("admin-1", "admin@example.com", "superadmin") }

func (r *rig) token(sub, mail, role string) string {
	r.Helper()
	now := time.Now()
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"sub": sub, "email": mail, "role": role,
		"typ": "session", "sid": uuid.NewString(), "iat": now.Unix(), "exp": now.Unix() + 600}).SignedString([]byte(secret))
	if err != nil {
		r.Fatal(err)
	}
	return token
}

func call(h http.Handler, method, path, token string, body any) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Idempotency-Key", uuid.NewString())
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

// buy orders a plan for an Organization, paid by a voucher.
func (r *rig) buy(token, owner, organization, plan, voucher string) *httptest.ResponseRecorder {
	r.Helper()
	r.mu.Lock()
	r.owners[organization] = owner
	r.mu.Unlock()
	w := call(r.billing, http.MethodPost, "/billing/vouchers/issue", r.admin(),
		map[string]any{"code": voucher, "credit_omr": 20, "description": "welcome", "active": true, "max_redemptions": 1})
	if w.Code/100 != 2 {
		r.Fatalf("the voucher: %d %s", w.Code, w.Body)
	}
	w = call(r.billing, http.MethodPost, "/billing/quote", r.admin(), map[string]any{"plan_id": plan})
	var quote struct {
		Amount   int64  `json:"amount_baisa"`
		Currency string `json:"currency"`
		Version  int64  `json:"offer_version"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &quote); err != nil || quote.Amount == 0 {
		r.Fatalf("the quote: %d %s", w.Code, w.Body)
	}
	return call(r.billing, http.MethodPost, "/billing/checkout", token, map[string]any{"plan_id": plan, "tenant_id": organization, "promo_code": voucher,
		"expected_total_baisa": quote.Amount, "expected_currency": quote.Currency, "expected_offer_version": quote.Version})
}

// carry sends what waits in both outboxes and hands every event twice to every
// service that consumes it: the bus delivers at least once.
func (r *rig) carry() {
	r.Helper()
	ctx := context.Background()
	for _, from := range []*outbox.Table{outbox.NewTable(r.db), r.authStore.Outbox()} {
		var bus wires
		if _, err := (&outbox.Relay{Store: from, Publisher: &bus, Source: "test"}).Sweep(ctx); err != nil {
			r.Fatal(err)
		}
		for i, subject := range bus.subjects {
			for range 2 {
				var errs []error
				switch wire := bus.bodies[i]; subject {
				case store.ErasureRequestedSubject:
					errs = []error{
						(&authhandlers.ErasureRequestConsumer{Store: r.authStore, Ended: r.ended}).Start(ctx, wire),
						(&handlers.ErasureRequestConsumer{Store: r.store}).Start(ctx, wire),
					}
				case store.ErasureAnsweredSubject:
					errs = []error{(&handlers.ErasureConsumer{Store: r.store}).Start(ctx, wire)}
				}
				for _, err := range errs {
					if err != nil {
						r.Fatalf("%s: %v", subject, err)
					}
				}
			}
		}
	}
}

// erase requests the erasure and carries it through; it returns the report.
func (r *rig) erase(userID string) store.ErasureReport {
	r.Helper()
	w := call(r.billing, http.MethodPost, "/billing/admin/erasures", r.admin(), map[string]any{"user_id": userID})
	var report store.ErasureReport
	if err := json.Unmarshal(w.Body.Bytes(), &report); err != nil || w.Code != http.StatusAccepted {
		r.Fatalf("the erasure: %d %s", w.Code, w.Body)
	}
	r.carry() // billing's request and its own answer, auth's answer
	r.carry() // what billing wrote meanwhile
	w = call(r.billing, http.MethodGet, "/billing/admin/erasures/"+report.ID, r.admin(), nil)
	if err := json.Unmarshal(w.Body.Bytes(), &report); err != nil || w.Code != http.StatusOK {
		r.Fatalf("the report: %d %s", w.Code, w.Body)
	}
	return report
}

func (r *rig) count(query string, args ...any) (n int) {
	r.Helper()
	if err := r.db.QueryRow(query, args...).Scan(&n); err != nil {
		r.Fatalf("%s: %v", query, err)
	}
	return n
}

func TestErasedPersonComesBackAndBuys(t *testing.T) {
	r := newRig(t)
	before := r.signIn()
	if w := r.buy(before.AccessToken, before.User.ID, "org-old", "xl", "WELCOME-FIRST-ORDER"); w.Code != http.StatusOK {
		t.Fatalf("the first order: %d %s", w.Code, w.Body)
	}

	report := r.erase(before.User.ID)
	var service *store.ErasureServiceResult
	for i := range report.Services {
		if report.Services[i].Service == "auth" {
			service = &report.Services[i]
		}
	}
	if service == nil || service.AnsweredAt == nil || len(service.Removed) != 3 || len(service.Kept) != 0 {
		t.Fatalf("the report does not say what the sign-in service removed: %+v", report.Services)
	}

	after := r.signIn()
	if after.User.ID == before.User.ID {
		t.Fatal("the person has the former id again")
	}
	// Nothing of the former customer is the new one's.
	w := call(r.billing, http.MethodGet, "/billing/balance", after.AccessToken, nil)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "6010") || strings.Contains(w.Body.String(), "6.01") {
		t.Errorf("the balance before the first order: %d %s", w.Code, w.Body)
	}
	if w := r.buy(after.AccessToken, after.User.ID, "org-new", "xl", "WELCOME-SECOND-ORDER"); w.Code != http.StatusOK {
		t.Fatalf("the order after the return: %d %s", w.Code, w.Body)
	}
	if n := r.count(`SELECT count(*) FROM orders o JOIN customers c ON c.id = o.customer_id WHERE c.user_id = $1 AND o.tenant_id = 'org-new'`, after.User.ID); n != 1 {
		t.Errorf("%d orders of the new customer, want 1", n)
	}

	// The same erasure asked for once more meets the former person only.
	r.erase(before.User.ID)
	if w := call(r.billing, http.MethodGet, "/billing/balance", after.AccessToken, nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "6010") {
		t.Errorf("the new customer after a repeated erasure of the former one: %d %s", w.Code, w.Body)
	}
	if again := r.signIn(); again.User.ID != after.User.ID {
		t.Error("the new account is gone after a repeated erasure of the former one")
	}
}

// A page that is still open holds a token of the former id. The record of
// ended sessions refuses it; and where a service's answer is late or the token
// comes from elsewhere, billing refuses the write itself.
func TestALateWriteUnderTheFormerIDIsRefused(t *testing.T) {
	r := newRig(t)
	before := r.signIn()
	if w := r.buy(before.AccessToken, before.User.ID, "org-old", "xl", "WELCOME-FIRST-ORDER"); w.Code != http.StatusOK {
		t.Fatalf("the first order: %d %s", w.Code, w.Body)
	}
	r.erase(before.User.ID)
	after := r.signIn()
	orders, customers := r.count(`SELECT count(*) FROM orders`), r.count(`SELECT count(*) FROM customers WHERE email <> ''`)

	if w := r.buy(before.AccessToken, before.User.ID, "org-late", "l", "WELCOME-LATE-ORDER"); w.Code != http.StatusUnauthorized {
		t.Errorf("the open page orders: %d %s, want 401", w.Code, w.Body)
	}
	if w := call(r.auth, http.MethodPost, "/auth/refresh", "", map[string]any{"refresh_token": before.RefreshToken}); w.Code != http.StatusUnauthorized {
		t.Errorf("the open page renews its session: %d %s, want 401", w.Code, w.Body)
	}
	// As if the record did not know the session.
	h := r.billing
	r.billing = middleware.JWTAuth([]byte(secret), endedsessions.New(endedsessionstest.NewMemory()))(r.routes)
	late := r.token(before.User.ID, email, "member")
	if w := r.buy(late, before.User.ID, "org-late", "l", "WELCOME-LATER-ORDER"); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "this account was erased") {
		t.Errorf("a write under the former id: %d %s, want 409", w.Code, w.Body)
	}
	r.billing = h
	if n := r.count(`SELECT count(*) FROM orders`); n != orders {
		t.Errorf("%d orders, want %d", n, orders)
	}
	if n := r.count(`SELECT count(*) FROM customers WHERE email <> ''`); n != customers {
		t.Errorf("%d customers with an address, want %d", n, customers)
	}
	if w := r.buy(after.AccessToken, after.User.ID, "org-new", "xl", "WELCOME-SECOND-ORDER"); w.Code != http.StatusOK {
		t.Errorf("the order of the new customer beside it: %d %s", w.Code, w.Body)
	}
}
