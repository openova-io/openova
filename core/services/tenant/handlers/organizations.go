package handlers

import (
	"context"
	"slices"
	"time"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// records is where the handlers and the event consumers find the
// Organizations. They change and read them through store.Organizations only,
// which says what changes; the store's package holds how.
type records interface {
	Organizations(out store.Events) store.Organizations
}

// organizations are the Organizations, with the events of their changes going
// to the handler's producer.
func (h *Handler) organizations() store.Organizations { return h.Store.Organizations(h.Producer) }

// organizations are the Organizations. What this consumer changes has no
// events: it writes down what provisioning reported.
func (c *ConsumerHandler) organizations() store.Organizations { return c.Store.Organizations(nil) }

// over is the same handler, whose events go to out.
func (h *Handler) over(out store.Events) *Handler {
	over := *h
	over.Producer = out
	return &over
}

// changing is the seam for changeOrganization: the events of its changes are
// handed over by announce, nil when they have none.
type changing struct {
	store.Organizations
	announce func(ctx context.Context, out store.Events, written *store.Tenant) error
}

func (h *Handler) changing(announce func(ctx context.Context, out store.Events, written *store.Tenant) error) changing {
	return changing{h.organizations(), announce}
}

// UpdateTenant is store.Organizations.Change with the events of this caller.
func (c changing) UpdateTenant(ctx context.Context, id string, edit func(*store.Tenant) error) (*store.Tenant, error) {
	return c.Change(ctx, id, store.Change{Edit: edit, Announce: c.announce})
}

// administered is the seam for setStatus: a plain change, or a launch.
type administered struct {
	store.LaunchRecords
	changing
}

// tenantDeleted hands over the event of a soft delete. The removal of an
// Organization names it by its own record: the id, and the slug it was created
// with. When it is not taken, the store logs it and the answer to the caller
// stays.
func tenantDeleted(ctx context.Context, out store.Events, t *store.Tenant) error {
	evt, err := events.NewEvent("tenant.deleted", "tenant-service", t.ID, map[string]string{"id": t.ID, "slug": t.Slug})
	if err != nil {
		return err
	}
	pubCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return out.Publish(pubCtx, "org.tenant.events", evt)
}

// addApps adds the apps that are not on the record yet.
func addApps(t *store.Tenant, ids ...string) {
	for _, id := range ids {
		if id != "" && !contains(t.Apps, id) {
			t.Apps = append(t.Apps, id)
		}
	}
}

// removeApps takes the apps and their states off the record.
func removeApps(t *store.Tenant, ids ...string) {
	t.Apps = slices.DeleteFunc(slices.Clone(t.Apps), func(id string) bool { return slices.Contains(ids, id) })
	clearAppStates(t, ids...)
}

func setAppStates(t *store.Tenant, state string, ids ...string) {
	if t.AppStates == nil {
		t.AppStates = make(map[string]string, len(ids))
	}
	for _, id := range ids {
		if id != "" {
			t.AppStates[id] = state
		}
	}
}

func clearAppStates(t *store.Tenant, ids ...string) {
	for _, id := range ids {
		delete(t.AppStates, id)
	}
}
