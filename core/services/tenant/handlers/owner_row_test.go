package handlers

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/tenant/store"
)

var errDatabase = errors.New("the database did not answer")

// ownerMemStore keeps Organizations and member rows in memory. Each fail*
// lets one write or read fail, as a lost database does.
type ownerMemStore struct {
	tenants map[string]store.Tenant
	roles   map[string]string // tenant id + "/" + user id

	failAddMember, failGetRole, failCreate bool
}

func newOwnerMemStore() *ownerMemStore {
	return &ownerMemStore{tenants: map[string]store.Tenant{}, roles: map[string]string{}}
}

func (s *ownerMemStore) AddMember(ctx context.Context, m *store.Member) error {
	if s.failAddMember || ctx.Err() != nil {
		return errDatabase
	}
	s.roles[m.TenantID+"/"+m.UserID] = m.Role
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
// purchase, so a creation that could not write the row stores none.
func TestCreateOwnedStoresNoOrganizationWhenTheOwnerRowFails(t *testing.T) {
	s := newOwnerMemStore()
	s.failAddMember = true
	if err := createOwned(context.Background(), s, newOrder("small")); !errors.Is(err, errDatabase) {
		t.Fatalf("err = %v, want the failed write", err)
	}
	if len(s.tenants) != 0 {
		t.Fatalf("tenants = %v, want none", s.tenants)
	}
}

// lostAnswerStore stores the Organization and loses the answer. Its
// DeleteTenant works like the real one, member rows first: it stops half way,
// or, with lateInsert, the insert lands only after it.
type lostAnswerStore struct {
	*ownerMemStore
	lateInsert bool
	pending    *store.Tenant
}

func (s *lostAnswerStore) CreateTenant(_ context.Context, t *store.Tenant) error {
	stored := *t
	s.pending = &stored
	if !s.lateInsert {
		s.land()
	}
	return errDatabase
}

func (s *lostAnswerStore) land() {
	if s.pending != nil {
		s.tenants[s.pending.ID] = *s.pending
		s.pending = nil
	}
}

func (s *lostAnswerStore) DeleteTenant(_ context.Context, id string) error {
	for key := range s.roles {
		if strings.HasPrefix(key, id+"/") {
			delete(s.roles, key)
		}
	}
	if !s.lateInsert {
		return errDatabase
	}
	delete(s.tenants, id)
	return nil
}

// The insert lands and its answer is lost: the Organization keeps its owner,
// and the same order of the same creator goes through.
func TestCreateOwnedKeepsTheOwnerWhenTheAnswerIsLost(t *testing.T) {
	for name, lateInsert := range map[string]bool{"the insert has landed": false, "the insert lands late": true} {
		t.Run(name, func(t *testing.T) {
			s, order := &lostAnswerStore{ownerMemStore: newOwnerMemStore(), lateInsert: lateInsert}, newOrder("small")
			if err := createOwned(context.Background(), s, order); !errors.Is(err, errDatabase) {
				t.Fatalf("err = %v, want the lost answer", err)
			}
			s.land()
			if len(s.tenants) != 1 || s.roles[order.ID+"/u-1"] != roleOwner {
				t.Fatalf("tenants = %v, roles = %v, want the Organization with its owner", s.tenants, s.roles)
			}
			again := newOrder("large")
			again.ID = order.ID
			won, err := takeUpUnpaidOrder(context.Background(), s, again)
			if !won || err != nil {
				t.Fatalf("the next try: won = %v, err = %v", won, err)
			}
			if s.tenants[order.ID].PlanID != "large" || s.roles[order.ID+"/u-1"] != roleOwner {
				t.Fatalf("tenants = %v, roles = %v, want the new order with its owner", s.tenants, s.roles)
			}
		})
	}
}

// A row whose Organization was never stored opens nothing: the next order of
// that name has another id, and its owner is alone in it.
func TestCreateOwnedLeftoverRowOpensNothing(t *testing.T) {
	ctx, s, first := context.Background(), newOwnerMemStore(), newOrder("small")
	s.failCreate = true
	if err := createOwned(ctx, s, first); !errors.Is(err, errDatabase) {
		t.Fatalf("err = %v, want the failed write", err)
	}
	s.failCreate = false
	later := newOrder("small")
	later.OwnerID = "u-2"
	if err := createOwned(ctx, s, later); err != nil {
		t.Fatal(err)
	}
	if later.ID == first.ID || s.roles[later.ID+"/u-1"] != "" || s.roles[later.ID+"/u-2"] != roleOwner {
		t.Fatalf("roles = %v, want u-2 alone in %s", s.roles, later.ID)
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

// changingStore is a store in which another change of the order does not end.
type changingStore struct{ *ownerMemStore }

func (changingStore) ReplaceUnpaidTenant(ctx context.Context, _ *store.Tenant, _ string) (bool, error) {
	<-ctx.Done()
	return false, ctx.Err()
}

// The customer who changes his order while another change of it runs is told so
// while he still waits, not after his own request has ended.
func TestTakeUpUnpaidOrderEndsItsWait(t *testing.T) {
	s, order := changingStore{newOwnerMemStore()}, newOrder("small")
	order.ID = "t-1"
	s.roles["t-1/u-1"] = roleOwner
	begun := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 3*userWait)
	defer cancel()
	won, err := takeUpUnpaidOrder(ctx, s, order)
	if won || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("won %v, err %v, want the end of the wait", won, err)
	}
	if took := time.Since(begun); took > 2*userWait {
		t.Fatalf("he waited %s", took)
	}
}
