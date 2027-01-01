package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// oneTenantStore keeps one record and answers as the database does: a change
// happens only when the record has the status that was asked for.
type oneTenantStore struct {
	t      store.Tenant
	reason string
	// got is the purchase of the launch that won.
	got store.Commerce
	// members are the record's members (restoreOwner).
	members []store.Member
}

func (s *oneTenantStore) LaunchTenant(_ context.Context, id, from, to, run string, c store.Commerce) (*store.Tenant, error) {
	if s.t.ID != id || s.t.Status != from || run != "" && s.t.LaunchRun >= run {
		return nil, nil
	}
	if run == "" && s.t.LaunchGivenUp {
		run = store.NewLaunchRun(time.Now())
	}
	s.got, s.reason = c, ""
	s.t.Status, s.t.LaunchRun = to, run
	due := time.Now().Add(store.AnnounceLimit)
	s.t.AnnounceBy = &due
	s.t.AnnounceClaim++
	s.t.UpdatedAt = s.t.UpdatedAt.Add(time.Second)
	s.write(c)
	after := s.t
	return &after, nil
}

// write puts the purchase onto the record (store.launchUpdate).
func (s *oneTenantStore) write(c store.Commerce) {
	if c.PlanID != "" {
		s.t.PlanID = c.PlanID
	}
	if c.PackageSKU != "" {
		s.t.PackageSKU = c.PackageSKU
	}
	if c.OrderID != "" {
		s.t.OrderID = c.OrderID
	}
	if c.Cart != nil {
		s.t.AddOns, s.t.Topology = c.Cart.AddOns, c.Cart.Topology
		if c.Cart.Apps != nil {
			s.t.Apps = c.Cart.Apps
		}
	}
}

func (s *oneTenantStore) EndLaunch(ctx context.Context, id, from, run, to, reason string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if s.t.ID != id || s.t.Status != from || s.t.LaunchRun != run {
		return false, nil
	}
	if reason == "" || s.t.AnnounceBy == nil {
		s.t.LaunchGivenUp = false
	}
	s.t.Status, s.reason, s.t.AnnounceBy = to, reason, nil
	return true, nil
}

func (s *oneTenantStore) Together(ctx context.Context, steps func(context.Context) error) error {
	return steps(ctx)
}

func (s *oneTenantStore) TakeBackLaunch(ctx context.Context, t *store.Tenant, to, reason string) (bool, error) {
	if s.t.AnnounceBy == nil || s.t.AnnounceClaim != t.AnnounceClaim {
		return false, ctx.Err()
	}
	return s.EndLaunch(ctx, t.ID, t.Status, t.LaunchRun, to, reason)
}

func (s *oneTenantStore) LaunchAnnounced(ctx context.Context, id, run string) error {
	if s.t.ID == id && s.t.LaunchRun == run && (run != "" || !s.t.LaunchGivenUp) {
		s.t.AnnounceBy, s.t.LaunchGivenUp = nil, false
	}
	return ctx.Err()
}

func (s *oneTenantStore) TakeOverAnnouncement(_ context.Context, id, launched string, c store.Commerce) (*store.Tenant, error) {
	if s.t.ID != id || s.t.Status != launched || s.t.AnnounceBy == nil || s.t.AnnounceBy.After(time.Now()) {
		return nil, nil
	}
	due := time.Now().Add(store.AnnounceLimit)
	s.t.AnnounceBy = &due
	s.t.AnnounceClaim++
	if s.t.LaunchGivenUp && s.t.LaunchRun == "" {
		s.t.LaunchRun = store.NewLaunchRun(time.Now())
	}
	s.write(c)
	after := s.t
	return &after, nil
}

func (s *oneTenantStore) GiveUpLaunch(_ context.Context, id, run, reason string, is store.LaunchStatuses) (string, error) {
	if s.t.ID != id || s.t.LaunchRun != run {
		return "", nil
	}
	switch s.t.Status {
	case is.Unpaid:
		s.t.LaunchGivenUp = true
	case is.Launched:
		if run == "" && s.t.AnnounceBy != nil {
			s.t.LaunchGivenUp = true
			return s.t.Status, nil
		}
		s.t.Status, s.t.AnnounceBy, s.t.LaunchGivenUp = is.Failed, nil, false
	default:
		return "", nil
	}
	s.reason = reason
	return s.t.Status, nil
}

