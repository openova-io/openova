package handlers

// restored_owner_test.go — an Organization that was deleted and set back to a
// status that is not deleted has its owner as a member again, so it stands in
// his list and the storefront does not take it for gone (BSS-630).

import (
	"context"
	"net/http"
	"testing"

	"github.com/openova-io/openova/core/services/tenant/store"
)

func (s *oneTenantStore) ListMembers(_ context.Context, tenantID string) ([]store.Member, error) {
	var out []store.Member
	for _, m := range s.members {
		if m.TenantID == tenantID {
			out = append(out, m)
		}
	}
	return out, nil
}

func (s *oneTenantStore) AddMember(_ context.Context, m *store.Member) error {
	s.members = append(s.members, *m)
	return nil
}

func deletedOrganization() *oneTenantStore {
	return &oneTenantStore{t: store.Tenant{ID: "t-1", Status: statusDeleted, OwnerID: "ann", OwnerEmail: "ann@example.com"}}
}

func TestSetStatus_ARestoredOrganizationHasItsOwnerAgain(t *testing.T) {
	s := deletedOrganization()
	for range 2 { // a repeated request adds no second owner
		if code := setTo(&Handler{}, s, "active"); code != http.StatusOK || s.t.Status != "active" {
			t.Fatalf("restore: %d, status %q, want 200 and active", code, s.t.Status)
		}
	}
	if len(s.members) != 1 || s.members[0].UserID != "ann" || s.members[0].Role != "owner" || s.members[0].TenantID != "t-1" {
		t.Errorf("members %+v, want the owner ann once", s.members)
	}
}

func TestSetStatus_MembersThatStayAreNotJoinedByASecondOwner(t *testing.T) {
	s := deletedOrganization()
	s.members = []store.Member{{TenantID: "t-1", UserID: "bob", Role: "admin"}}
	if code := setTo(&Handler{}, s, "suspended"); code != http.StatusOK {
		t.Fatalf("suspend: %d, want 200", code)
	}
	if len(s.members) != 1 || s.members[0].UserID != "bob" {
		t.Errorf("members %+v, want bob alone", s.members)
	}
}

func TestSetStatus_DeletedGivesNobodyAccess(t *testing.T) {
	s := deletedOrganization()
	s.t.Status = "active"
	if code := setTo(&Handler{Producer: &recordingProducer{}}, s, statusDeleted); code != http.StatusOK || s.t.Status != statusDeleted {
		t.Fatalf("delete: %d, status %q, want 200 and deleted", code, s.t.Status)
	}
	if len(s.members) != 0 {
		t.Errorf("members %+v, want none", s.members)
	}
}
