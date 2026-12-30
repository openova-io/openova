package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// namedIn is the Organization an event asks a change of.
func namedIn(t *testing.T, e *events.Event) string {
	t.Helper()
	var data struct {
		Slug       string `json:"slug"`
		TenantSlug string `json:"tenant_slug"`
	}
	if err := json.Unmarshal(e.Data, &data); err != nil {
		t.Fatal(err)
	}
	return data.Slug + data.TenantSlug
}

// An Organization's address is set once, at its creation: an update cannot
// change it, and nothing else of that update is written. The removal that
// follows names the Organization by its own record.
func TestUpdateOrganization_KeepsTheAddress(t *testing.T) {
	another, same, name := "another", "acme", "Acme and Sons"
	for _, status := range []string{statusActive, statusFailed, statusPendingPayment} {
		s := parkedOrder()
		s.t.Status = status
		before := s.t
		rec := httptest.NewRecorder()
		updateOrganization(rec, httptest.NewRequest(http.MethodPut, "/", nil), s, "t-1", orgUpdate{Name: &name, Subdomain: &another}, nil)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "cannot be changed. Nothing was changed") {
			t.Errorf("%s: %d %s, want 400 in plain words", status, rec.Code, rec.Body)
		}
		if !reflect.DeepEqual(s.t, before) {
			t.Errorf("%s: the record is %+v, want it as it was", status, s.t)
		}
		prod := &recordingProducer{}
		(&Handler{Producer: prod}).announceDeleted(&s.t)
		if len(prod.published) != 1 || namedIn(t, prod.published[0]) != "acme" || prod.published[0].TenantID != "t-1" {
			t.Errorf("%s: the removal is announced as %+v, want t-1 with the slug acme", status, prod.published)
		}

		// An update that names the address it has is an update like any other.
		rec = httptest.NewRecorder()
		updateOrganization(rec, httptest.NewRequest(http.MethodPut, "/", nil), s, "t-1", orgUpdate{Name: &name, Subdomain: &same}, nil)
		if rec.Code != http.StatusOK || s.t.Name != name || s.t.Subdomain != "acme" {
			t.Errorf("%s: %d %s, record %+v, want the new name", status, rec.Code, rec.Body, s.t)
		}
	}
}

// What acts on an Organization names it by the slug it was created with, also
// where a record holds another subdomain.
func TestTheSlugNamesTheOrganization(t *testing.T) {
	o := &store.Tenant{ID: "t-1", Slug: "acme", Subdomain: "another", ParentDomain: "homes.example", Apps: []string{"wordpress"}}
	prod := &recordingProducer{}
	h := &Handler{Producer: prod}
	h.announceDeleted(o)
	h.dispatchFunnelCartInstall(context.Background(), o, "")
	if len(prod.published) != 2 {
		t.Fatalf("%d events, want the removal and the install", len(prod.published))
	}
	for _, e := range prod.published {
		if got := namedIn(t, e); got != "acme" {
			t.Errorf("%s names %q, want acme", e.Type, got)
		}
	}
	if got := deriveTenantConsoleHost(o); got != "console.acme.homes.example" {
		t.Errorf("the console is at %q, want console.acme.homes.example", got)
	}
}
