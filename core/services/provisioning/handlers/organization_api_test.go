// organization_api_test.go — CTL-205: the tenant.created consumer creates
// the Organization through catalyst-api's internal route and writes nothing
// to the cluster. A fake catalyst-api records what it is sent and answers as
// each case says; the case table pins what the consumer does with each
// answer: ack, ack with a failure event, or nak so the same order comes again.

package handlers

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/provisioning/gitops"
	"github.com/openova-io/openova/core/services/shared/events"
)

// recordingPublisher captures Publish calls so tests can assert that
// failure / success events were emitted (or not). Implements
// events.BrokerPublisher.
type recordingPublisher struct {
	mu       sync.Mutex
	captured []*events.Event
}

func (r *recordingPublisher) Publish(_ context.Context, _ string, evt *events.Event) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.captured = append(r.captured, evt)
	return nil
}

func (r *recordingPublisher) Close() {}

func (r *recordingPublisher) events() []*events.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*events.Event, len(r.captured))
	copy(out, r.captured)
	return out
}

func (r *recordingPublisher) byType(t string) *events.Event {
	for _, e := range r.events() {
		if e.Type == t {
			return e
		}
	}
	return nil
}

// clearK8sEnv removes KUBERNETES_SERVICE_HOST/PORT for the duration of a
// test so k8sGet returns its "not running in cluster" sentinel rather than
// dialing an API server.
func clearK8sEnv(t *testing.T) {
	t.Helper()
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")
}

// fakeCatalystAPI is catalyst-api's internal route: it records each request
// and answers status with answer.
type fakeCatalystAPI struct {
	mu       sync.Mutex
	status   int
	answer   string
	requests []recordedRequest
}

type recordedRequest struct {
	method, path, auth string
	body               map[string]any
}

func (f *fakeCatalystAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	body := map[string]any{}
	_ = json.Unmarshal(raw, &body)
	f.mu.Lock()
	f.requests = append(f.requests, recordedRequest{r.Method, r.URL.Path, r.Header.Get("Authorization"), body})
	status, answer := f.status, f.answer
	f.mu.Unlock()
	w.WriteHeader(status)
	_, _ = io.WriteString(w, answer)
}

func (f *fakeCatalystAPI) calls() []recordedRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recordedRequest(nil), f.requests...)
}

// apiHarness is a Handler whose OrganizationAPI is fake.
func apiHarness(t *testing.T, status int, answer string) (*Handler, *fakeCatalystAPI, *recordingPublisher) {
	t.Helper()
	clearK8sEnv(t)
	api := &fakeCatalystAPI{status: status, answer: answer}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("provisioning-sa-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pub := &recordingPublisher{}
	h := &Handler{
		Producer:         pub,
		AppsParentDomain: "omani.homes",
		SovereignFQDN:    "test.omani.works",
		OrganizationAPI:  &OrganizationAPI{URL: srv.URL, TokenFile: token},
	}
	return h, api, pub
}

func tenantCreatedEvent(t *testing.T, p tenantCreatedPayload) *events.Event {
	t.Helper()
	data, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return &events.Event{ID: "evt-1", Type: "tenant.created", TenantID: p.ID, Data: data}
}

var orderPayload = tenantCreatedPayload{
	ID: "tenant-abc", Slug: "acme", Name: "ACME Corp", OwnerEmail: "owner@example.com", PlanID: "m",
	ParentDomain: "omani.homes", PackageSKU: "plan.m", Addons: []string{"addon.backup"},
	PriceSource: "offer:7", OrderID: "order-1",
}

// TestTenantCreated_EveryAnswerOfCatalystAPI — the one table of what the
// consumer does with each answer. It never writes the Organization itself.
func TestTenantCreated_EveryAnswerOfCatalystAPI(t *testing.T) {
	cases := []struct {
		status  int
		nak     bool   // a returned error: the broker sends the same order again
		publish string // the event published, "" for none
	}{
		{http.StatusCreated, false, "provision.org_created"},
		{http.StatusOK, false, "provision.org_created"},
		{http.StatusAccepted, true, ""},
		{http.StatusBadRequest, false, "provision.org_create_failed"},
		{http.StatusConflict, false, "provision.org_create_failed"},
		{http.StatusRequestEntityTooLarge, false, "provision.org_create_failed"},
		{http.StatusUnprocessableEntity, false, "provision.org_create_failed"},
		{http.StatusUnauthorized, true, ""},
		{http.StatusForbidden, true, ""},
		{http.StatusInternalServerError, true, ""},
		{http.StatusBadGateway, true, ""},
		{http.StatusServiceUnavailable, true, ""},
	}
	for _, tc := range cases {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			h, api, pub := apiHarness(t, tc.status, `{"error":"some-code","detail":"a sentence of catalyst-api"}`)
			err := h.handleTenantCreated(context.Background(), tenantCreatedEvent(t, orderPayload))
			if (err != nil) != tc.nak {
				t.Fatalf("answer %d: err = %v, want nak %v", tc.status, err, tc.nak)
			}
			if n := len(api.calls()); n != 1 {
				t.Fatalf("answer %d: %d calls of catalyst-api, want 1", tc.status, n)
			}
			evs := pub.events()
			if tc.publish == "" && len(evs) != 0 || tc.publish != "" && (len(evs) != 1 || evs[0].Type != tc.publish) {
				t.Fatalf("answer %d: events %v, want %q", tc.status, evs, tc.publish)
			}
			if tc.publish == "provision.org_create_failed" {
				var fd map[string]string
				_ = json.Unmarshal(evs[0].Data, &fd)
				if !strings.Contains(fd["reason"], "a sentence of catalyst-api") {
					t.Fatalf("the failure event does not carry catalyst-api's sentence: %v", fd)
				}
			}
		})
	}
}

