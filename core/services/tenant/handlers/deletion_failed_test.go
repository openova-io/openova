package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// fakeDeletionFailer records what the consumer writes onto a record.
type fakeDeletionFailer struct {
	calls [][2]string
	err   error
}

func (f *fakeDeletionFailer) FailDeletion(_ context.Context, id, sentence string) (bool, error) {
	f.calls = append(f.calls, [2]string{id, sentence})
	return f.err == nil, f.err
}

// tenantFailedBroker delivers one provision.tenant_failed event to Start, the
// way the service receives it, and keeps what the handler answered.
type tenantFailedBroker struct {
	payload map[string]string
	answer  error
}

func (b *tenantFailedBroker) Subscribe(_ context.Context, handler func(*events.Event) error) error {
	data, err := json.Marshal(b.payload)
	if err != nil {
		return err
	}
	b.answer = handler(&events.Event{ID: "evt", Type: "provision.tenant_failed", TenantID: "id-a", Data: data})
	return nil
}

func (b *tenantFailedBroker) Close() {}

// TestTenantFailed_ARefusedDeletionIsToldToTheOwner: the control plane did not
// delete the Organization, so its record stays, says so with the sentence of the
// provisioning service, and a store that is away gets the event again.
func TestTenantFailed_ARefusedDeletionIsToldToTheOwner(t *testing.T) {
	const sentence = "could not be deleted"
	down := errors.New("the store is away")
	for name, tc := range map[string]struct {
		action   string
		storeErr error
		want     [][2]string
	}{
		"a deletion":                    {action: "delete", want: [][2]string{{"id-a", sentence}}},
		"a deletion, the store is away": {action: "delete", storeErr: down, want: [][2]string{{"id-a", sentence}}},
		"another action":                {action: "create"},
	} {
		t.Run(name, func(t *testing.T) {
			fake := &fakeDeletionFailer{err: tc.storeErr}
			broker := &tenantFailedBroker{payload: map[string]string{"action": tc.action, "error": sentence}}
			if err := (&ConsumerHandler{failer: fake}).Start(context.Background(), broker); err != nil {
				t.Fatal(err)
			}
			if !errors.Is(broker.answer, tc.storeErr) {
				t.Errorf("answer to the broker = %v, want %v", broker.answer, tc.storeErr)
			}
			if !reflect.DeepEqual(fake.calls, tc.want) {
				t.Errorf("written = %v, want %v", fake.calls, tc.want)
			}
		})
	}
}

// fakeMembership is one member row and one record.
type fakeMembership struct{ status string }

func (f fakeMembership) GetMemberRole(context.Context, string, string) (string, error) {
	return "owner", nil
}

func (f fakeMembership) GetTenant(_ context.Context, id string) (*store.Tenant, error) {
	return &store.Tenant{ID: id, Status: f.status}, nil
}

// TestMemberRole_AnOrderedDeletionGivesNoRole: the member rows stay until the
// deletion is reported (issue #96: a leftover row must open nothing), and the
// owner has his role again where the deletion failed.
func TestMemberRole_AnOrderedDeletionGivesNoRole(t *testing.T) {
	for status, want := range map[string]string{
		"active": "owner", "deleted": "", "deletion_failed": "owner",
	} {
		got, err := memberRole(context.Background(), fakeMembership{status}, "id-a", "u-1")
		if err != nil || got != want {
			t.Errorf("status %s: role %q (%v), want %q", status, got, err, want)
		}
	}
}
