package handlers

import (
	"context"
	"errors"
	"testing"

	"github.com/openova-io/openova/core/services/tenant/store"
)

var errDatabase = errors.New("the database did not answer")

// ownerMemStore keeps Organizations and member rows in memory. Each fail*
// lets one write or read fail, as a lost database does.
type ownerMemStore struct {
	tenants map[string]store.Tenant
	roles   map[string]string // tenant id + "/" + user id

	failAddMember, failGetRole, failCreate, failDelete bool
	afterMember                                        func()
}

func newOwnerMemStore() *ownerMemStore {
	return &ownerMemStore{tenants: map[string]store.Tenant{}, roles: map[string]string{}}
}

func (s *ownerMemStore) AddMember(ctx context.Context, m *store.Member) error {
	if s.failAddMember || ctx.Err() != nil {
		return errDatabase
	}
	s.roles[m.TenantID+"/"+m.UserID] = m.Role
	if s.afterMember != nil {
		s.afterMember()
	}
	return nil
}

func (s *ownerMemStore) GetMemberRole(_ context.Context, tenantID, userID string) (string, error) {
	if s.failGetRole {
		return "", errDatabase
	}
	return s.roles[tenantID+"/"+userID], nil
}

func (s *ownerMemStore) CreateTenant(ctx context.Context, t *store.Tenant) error {
	if s.failCreate || ctx.Err() != nil {
		return errDatabase
	}
	s.tenants[t.ID] = *t
	return nil
}

func (s *ownerMemStore) DeleteTenant(ctx context.Context, id string) error {
	if s.failDelete || ctx.Err() != nil {
		return errDatabase
	}
	for key := range s.roles {
		if len(key) > len(id) && key[:len(id)+1] == id+"/" {
			delete(s.roles, key)
		}
	}
	delete(s.tenants, id)
	return nil
}

func (s *ownerMemStore) ReplaceUnpaidTenant(_ context.Context, t *store.Tenant, unpaid string) (bool, error) {
	held, ok := s.tenants[t.ID]
	if !ok || held.OwnerID != t.OwnerID || held.Status != unpaid {
		return false, nil
	}
	s.tenants[t.ID] = *t
	return true, nil
}

func newOrder(plan string) *store.Tenant {
	return &store.Tenant{Slug: "acme", OwnerID: "u-1", Status: statusPendingPayment, PlanID: plan}
}

func TestCreateOwnedStoresTheOrganizationWithItsOwner(t *testing.T) {
	s, order := newOwnerMemStore(), newOrder("small")
	if err := createOwned(context.Background(), s, order); err != nil {
		t.Fatal(err)
	}
	if order.ID == "" || len(s.tenants) != 1 || s.roles[order.ID+"/u-1"] != roleOwner {
		t.Fatalf("tenants = %v, roles = %v, want one Organization owned by u-1", s.tenants, s.roles)
	}
}

// An Organization without its owner row would hold the name and refuse every
// purchase, so a creation that could not write the row leaves none behind,
// also when the removal fails with it.
func TestCreateOwnedLeavesNoOrganizationWithoutItsOwner(t *testing.T) {
	for name, failDelete := range map[string]bool{"removal works": false, "removal fails too": true} {
		t.Run(name, func(t *testing.T) {
			s := newOwnerMemStore()
			s.failAddMember, s.failDelete = true, failDelete
			if err := createOwned(context.Background(), s, newOrder("small")); !errors.Is(err, errDatabase) {
				t.Fatalf("err = %v, want the failed write", err)
			}
			if len(s.tenants) != 0 {
				t.Fatalf("tenants = %v, want none", s.tenants)
			}
			// The database is back: the same order goes through.
			s.failAddMember = false
			if err := createOwned(context.Background(), s, newOrder("small")); err != nil {
				t.Fatalf("the next try: %v", err)
			}
		})
	}
}

// The caller hangs up between the two writes: the row is still removed.
func TestCreateOwnedRemovesTheRowOfAnOrganizationThatWasNotStored(t *testing.T) {
	ctx, hangUp := context.WithCancel(context.Background())
	s := newOwnerMemStore()
	s.afterMember = hangUp
	if err := createOwned(ctx, s, newOrder("small")); err == nil {
		t.Fatal("err = nil, want the failed write")
	}
	if len(s.tenants) != 0 || len(s.roles) != 0 {
		t.Fatalf("tenants = %v, roles = %v, want nothing left", s.tenants, s.roles)
	}
}

func TestTakeUpUnpaidOrder(t *testing.T) {
	for _, tc := range []struct {
		name     string
		role     string // of u-1, the creator, before the call
		status   string
		change   func(*ownerMemStore)
		wantWon  bool
		wantErr  bool
		wantRole string
	}{
		{name: "the owner", role: roleOwner, wantWon: true, wantRole: roleOwner},
		{name: "the creator whose owner row is missing", wantWon: true, wantRole: roleOwner},
		{name: "the missing row cannot be written", change: func(s *ownerMemStore) { s.failAddMember = true }, wantErr: true},
		{name: "the row cannot be read", role: roleOwner, change: func(s *ownerMemStore) { s.failGetRole = true }, wantErr: true, wantRole: roleOwner},
		{name: "the creator is no longer the owner", role: "member", wantRole: "member"},
		{name: "paid in the meantime", role: roleOwner, status: statusProvisioning, wantRole: roleOwner},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, held := newOwnerMemStore(), newOrder("small")
			held.ID = "t-1"
			if tc.status != "" {
				held.Status = tc.status
			}
			s.tenants["t-1"] = *held
			if tc.role != "" {
				s.roles["t-1/u-1"] = tc.role
			}
			if tc.change != nil {
				tc.change(s)
			}
			order := newOrder("large")
			order.ID = "t-1"
			won, err := takeUpUnpaidOrder(context.Background(), s, order)
			if won != tc.wantWon || (err != nil) != tc.wantErr {
				t.Fatalf("won = %v, err = %v, want won %v, an error %v", won, err, tc.wantWon, tc.wantErr)
			}
			if got := s.roles["t-1/u-1"]; got != tc.wantRole {
				t.Errorf("role = %q, want %q", got, tc.wantRole)
			}
			wantPlan := "small"
			if tc.wantWon {
				wantPlan = "large"
			}
			if got := s.tenants["t-1"].PlanID; got != wantPlan {
				t.Errorf("plan = %q, want %q", got, wantPlan)
			}
		})
	}
}

// A stranger who asks for the name of an unpaid order is refused before
// anything is written, whether or not its owner row exists, and the answer
// names neither the order nor its domain.
func TestAStrangerNeverTakesUpAnUnpaidOrder(t *testing.T) {
	holder := newOrder("small")
	holder.ID, holder.ParentDomain = "t-1", "one.example"
	offered := func(string) bool { return true }
	for _, domain := range []string{"one.example", "two.example"} {
		if got := takenSlugRefusal(holder, "u-2", domain, true, offered); got != slugTaken {
			t.Errorf("asked under %q: refusal = %q, want %q", domain, got, slugTaken)
		}
	}
}
