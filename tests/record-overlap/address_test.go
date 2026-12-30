package recordoverlap

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/tenant/catalog"
	"github.com/openova-io/openova/core/services/tenant/handlers"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// names keeps, for each event, the slug of the Organization it names.
type names struct {
	mu   sync.Mutex
	sent []string
}

func (n *names) Publish(_ context.Context, _ string, e *events.Event) error {
	var data struct {
		Slug       string `json:"slug"`
		TenantSlug string `json:"tenant_slug"`
	}
	if err := json.Unmarshal(e.Data, &data); err != nil {
		return err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.sent = append(n.sent, e.Type+" "+data.Slug+data.TenantSlug)
	return nil
}

func (n *names) Close() {}

// An Organization's address is set once, at its creation. An update cannot
// change it, and whatever its owner asks for afterwards, an install, an
// uninstall, the state of its applications and its removal, names it by the slug
// of its own record, also where the record holds another subdomain.
func TestAnOrganizationIsNamedByItsOwnRecord(t *testing.T) {
	var asked atomic.Int64
	services := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/catalog/apps":
			_, _ = w.Write([]byte(`[{"id":"unpaid","slug":"wordpress","kind":"app","deployable":true},{"id":"second","slug":"umami","kind":"app","deployable":true},{"id":"db","slug":"postgres","kind":"service","deployable":true}]`))
		case "/provisioning/backing-services":
			asked.Add(1)
			if got := r.URL.Query().Get("slug"); got != "example" {
				t.Errorf("the state of the applications is asked for %q, want example", got)
			}
			_, _ = w.Write([]byte(`{"services":[]}`))
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	defer services.Close()
	s := store.New(client, newDatabase(t))
	sent := &names{}
	h := &handlers.Handler{Store: s, Producer: sent, Catalog: catalog.New(services.URL), ProvisioningURL: services.URL}
	ctx := context.Background()

	o := &store.Tenant{Slug: "example", Subdomain: "another", OwnerID: "owner", Status: active, Apps: []string{unpaidApp, "db"}}
	must(t, s.CreateTenant(ctx, o))
	must(t, s.AddMember(ctx, &store.Member{TenantID: o.ID, UserID: "owner", Role: "owner"}))

	ask := func(what string, handle http.HandlerFunc, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		r.SetPathValue("id", o.ID)
		r.SetPathValue("slug", "wordpress")
		answer := httptest.NewRecorder()
		handle(answer, r.WithContext(middleware.WithClaims(ctx, owner)))
		if answer.Code != want {
			t.Fatalf("%s: %d %s, want %d", what, answer.Code, answer.Body, want)
		}
		return answer
	}
	ask("another address", h.UpdateOrg, `{"name":"`+replacedBy+`","subdomain":"another"}`, http.StatusBadRequest)
	if got := read(t, s, o.ID); got.Name != "" || got.Subdomain != "example" {
		t.Errorf("after the refused update the name is %q and the subdomain %q, want none and example", got.Name, got.Subdomain)
	}
	ask("another name", h.UpdateOrg, `{"name":"`+replacedBy+`"}`, http.StatusOK)
	for what, handle := range map[string]http.HandlerFunc{"the record": h.GetOrg, "the subdomain for billing": h.InternalGetSubdomain} {
		var answer struct {
			Subdomain string `json:"subdomain"`
		}
		must(t, json.Unmarshal(ask(what, handle, "", http.StatusOK).Body.Bytes(), &answer))
		if answer.Subdomain != "example" {
			t.Errorf("%s says %q, want example", what, answer.Subdomain)
		}
	}
	ask("the state", h.ListAppStatuses, "", http.StatusOK)
	ask("the state of the services", h.ListBackingServices, "", http.StatusOK)
	if asked.Load() != 2 {
		t.Errorf("the state was asked for %d times, want 2", asked.Load())
	}
	ask("install", h.InstallApp, `{"slug":"umami"}`, http.StatusOK)
	ask("uninstall", h.UninstallApp, "", http.StatusOK)
	ask("removal", h.DeleteOrg, "", http.StatusOK)
	want := []string{"tenant.app_install_requested example", "tenant.app_uninstall_requested example", "tenant.deleted example"}
	if !slices.Equal(sent.sent, want) {
		t.Errorf("the events are %q, want %q", sent.sent, want)
	}
}
