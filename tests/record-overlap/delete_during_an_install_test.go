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

	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/tenant/catalog"
	"github.com/openova-io/openova/core/services/tenant/handlers"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// The owner deletes the Organization before his install or his removal of an
// application is decided, or while it waits for the catalog. Nothing is
// ordered after the deletion, and the deleted record stays as it was.
func TestNoApplicationIsOrderedAfterTheDeletion(t *testing.T) {
	remove := request{"", owner, func(h *handlers.Handler) http.HandlerFunc { return h.DeleteOrg }}
	install := request{`{"slug":"shop"}`, owner, func(h *handlers.Handler) http.HandlerFunc { return h.InstallApp }}
	uninstall := request{"", owner, func(h *handlers.Handler) http.HandlerFunc { return h.UninstallApp }}
	for name, c := range map[string]struct {
		request
		slug   string
		before bool // the deletion comes before the request, not while it waits
	}{
		"install":             {install, "", false},
		"uninstall":           {uninstall, "blog", false},
		"install, after it":   {install, "", true},
		"uninstall, after it": {uninstall, "blog", true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s := store.New(client, newDatabase(t))
			o := newOrganization(t, s, active)
			must(t, s.AddMember(ctx, &store.Member{TenantID: o.ID, UserID: "owner", Role: "owner"}))
			told := &heard{}
			h := &handlers.Handler{Store: s, Producer: told}
			var once sync.Once
			deleteIt := func() {
				once.Do(func() {
					if answer := remove.send(ctx, h, o.ID); answer.Code != http.StatusOK {
						t.Errorf("the deletion was answered %d: %s", answer.Code, answer.Body)
					}
				})
			}
			apps := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				deleteIt()
				_ = json.NewEncoder(w).Encode([]catalog.App{
					{ID: paidApp, Slug: "shop", Deployable: true},
					{ID: unpaidApp, Slug: "blog", Deployable: true},
				})
			}))
			defer apps.Close()
			h.Catalog = catalog.New(apps.URL)
			if c.before {
				deleteIt()
			}

			r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(c.body))
			r.SetPathValue("id", o.ID)
			r.SetPathValue("slug", c.slug)
			answer := httptest.NewRecorder()
			c.handle(h)(answer, r.WithContext(middleware.WithClaims(ctx, c.claims)))

			want := http.StatusNotFound
			if c.before { // a deleted Organization gives nobody a role any more
				want = http.StatusForbidden
			}
			if answer.Code != want {
				t.Errorf("answered %d: %s, want %d", answer.Code, answer.Body, want)
			}
			if !slices.Equal(told.types, []string{"tenant.deleted"}) {
				t.Errorf("published %v, want the deletion alone", told.types)
			}
			got := read(t, s, o.ID)
			if got.Status != "deleted" || !slices.Equal(got.Apps, o.Apps) || len(got.AppStates) != 0 {
				t.Errorf("status %q, apps %v, states %v, want the deleted record with %v and no state",
					got.Status, got.Apps, got.AppStates, o.Apps)
			}
		})
	}
}