func (s *oneTenantStore) UpdateTenant(_ context.Context, _ string, edit func(*store.Tenant) error) (*store.Tenant, error) {
	t := s.t
	if err := edit(&t); err != nil {
		return nil, err
	}
	s.t = t
	return &t, nil
}

func (s *oneTenantStore) CorrectOwner(ctx context.Context, id, from, refused, address, to, run string, c store.Commerce) (*store.Tenant, error) {
	if s.t.OwnerEmail != refused {
		return nil, nil
	}
	if run == "" {
		if s.t.ID != id || s.t.Status != from {
			return nil, nil
		}
		s.t.OwnerEmail = address
		after := s.t
		return &after, nil
	}
	launched, err := s.LaunchTenant(ctx, id, from, to, run, c)
	if err != nil || launched == nil {
		return nil, err
	}
	s.t.OwnerEmail, launched.OwnerEmail = address, address
	return launched, nil
}

func (s *oneTenantStore) GetTenant(context.Context, string) (*store.Tenant, error) {
	t := s.t
	return &t, nil
}

type deadProducer struct{}

func (deadProducer) Publish(context.Context, string, *events.Event) error {
	return errors.New("no broker")
}

func (deadProducer) Close() {}

func parkedOrder() *oneTenantStore {
	return &oneTenantStore{t: store.Tenant{
		ID: "t-1", Slug: "acme", Subdomain: "acme", Status: statusPendingPayment, OwnerEmail: "o@acme.example",
		// The cart of the second tab, which was never paid.
		PlanID: "xl", Apps: []string{"wordpress", "nextcloud"}, AddOns: []string{"addon.backup"}, Topology: "active-hot-standby",
		UpdatedAt: time.Date(2026, 10, 11, 0, 0, 0, 0, time.UTC),
	}}
}

func cartSlugs(t *testing.T, evts []*events.Event) (slugs, keys []string) {
	t.Helper()
	for _, e := range eventsByType(evts, "tenant.app_install_requested") {
		var p struct {
			AppSlug        string `json:"app_slug"`
			IdempotencyKey string `json:"idempotency_key"`
		}
		if err := json.Unmarshal(e.Data, &p); err != nil {
			t.Fatal(err)
		}
		slugs, keys = append(slugs, p.AppSlug), append(keys, p.IdempotencyKey)
	}
	return slugs, keys
}

// What is launched is what was paid, not what the record holds from a cart
// that was taken up later and never paid.
func TestLaunchFrom_ThePaidCartIsLaunched(t *testing.T) {
	prod := &recordingProducer{}
	h := &Handler{Producer: prod}
	s := parkedOrder()
	req := decodeLaunchRequest(strings.NewReader(
		`{"order_id":"o-1","package_sku":"plan.s","overage_mode":"capped","addons":[],"cart":{"plan_id":"s","apps":["wordpress"],"addons":[],"topology":"single-region"}}`), "t-1")
	order, err := settledBy(req)
	if err != nil {
		t.Fatal(err)
	}

	got, err := h.launchFrom(context.Background(), s, "t-1", statusPendingPayment, order)
	if err != nil || got == nil {
		t.Fatalf("launch = %v, %v", got, err)
	}
	if s.got.PlanID != "s" || s.got.Cart == nil {
		t.Fatalf("written purchase = %+v, want the plan and the cart of the order", s.got)
	}
	if want := (store.Cart{Apps: []string{"wordpress"}, AddOns: []string{}, Topology: "single-region"}); !reflect.DeepEqual(*s.got.Cart, want) {
		t.Errorf("written cart = %+v, want %+v", *s.got.Cart, want)
	}
	if slugs, _ := cartSlugs(t, prod.published); !reflect.DeepEqual(slugs, []string{"wordpress"}) {
		t.Errorf("installed applications = %v, want those that were paid", slugs)
	}
	// The second settlement of the same order launches nothing.
	n := len(prod.published)
	if again, err := h.launchFrom(context.Background(), s, "t-1", statusPendingPayment, order); again != nil || err != nil || len(prod.published) != n {
		t.Errorf("a second launch = %v, %v, %d events more", again, err, len(prod.published)-n)
	}
}

