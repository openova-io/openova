package recordoverlap

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/tenant/handlers"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// orders keeps, for each event, its type and the Organization it names.
type orders struct{ sent []string }

func (o *orders) Publish(_ context.Context, _ string, e *events.Event) error {
	var data struct{ ID, Slug string }
	if err := json.Unmarshal(e.Data, &data); err != nil {
		return err
	}
	o.sent = append(o.sent, e.Type+" "+data.ID+" "+data.Slug)
	return nil
}

func (o *orders) Close() {}

// A deletion is written before it is ordered, and the order can be lost in
// between. The Organization then runs on behind a record that says "deleted",
// so its owner, and nobody else, can delete it again until the deletion is
// reported. Everything else of the deleted Organization stays closed, to its
// owner too.
func TestTheOwnerRepeatsADeletionThatWasNeverOrdered(t *testing.T) {
	ctx := context.Background()
	s := store.New(client, newDatabase(t))
	o := newOrganization(t, s, active)
	another := &store.Tenant{Slug: "another", OwnerID: "stranger", Status: active}
	must(t, s.CreateTenant(ctx, another))
	for _, m := range []store.Member{
		{TenantID: o.ID, UserID: "owner", Role: "owner"},
		{TenantID: o.ID, UserID: "its-admin", Role: "admin"},
		{TenantID: o.ID, UserID: "its-member", Role: "member"},
		{TenantID: o.ID, UserID: "former", Role: "admin"},
		{TenantID: another.ID, UserID: "stranger", Role: "owner"},
		{TenantID: another.ID, UserID: "its-neighbour", Role: "admin"},
	} {
		must(t, s.AddMember(ctx, &m))
	}
	members, err := s.ListMembers(ctx, o.ID)
	must(t, err)
	for _, m := range members {
		if m.UserID == "former" {
			must(t, s.RemoveMemberByID(ctx, o.ID, m.ID))
		}
	}

	sent := &orders{}
	h := &handlers.Handler{Store: s, Producer: noBroker{}}
	ask := func(claims map[string]any, method, path, body string) int {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if claims != nil {
			r = r.WithContext(middleware.WithClaims(ctx, claims))
		}
		w := httptest.NewRecorder()
		h.Routes().ServeHTTP(w, r)
		return w.Code
	}
	path := "/organizations/" + o.ID

	if got := ask(owner, http.MethodDelete, path, ""); got != http.StatusOK {
		t.Fatalf("the deletion without a broker was answered %d, want 200", got)
	}
	if got := read(t, s, o.ID).Status; got != "deleted" {
		t.Fatalf("status %q after the deletion, want deleted", got)
	}
	h.Producer = sent

	for name, c := range map[string]struct {
		claims map[string]any
		want   int
	}{
		"an administrator of the Organization":   {map[string]any{"sub": "its-admin"}, http.StatusForbidden},
		"a member of the Organization":           {map[string]any{"sub": "its-member"}, http.StatusForbidden},
		"a former member":                        {map[string]any{"sub": "former"}, http.StatusForbidden},
		"the owner of another Organization":      {map[string]any{"sub": "stranger"}, http.StatusForbidden},
		"an administrator of another one":        {map[string]any{"sub": "its-neighbour"}, http.StatusForbidden},
		"a caller without a session":             {nil, http.StatusUnauthorized},
		"a session that names nobody":            {map[string]any{}, http.StatusUnauthorized},
		"a sovereign-admin on the owner's route": {superadmin, http.StatusForbidden},
	} {
		if got := ask(c.claims, http.MethodDelete, path, ""); got != c.want {
			t.Errorf("%s repeats the deletion: answered %d, want %d", name, got, c.want)
		}
	}
	for _, c := range []struct{ method, path, body string }{
		{http.MethodGet, "", ""},
		{http.MethodPut, "", `{"name":"` + replacedBy + `"}`},
		{http.MethodGet, "/members", ""},
		{http.MethodPost, "/members", `{"email":"new@example.com"}`},
		{http.MethodDelete, "/members/its-member", ""},
		{http.MethodPost, "/apps", `{"slug":"wordpress"}`},
		{http.MethodDelete, "/apps/wordpress", ""},
		{http.MethodGet, "/apps/wordpress/uninstall-preview", ""},
		{http.MethodGet, "/backing-services", ""},
		{http.MethodGet, "/app-statuses", ""},
	} {
		if got := ask(owner, c.method, path+c.path, c.body); got != http.StatusForbidden {
			t.Errorf("%s %s of a deleted Organization was answered %d to its owner, want 403", c.method, c.path, got)
		}
	}
	if len(sent.sent) != 0 {
		t.Errorf("refused callers sent %v, want nothing", sent.sent)
	}

	if got := ask(owner, http.MethodDelete, path, ""); got != http.StatusOK {
		t.Errorf("the owner repeats the deletion: answered %d, want 200", got)
	}
	if want := []string{"tenant.deleted " + o.ID + " example"}; !slices.Equal(sent.sent, want) {
		t.Errorf("sent %v, want %v", sent.sent, want)
	}

	// The deletion is reported: the member rows are gone, and the right with them.
	n, applied, err := s.DeleteMembersByTenant(ctx, o.ID)
	must(t, err)
	if !applied || n != 3 {
		t.Errorf("the reported deletion took %d member rows (applied: %v), want all 3", n, applied)
	}
	if got := ask(owner, http.MethodDelete, path, ""); got != http.StatusForbidden {
		t.Errorf("after the reported deletion the former owner was answered %d, want 403", got)
	}
	if got := read(t, s, another.ID).Status; got != active || len(sent.sent) > 1 {
		t.Errorf("the other Organization is %q and %v was sent, want it active and one order", got, sent.sent)
	}
}
