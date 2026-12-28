package recordoverlap

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/tenant/catalog"
	"github.com/openova-io/openova/core/services/tenant/handlers"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// heard keeps the types of the events a handler published.
type heard struct {
	mu    sync.Mutex
	types []string
}

func (b *heard) Publish(_ context.Context, _ string, e *events.Event) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.types = append(b.types, e.Type)
	return nil
}

func (b *heard) Close() {}

// whileHeld sends a request while another change holds the Organization, lets
// that change write and answers what the request was answered. The pause gives
// the request the time to come as far as it can: a handler that reads before it
// waits has read the record by then. A pause that is too short hides such a
// handler, it never fails a right one.
func whileHeld(t *testing.T, h *handlers.Handler, s *store.Store, id string,
	c request, slug string, change func(*store.LockedOrganization)) *httptest.ResponseRecorder {
	t.Helper()
	ctx := context.Background()
	org, err := s.LockOrganization(ctx, id)
	must(t, err)
	answered := make(chan *httptest.ResponseRecorder)
	go func() {
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(c.body))
		r.SetPathValue("id", id)
		r.SetPathValue("slug", slug)
		answer := httptest.NewRecorder()
		c.handle(h)(answer, r.WithContext(middleware.WithClaims(ctx, c.claims)))
		answered <- answer
	}()
	time.Sleep(200 * time.Millisecond)
	change(org)
	org.Release()
	return <-answered
}

// A change that waited for another one decides from what that one wrote, and
// keeps it.
func TestAStatusChangeReadsAfterTheChangeItWaitedFor(t *testing.T) {
	for name, c := range map[string]struct {
		request
		status string
	}{
		"delete": {request{"", owner,
			func(h *handlers.Handler) http.HandlerFunc { return h.DeleteOrg }}, "deleted"},
		"admin delete": {request{"", superadmin,
			func(h *handlers.Handler) http.HandlerFunc { return h.AdminDeleteTenant }}, "deleted"},
		"admin status": {request{`{"status":"suspended"}`, superadmin,
			func(h *handlers.Handler) http.HandlerFunc { return h.AdminUpdateStatus }}, "suspended"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s := store.New(client, newDatabase(t))
			h := &handlers.Handler{Store: s, Producer: &heard{}}
			o := newOrganization(t, s, active)
			must(t, s.AddMember(ctx, &store.Member{TenantID: o.ID, UserID: "owner", Role: "owner"}))
			answer := whileHeld(t, h, s, o.ID, c.request, "", func(org *store.LockedOrganization) {
				must(t, org.AtomicAppendApps(ctx, o.ID, []string{paidApp}, nil))
			})
			if answer.Code != http.StatusOK {
				t.Fatalf("answered %d: %s", answer.Code, answer.Body)
			}
			got := read(t, s, o.ID)
			if got.Status != c.status || !slices.Contains(got.Apps, paidApp) {
				t.Errorf("status %q and apps %v, want %q and the app of the change before", got.Status, got.Apps, c.status)
			}
		})
	}
}

// An install or a removal that waited for another one finds the application as
// that one left it, and orders nothing a second time.
func TestAnApplicationChangeReadsAfterTheChangeItWaitedFor(t *testing.T) {
	apps := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]catalog.App{
			{ID: paidApp, Slug: "shop", Deployable: true},
			{ID: unpaidApp, Slug: "blog", Deployable: true},
		})
	}))
	defer apps.Close()
	for name, c := range map[string]struct {
		request
		slug, want string
		change     func(context.Context, *store.LockedOrganization, string) error
	}{
		"install": {request{`{"slug":"shop"}`, owner,
			func(h *handlers.Handler) http.HandlerFunc { return h.InstallApp }}, "", "already_installed",
			func(ctx context.Context, org *store.LockedOrganization, id string) error {
				return org.AtomicAppendApps(ctx, id, []string{paidApp}, nil)
			}},
		"uninstall": {request{"", owner,
			func(h *handlers.Handler) http.HandlerFunc { return h.UninstallApp }}, "blog", "not_installed",
			func(ctx context.Context, org *store.LockedOrganization, id string) error {
				return org.RemoveAppFromTenant(ctx, id, unpaidApp)
			}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s := store.New(client, newDatabase(t))
			told := &heard{}
			h := &handlers.Handler{Store: s, Producer: told, Catalog: catalog.New(apps.URL)}
			o := newOrganization(t, s, active)
			must(t, s.AddMember(ctx, &store.Member{TenantID: o.ID, UserID: "owner", Role: "owner"}))
			answer := whileHeld(t, h, s, o.ID, c.request, c.slug, func(org *store.LockedOrganization) {
				must(t, c.change(ctx, org, o.ID))
			})
			if answer.Code != http.StatusOK || !strings.Contains(answer.Body.String(), c.want) {
				t.Errorf("answered %d: %s, want %s", answer.Code, answer.Body, c.want)
			}
			if len(told.types) != 0 {
				t.Errorf("published %v, want nothing", told.types)
			}
		})
	}
}