func TestLaunchCommerce_CartOfTheOrder(t *testing.T) {
	got := launchCommerce(launchRequest{
		Addons: []string{"addon.backup"},
		Cart:   &launchCart{PlanID: " Plan.M ", Apps: nil, Addons: []string{"waf", "addon.backup"}, Topology: " active-hot-standby "},
	})
	want := store.Commerce{PlanID: "m", Addons: []string{"addon.backup"},
		Cart: &store.Cart{Apps: []string{}, AddOns: []string{"waf", "addon.backup"}, Topology: "active-hot-standby"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("commerce = %+v (cart %+v), want %+v (cart %+v)", got, got.Cart, want, want.Cart)
	}
}

// A launch nobody heard of must not leave the tenant at provisioning, also
// when the caller has hung up meanwhile.
func TestLaunchFrom_NotAnnouncedCanBeLaunchedAgain(t *testing.T) {
	h := &Handler{Producer: deadProducer{}}
	s := parkedOrder()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := h.launchFrom(ctx, s, "t-1", statusPendingPayment, anOrder); err == nil {
		t.Fatal("the lost event is not reported")
	}
	if s.t.Status != statusPendingPayment {
		t.Fatalf("status = %q, want %q: billing launches it again", s.t.Status, statusPendingPayment)
	}
	prod := &recordingProducer{}
	h.Producer = prod
	if got, err := h.launchFrom(context.Background(), s, "t-1", statusPendingPayment, anOrder); err != nil || got == nil {
		t.Fatalf("second launch = %v, %v", got, err)
	}
	if n := len(eventsByType(prod.published, "tenant.created")); n != 1 {
		t.Errorf("tenant.created %d times, want 1", n)
	}
}

// The broker takes the Organization and one application of two: the launch stays,
// the caller is told, and the other application was sent all the same.
func TestLaunchFrom_ACartThatIsNotSentKeepsTheLaunchDue(t *testing.T) {
	prod := &oneCartEventLost{}
	h := &Handler{Producer: prod}
	s := parkedOrder()
	if _, err := h.launchFrom(context.Background(), s, "t-1", statusPendingPayment, anOrder); !errors.Is(err, errCartNotSent) {
		t.Fatalf("err = %v, want errCartNotSent", err)
	}
	if s.t.Status != statusProvisioning || s.t.AnnounceBy == nil {
		t.Errorf("status %q, due %v, want the launch, still to be announced", s.t.Status, s.t.AnnounceBy)
	}
	if slugs, _ := cartSlugs(t, prod.published); len(slugs) != 1 {
		t.Errorf("sent %v, want the other application", slugs)
	}
}

type oneCartEventLost struct {
	recordingProducer
	lost bool
}

func (p *oneCartEventLost) Publish(ctx context.Context, topic string, e *events.Event) error {
	if e.Type == "tenant.app_install_requested" && !p.lost {
		p.lost = true
		return errors.New("not taken")
	}
	return p.recordingProducer.Publish(ctx, topic, e)
}

// Provisioning refused a paid Organization: the tenant says failed and why,
// and the administrator launches it again.
func TestRefusedByProvisioning_FailsAndIsLaunchedAgain(t *testing.T) {
	prod := &recordingProducer{}
	h := &Handler{Producer: prod}
	s := parkedOrder()
	ctx := context.Background()
	if _, err := h.launchFrom(ctx, s, "t-1", statusPendingPayment, anOrder); err != nil {
		t.Fatal(err)
	}
	refused := &events.Event{ID: "e", Type: "provision.org_create_failed", TenantID: "t-1",
		Data: json.RawMessage(`{"slug":"acme","reason":"the plan has no quota"}`)}
	if err := onOrgCreateFailed(ctx, s, refused); err != nil {
		t.Fatal(err)
	}
	if s.t.Status != statusFailed || s.reason != "the plan has no quota" {
		t.Fatalf("status %q, reason %q, want failed with the reason of provisioning", s.t.Status, s.reason)
	}
	_, first := cartSlugs(t, prod.published)
	prod.published = nil

	rec := httptest.NewRecorder()
	h.adminRelaunch(rec, httptest.NewRequest(http.MethodPut, "/", nil), s, "t-1", statusFailed, anOrder)
	if rec.Code != http.StatusOK || s.t.Status != statusProvisioning || s.reason != "" {
		t.Fatalf("launch again = %d, status %q, reason %q", rec.Code, s.t.Status, s.reason)
	}
	if n := len(eventsByType(prod.published, "tenant.created")); n != 1 {
		t.Errorf("tenant.created %d times, want 1", n)
	}
	_, second := cartSlugs(t, prod.published)
	if len(first) != 2 || len(second) != 2 || first[0] == second[0] {
		t.Errorf("keys of the cart %v then %v, want new ones: provisioning drops a key it has finished", first, second)
	}

	h.Producer = deadProducer{}
	s.t.Status = statusFailed
	time.Sleep(2 * time.Millisecond) // a mark of its own
	rec = httptest.NewRecorder()
	h.adminRelaunch(rec, httptest.NewRequest(http.MethodPut, "/", nil), s, "t-1", statusFailed, anOrder)
	if rec.Code != http.StatusServiceUnavailable || s.t.Status != statusFailed {
		t.Errorf("not announced = %d, status %q, want 503 and failed", rec.Code, s.t.Status)
	}
}

// A late refusal changes nothing on an Organization that runs, and an event
// that cannot be read still ends the wait.
func TestOnOrgCreateFailed_OnlyAWaitingTenant(t *testing.T) {
	for _, tc := range []struct{ status, data, want, reason string }{
		{"active", `{"reason":"x"}`, "active", ""},
		{"deleted", `{"reason":"x"}`, "deleted", ""},
		{statusProvisioning, `{"event_id":"e","error":"bad payload"}`, statusFailed, "bad payload"},
		{statusProvisioning, `not json`, statusFailed, "provisioning refused the Organization"},
	} {
		s := &oneTenantStore{t: store.Tenant{ID: "t-1", Status: tc.status}}
		evt := &events.Event{Type: "provision.org_create_failed", TenantID: "t-1", Data: json.RawMessage(tc.data)}
		if err := onOrgCreateFailed(context.Background(), s, evt); err != nil {
			t.Fatal(err)
		}
		if s.t.Status != tc.want || s.reason != tc.reason {
			t.Errorf("%s %s: status %q reason %q, want %q %q", tc.status, tc.data, s.t.Status, s.reason, tc.want, tc.reason)
		}
	}
}

func TestPaymentRefusal(t *testing.T) {
	for _, tc := range []struct {
		t    store.Tenant
		want string
	}{
		{store.Tenant{Status: statusPendingPayment}, ""},
		// The storefront may name an order when it parks the tenant.
		{store.Tenant{Status: statusPendingPayment, OrderID: "o"}, ""},
		{store.Tenant{Status: statusProvisioning, OrderID: "o"}, paymentRefusedPaid},
		{store.Tenant{Status: statusFailed, OrderID: "o"}, paymentRefusedPaid},
		{store.Tenant{Status: "active", OrderID: "o"}, paymentRefusedPaid},
		{store.Tenant{Status: "active"}, paymentRefusedSetUp},
		{store.Tenant{Status: statusDeleted, OrderID: "o"}, paymentRefusedDeleted},
	} {
		if got := paymentRefusal(&tc.t); got != tc.want {
			t.Errorf("status %q order %q: %q, want %q", tc.t.Status, tc.t.OrderID, got, tc.want)
		}
	}
}
