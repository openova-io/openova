package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/domain/store"
	"github.com/openova-io/openova/core/services/shared/events"
)

// keptDomains is the store as far as the listener uses it.
type keptDomains struct {
	list []store.Domain
	// breaks is the domain whose removal fails once.
	breaks string
}

func (k *keptDomains) ListDomainsByTenant(_ context.Context, tenantID string) (owned []store.Domain, err error) {
	for _, d := range k.list {
		if d.TenantID == tenantID {
			owned = append(owned, d)
		}
	}
	return owned, nil
}

func (k *keptDomains) DeleteDomain(_ context.Context, id string) error {
	if id == k.breaks {
		k.breaks = ""
		return errors.New("the database is away")
	}
	k.list = slices.DeleteFunc(k.list, func(d store.Domain) bool { return d.ID == id })
	return nil
}

func (k *keptDomains) DeleteDomainsByTenant(_ context.Context, tenantID string) (int64, error) {
	n := len(k.list)
	k.list = slices.DeleteFunc(k.list, func(d store.Domain) bool { return d.TenantID == tenantID })
	return int64(n - len(k.list)), nil
}

func (k *keptDomains) ids() (ids []string) {
	for _, d := range k.list {
		ids = append(ids, d.ID)
	}
	return ids
}

var deletedAt = time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

func someDomains() *keptDomains {
	before, after := deletedAt.Add(-time.Hour), deletedAt.Add(time.Hour)
	return &keptDomains{list: []store.Domain{
		{ID: "shop", TenantID: "org-a", Domain: "acme.example.com", CreatedAt: before},
		{ID: "own", TenantID: "org-a", Domain: "acme.example.org", CreatedAt: before},
		{ID: "similar", TenantID: "org-a2", Domain: "acme-2.example.com", CreatedAt: before},
		{ID: "by-name", TenantID: "acme", Domain: "old.example.com", CreatedAt: before},
		{ID: "by-similar-name", TenantID: "acme-2", Domain: "old-2.example.com", CreatedAt: before},
		{ID: "later", TenantID: "org-a", Domain: "again.example.com", CreatedAt: after},
		{ID: "by-name-later", TenantID: "acme", Domain: "new.example.com", CreatedAt: after},
	}}
}

// reportOf is the Organization controller's report of a deletion: its id is the
// slug, and tenant_id, when the Organization carried one, the record's id.
func reportOf(slug, tenantID string) *events.Event {
	body := map[string]string{"id": slug, "slug": slug}
	if tenantID != "" {
		body["tenant_id"] = tenantID
	}
	payload, _ := json.Marshal(body)
	return &events.Event{ID: "uid-1-start", Type: "tenant.deleted", Source: organizationController,
		TenantID: slug, Timestamp: deletedAt, Data: payload}
}

// An Organization deleted in the console frees its names, and those alone:
// another Organization with a similar name keeps its own, and so does whoever
// registered one after the deletion.
func TestEndedElsewhere_TheNamesAreFree(t *testing.T) {
	for name, c := range map[string]struct {
		event *events.Event
		kept  []string
	}{
		"by the record":             {reportOf("acme", "org-a"), []string{"similar", "by-name", "by-similar-name", "later", "by-name-later"}},
		"by the name alone":         {reportOf("acme", ""), []string{"shop", "own", "similar", "by-similar-name", "later", "by-name-later"}},
		"one that was never known":  {reportOf("other", "no-such-record"), someDomains().ids()},
		"the order, by its own id":  {mkTenantDeletedEvent("org-a", "acme"), []string{"similar", "by-name", "by-similar-name", "by-name-later"}},
		"an order for another name": {mkTenantDeletedEvent("no-such-record", "acme"), someDomains().ids()},
	} {
		t.Run(name, func(t *testing.T) {
			kept := someDomains()
			listener := &TenantConsumer{deleter: kept}
			for range 2 { // the second delivery changes nothing
				if err := listener.handleTenantDeleted(context.Background(), c.event); err != nil {
					t.Fatal(err)
				}
				if got := kept.ids(); !slices.Equal(got, c.kept) {
					t.Fatalf("kept %v, want %v", got, c.kept)
				}
			}
		})
	}
}

// A removal that breaks off is finished by the next delivery.
func TestEndedElsewhere_TheNextDeliveryFinishesWhatBrokeOff(t *testing.T) {
	kept := someDomains()
	kept.breaks = "own"
	listener := &TenantConsumer{deleter: kept}
	if err := listener.handleTenantDeleted(context.Background(), reportOf("acme", "org-a")); err == nil {
		t.Fatal("the failure is not returned, so the event does not come again")
	}
	if got := kept.ids(); slices.Contains(got, "shop") || !slices.Contains(got, "own") {
		t.Fatalf("kept %v after the failure, want it to have broken off half way", got)
	}
	if err := listener.handleTenantDeleted(context.Background(), reportOf("acme", "org-a")); err != nil {
		t.Fatal(err)
	}
	if got := kept.ids(); slices.Contains(got, "own") {
		t.Errorf("kept %v, want the rest gone", got)
	}
}