// TestTenantCreated_NoAnswerIsSentAgain — catalyst-api not reached (closed)
// or too slow: nak, so the same order is sent again; nothing is published.
func TestTenantCreated_NoAnswerIsSentAgain(t *testing.T) {
	h, _, pub := apiHarness(t, http.StatusCreated, `{}`)
	h.OrganizationAPI.URL = "http://127.0.0.1:1"
	if err := h.handleTenantCreated(context.Background(), tenantCreatedEvent(t, orderPayload)); err == nil {
		t.Fatal("an unreachable catalyst-api acked the order")
	}
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-release }))
	defer slow.Close()
	defer close(release)
	h.OrganizationAPI.URL, h.OrganizationAPI.Client = slow.URL, &http.Client{Timeout: 50 * time.Millisecond}
	if err := h.handleTenantCreated(context.Background(), tenantCreatedEvent(t, orderPayload)); err == nil {
		t.Fatal("a timed-out call acked the order")
	}
	if len(pub.events()) != 0 {
		t.Fatalf("events published for an order not answered: %v", pub.events())
	}
}

// TestTenantCreated_TheRequestCarriesTheOrder — the route, the bearer, the
// plan, the parent domain, the commerce block with its orderID and the id of
// the event, on which catalyst-api keys a block without an orderID.
func TestTenantCreated_TheRequestCarriesTheOrder(t *testing.T) {
	h, api, _ := apiHarness(t, http.StatusCreated, `{"status":"accepted"}`)
	if err := h.handleTenantCreated(context.Background(), tenantCreatedEvent(t, orderPayload)); err != nil {
		t.Fatal(err)
	}
	c := api.calls()[0]
	if c.method != http.MethodPost || c.path != "/api/v1/internal/organizations" || c.auth != "Bearer provisioning-sa-token" {
		t.Fatalf("request = %s %s auth %q", c.method, c.path, c.auth)
	}
	want := map[string]any{
		"slug": "acme", "displayName": "ACME Corp", "ownerEmail": "owner@example.com", "parentDomain": "omani.homes",
		"planSlug": "m", "tenantID": "tenant-abc", "eventID": "evt-1",
		"commerce": map[string]any{"packageSKU": "plan.m", "addons": []any{"addon.backup"}, "priceSource": "offer:7", "orderID": "order-1"},
	}
	if !reflect.DeepEqual(c.body, want) {
		t.Fatalf("body = %v\nwant   %v", c.body, want)
	}
}

// TestTenantCreated_ThePlanIsNeverGuessed — a catalog that cannot be read is
// a retry with no call; a plan the catalog does not hold goes to catalyst-api
// as it is (catalyst-api refuses it), never as "s".
func TestTenantCreated_ThePlanIsNeverGuessed(t *testing.T) {
	h, api, _ := apiHarness(t, http.StatusUnprocessableEntity, `{"error":"unknown-plan","detail":"plan refused"}`)
	h.CatalogURL = "http://127.0.0.1:1"
	p := orderPayload
	p.PlanID = "8d1f-unknown-uuid"
	if err := h.handleTenantCreated(context.Background(), tenantCreatedEvent(t, p)); err == nil || len(api.calls()) != 0 {
		t.Fatalf("an unreadable catalog: err = %v, calls = %d; want a retry and no call", err, len(api.calls()))
	}
	catalog := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `[{"id":"uuid-of-l","slug":"l"}]`)
	}))
	defer catalog.Close()
	h.CatalogURL = catalog.URL
	if err := h.handleTenantCreated(context.Background(), tenantCreatedEvent(t, p)); err != nil {
		t.Fatalf("a refused plan is acked: %v", err)
	}
	p.PlanID = "uuid-of-l"
	_ = h.handleTenantCreated(context.Background(), tenantCreatedEvent(t, p))
	calls := api.calls()
	if len(calls) != 2 || calls[0].body["planSlug"] != "8d1f-unknown-uuid" || calls[1].body["planSlug"] != "l" {
		t.Fatalf("plans sent = %v", calls)
	}
}

