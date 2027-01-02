package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// fakeMembersDeleter records the arguments passed to DeleteMembersByTenant so
// the consumer's behavior can be asserted without a live FerretDB. It holds no
// record of any Organization.
type fakeMembersDeleter struct {
	endedRecords
	calls []string
	n     int64
	err   error
}

func (f *fakeMembersDeleter) DeleteMembersByTenant(_ context.Context, tenantID string) (int64, bool, error) {
	f.calls = append(f.calls, tenantID)
	if f.err != nil {
		return 0, false, f.err
	}
	return f.n, true, nil
}

func (*fakeMembersDeleter) GetTenant(context.Context, string) (*store.Tenant, error) { return nil, nil }

func (*fakeMembersDeleter) TenantsBySlug(context.Context, string) ([]store.Tenant, error) {
	return nil, nil
}

// mkMembersTenantDeletedEvent is the report of the Organization controller: its
// id is the slug, and tenant_id is the id of the record.
func mkMembersTenantDeletedEvent(tenantID, slug string) *events.Event {
	payload, _ := json.Marshal(map[string]string{"id": slug, "slug": slug, "tenant_id": tenantID})
	return &events.Event{
		ID:       "evt-mem-td",
		Type:     "tenant.deleted",
		Source:   organizationController,
		TenantID: slug,
		Data:     payload,
	}
}

// TestMembersHandleTenantDeleted_DeletesMembers is the primary #96 regression
// guard. The report of a deletion must trigger exactly one purge of member rows,
// keyed by the id of the record in the payload.
func TestMembersHandleTenantDeleted_DeletesMembers(t *testing.T) {
	fake := &fakeMembersDeleter{n: 5}
	c := &MembersCleanupConsumer{ended: fake}

	if err := c.handleTenantDeleted(context.Background(), mkMembersTenantDeletedEvent("tenant-7", "acme")); err != nil {
		t.Fatalf("handleTenantDeleted: %v", err)
	}
	if got := fake.calls; len(got) != 1 || got[0] != "tenant-7" {
		t.Fatalf("expected one delete for tenant-7, got %v", got)
	}
}

// TestMembersHandleTenantDeleted_KeepsTheMembers: the order of the tenant
// service can still be refused, and the owner must then find the Organization; a
// report without the record's id finds nobody when no record has the name.
// Neither purges, neither is delivered again.
func TestMembersHandleTenantDeleted_KeepsTheMembers(t *testing.T) {
	order := mkMembersTenantDeletedEvent("tenant-7", "acme")
	order.Source, order.TenantID = "tenant-service", "tenant-7"
	for name, evt := range map[string]*events.Event{
		"the order":                      order,
		"a report without the record id": mkMembersTenantDeletedEvent("", "acme"),
	} {
		t.Run(name, func(t *testing.T) {
			fake := &fakeMembersDeleter{}
			c := &MembersCleanupConsumer{ended: fake}
			if err := c.handleTenantDeleted(context.Background(), evt); err != nil {
				t.Fatalf("handleTenantDeleted: %v", err)
			}
			if len(fake.calls) != 0 {
				t.Fatalf("members purged for %v, want none", fake.calls)
			}
		})
	}
}

// TestMembersHandleTenantDeleted_MalformedPayloadCommitsPastPoisonPill ensures
// a non-object payload doesn't wedge the partition — log + nil error so the
// offset advances.
func TestMembersHandleTenantDeleted_MalformedPayloadCommitsPastPoisonPill(t *testing.T) {
	fake := &fakeMembersDeleter{}
	c := &MembersCleanupConsumer{ended: fake}
	evt := &events.Event{
		ID:       "evt",
		Type:     "tenant.deleted",
		TenantID: "tenant-x",
		Data:     json.RawMessage(`"not an object"`),
	}
	if err := c.handleTenantDeleted(context.Background(), evt); err != nil {
		t.Fatalf("handleTenantDeleted: %v", err)
	}
	if len(fake.calls) != 0 {
		t.Fatal("store must not be called when payload is malformed")
	}
}

// TestMembersHandleTenantDeleted_StoreErrorPropagates: a real DB failure must
// surface so the consumer does NOT commit and the event is redelivered.
func TestMembersHandleTenantDeleted_StoreErrorPropagates(t *testing.T) {
	fake := &fakeMembersDeleter{err: fmt.Errorf("ferretdb: connection refused")}
	c := &MembersCleanupConsumer{ended: fake}
	if err := c.handleTenantDeleted(context.Background(), mkMembersTenantDeletedEvent("tenant-7", "acme")); err == nil {
		t.Fatal("expected error to propagate so broker redelivers, got nil")
	}
}

// Without the Organization's status nothing is purged: the event comes again.
func TestMembersHandleTenantDeleted_UnreadStatusPurgesNothing(t *testing.T) {
	f, s := newFakeDocStore(t)
	seedOrg(f, statusDeleted)
	f.set(func() {
		f.refuse = func(command string, _ map[string]any) bool { return command == "find" }
	})
	c := &MembersCleanupConsumer{Store: s}
	if err := c.handleTenantDeleted(t.Context(), mkMembersTenantDeletedEvent(lateOrg, "acme")); err == nil {
		t.Error("the read error is not returned, so the event is lost")
	}
	if n := f.count("members"); n != 1 {
		t.Errorf("%d members left without knowing the status, want 1", n)
	}
}

// A label that holds no record's id, here the slug: there is no such record, and
// the members are asked for by it alone, so none is found.
func TestMembersHandleTenantDeleted_TheControllersEventAsksByItsIDAlone(t *testing.T) {
	fake := &fakeMembersDeleter{}
	c := &MembersCleanupConsumer{ended: fake}
	for range 2 {
		if err := c.handleTenantDeleted(context.Background(), mkMembersTenantDeletedEvent("acme", "acme")); err != nil {
			t.Fatal(err)
		}
	}
	if len(fake.calls) != 2 || fake.calls[0] != "acme" || fake.calls[1] != "acme" {
		t.Fatalf("asked for the members of %v, want the event's id alone, twice", fake.calls)
	}
}
