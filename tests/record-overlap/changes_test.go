package recordoverlap

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/tenant/handlers"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// The owner renames the Organization in the moment its payment settles. The
// request writes the whole record back, so it holds the Organization from the
// read on: both changes stay, whichever comes first.
func TestAnEditOfTheOrganizationNeverUndoesItsLaunch(t *testing.T) {
	s := store.New(client, newDatabase(t))
	h := &handlers.Handler{Store: s}
	undone, lost := 0, 0
	for range rounds {
		o := newOrganization(t, s, unpaid)
		must(t, s.AddMember(context.Background(), &store.Member{TenantID: o.ID, UserID: "owner", Role: "owner"}))
		var won bool
		answer := httptest.NewRecorder()
		atOnce(launch(t, s, o.ID, unpaid, "", &won), func() {
			req := httptest.NewRequest(http.MethodPut, "/organizations/"+o.ID, strings.NewReader(`{"name":"`+replacedBy+`"}`))
			req.SetPathValue("id", o.ID)
			h.UpdateOrg(answer, req.WithContext(middleware.WithClaims(req.Context(), map[string]any{"sub": "owner"})))
		})
		if answer.Code != http.StatusOK {
			t.Fatalf("the edit was answered %d: %s", answer.Code, answer.Body)
		}
		got := read(t, s, o.ID)
		if !won || got.Status != launched || len(got.Apps) != 1 || got.Apps[0] != paidApp {
			undone++
		}
		if got.Name != replacedBy {
			lost++
		}
	}
	t.Logf("%d rounds: the launch was undone in %d, the edit was lost in %d", rounds, undone, lost)
	if undone+lost > 0 {
		t.Errorf("of %d rounds, the launch was undone in %d and the edit lost in %d", rounds, undone, lost)
	}
}

// changeApp puts the application and its state into the record, as the service
// does it: through the one seam.
func changeApp(ctx context.Context, s *store.Store, id, app, state string) error {
	_, err := s.Organizations(nil).Change(ctx, id, store.Change{Edit: func(t *store.Tenant) error {
		if !slices.Contains(t.Apps, app) {
			t.Apps = append(t.Apps, app)
		}
		if t.AppStates == nil {
			t.AppStates = map[string]string{}
		}
		t.AppStates[app] = state
		return nil
	}})
	return err
}

// Two Applications of one Organization change at the same time: an install is
// asked for while another one reports its end. Neither takes the other away.
func TestTwoApplicationChangesAtOnceBothStay(t *testing.T) {
	s := store.New(client, newDatabase(t))
	ctx := context.Background()
	lost := 0
	for range rounds {
		o := newOrganization(t, s, active)
		atOnce(func() {
			if err := changeApp(ctx, s, o.ID, "second", "installing"); err != nil {
				t.Error(err)
			}
		}, func() {
			if err := changeApp(ctx, s, o.ID, unpaidApp, "installed"); err != nil {
				t.Error(err)
			}
		})
		got := read(t, s, o.ID)
		if len(got.Apps) != 2 || got.AppStates["second"] != "installing" || got.AppStates[unpaidApp] != "installed" {
			lost++
		}
	}
	t.Logf("%d rounds: one of the two changes was lost in %d", rounds, lost)
	if lost > 0 {
		t.Errorf("of %d rounds, one of the two changes was lost in %d", rounds, lost)
	}
}