// TestTenantCreated_RefusedInputMakesNoCall — a malformed payload, a slug
// that fails the rule or no owner: acked with the failure event, no call.
func TestTenantCreated_RefusedInputMakesNoCall(t *testing.T) {
	h, api, pub := apiHarness(t, http.StatusCreated, `{}`)
	if err := h.handleTenantCreated(context.Background(), &events.Event{ID: "e", Type: "tenant.created", Data: json.RawMessage(`{not-json`)}); err != nil {
		t.Fatalf("malformed payload: %v", err)
	}
	for _, p := range []tenantCreatedPayload{
		{ID: "t", Slug: "", OwnerEmail: "o@x.example", PlanID: "s"},
		{ID: "t", Slug: "1acme", OwnerEmail: "o@x.example", PlanID: "s"},
		{ID: "t", Slug: "very-long-slug-" + strings.Repeat("x", 50), OwnerEmail: "o@x.example", PlanID: "s"},
		{ID: "t", Slug: "acme", OwnerEmail: "", PlanID: "s"},
	} {
		if err := h.handleTenantCreated(context.Background(), tenantCreatedEvent(t, p)); err != nil {
			t.Fatalf("%+v: %v", p, err)
		}
	}
	if len(api.calls()) != 0 || len(pub.events()) != 5 {
		t.Fatalf("calls = %d, events = %d; want 0 and 5 failure events", len(api.calls()), len(pub.events()))
	}
}

// TestTenantCreated_FullTenantStructDecode — the wire shape carries fields
// the consumer does not read; they are ignored, not refused.
func TestTenantCreated_FullTenantStructDecode(t *testing.T) {
	h, api, pub := apiHarness(t, http.StatusCreated, `{}`)
	raw := []byte(`{"id":"tenant-abc","slug":"acme","name":"ACME Corp","org_type":"company","owner_id":"user-xyz",
		"plan_id":"s","apps":["wordpress"],"custom_domains":[],"status":"provisioning","owner_email":"owner@example.com"}`)
	if err := h.handleTenantCreated(context.Background(), &events.Event{ID: "e", Type: "tenant.created", Data: raw}); err != nil {
		t.Fatal(err)
	}
	if c := api.calls(); len(c) != 1 || c[0].body["slug"] != "acme" || c[0].body["commerce"] != nil || pub.byType("provision.org_created") == nil {
		t.Fatalf("calls = %v, events = %v", c, pub.events())
	}
}

// TestTenantCreated_InstalledByProvisioningIsWhatTheWriterInstalls — from the
// same cart, installedByProvisioning names exactly the products the per-Org
// writer renders an app-<x>.yaml for (a Deployment, or a HelmRelease with the
// ones it implies), so catalyst-api commits no second install of them (CTL-205).
func TestTenantCreated_InstalledByProvisioningIsWhatTheWriterInstalls(t *testing.T) {
	for _, c := range []struct{ cart, want []string }{
		{nil, nil},
		{[]string{"wordpress"}, []string{"wordpress"}},
		{[]string{"openclaw", "umami", "postgres"}, []string{"newapi", "openclaw", "umami"}},
		{[]string{"stalwart-mail", "agenity", "ghost", "no-such-app"}, []string{"agenity", "ghost", "stalwart-mail"}},
	} {
		h, api, _ := apiHarness(t, http.StatusCreated, `{"status":"accepted"}`)
		p := orderPayload
		p.Apps = c.cart
		if err := h.handleTenantCreated(context.Background(), tenantCreatedEvent(t, p)); err != nil {
			t.Fatal(err)
		}
		files, _ := gitops.NewManifestGenerator("clusters/sov/org-tenants").GeneratePerOrgAppsTree("acme", "m", c.cart)
		var writer, sent []string
		for path := range files {
			if name, ok := strings.CutPrefix(filepath.Base(path), "app-"); ok {
				writer = append(writer, strings.TrimSuffix(name, ".yaml"))
			}
		}
		slices.Sort(writer)
		ids, _ := api.calls()[0].body["installedByProvisioning"].([]any)
		for _, id := range ids {
			sent = append(sent, id.(string))
		}
		if !slices.Equal(writer, c.want) || !slices.Equal(sent, c.want) {
			t.Errorf("cart %v: the writer installs %v, the request names %v, want both %v", c.cart, writer, sent, c.want)
		}
	}
}
