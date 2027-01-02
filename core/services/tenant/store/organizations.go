package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"
)

// Organizations is the one place where an Organization's records change. The
// handlers and the event consumers say WHAT changes; how it is stored, how two
// changes of one Organization exclude each other and when the events of a
// change go out stands here. The store below can therefore be replaced in one
// place (docs/adr/0049, step 3).
//
// Its order is that of one database transaction: hold the Organization, read
// it, decide on it, write it, hand over its events. On the present store the
// last two are two steps, not one:
//
//   - the events go out only after the write, for the record as it was written,
//     and before the next change of the same Organization in this process;
//   - when the process dies between the two, the change stands and its events
//     are missing. Only a launch notes on the record that it still has to be
//     announced (launches.go); every other change is asked for again;
//   - an event can arrive twice, so its receivers know it by its key.
//
// On a store with transactions (Tables) the hand-over writes the events beside
// the record, and no caller changes for it. A call to another service that
// belongs to a change goes through AfterWrite: no transaction waits for it.
type Organizations interface {
	// Change changes the record of the Organization id and returns it as it
	// was written. ErrTenantNotFound: there is no record.
	//
	// Any other error than a refusal of Edit, ErrTenantNotFound,
	// ErrStillChanging and ErrNotAnnounced says "unknown", never "not written".
	Change(ctx context.Context, id string, c Change) (*Tenant, error)
	// CreateOwned stores a new Organization with the member row of its owner. It
	// sends no event: an Organization starts with its launch (launches.go).
	CreateOwned(ctx context.Context, t *Tenant) error
	// TakeUp puts the order t in the place of its owner's own unpaid one, which
	// has the status unpaid. false: the order was paid in the meantime, or the
	// caller has another role there by now. It waits a limited time for another
	// change of the order (takeUpLimit). ErrStillChanging: nothing was written.
	TakeUp(ctx context.Context, t *Tenant, unpaid string) (bool, error)
	// EndOrder removes the order id that was never launched, with its members,
	// while it has the status is and was not changed after unchangedSince.
	// false: it was paid or placed again, and nothing was removed.
	EndOrder(ctx context.Context, id, is string, unchangedSince time.Time) (bool, error)
	// Remove removes the record of a deleted Organization with its members.
	// false: the Organization is not deleted any more, and nothing was removed.
	Remove(ctx context.Context, id string) (bool, error)
	// FailDeletion says on the record of a deleted Organization that its
	// deletion failed, with the sentence for its owner. false: the Organization
	// is not deleted, and nothing was written.
	FailDeletion(ctx context.Context, id, sentence string) (bool, error)
	// CorrectOwner puts address in the place of the owner's address on the
	// unfinished order t, as it was read, and sends a launched order again with
	// the purchase c. nil:
	// the order has changed since, and nothing was written. ErrNotAnnounced: it
	// could not be sent, and has its former address again.
	CorrectOwner(ctx context.Context, t *Tenant, address string, c Commerce, is LaunchStatuses, send Announce) (*Tenant, error)

	// ApplyAppReady, ApplyAppRemoved and ApplyAppFailed write down what an event
	// of the time at says about an application. false: an event of the same or a
	// later time was applied already, or there is no record; nothing was written.
	// tell are the results to note in the same write (Tenant.AppResults).
	ApplyAppReady(ctx context.Context, tenantID, appID string, at time.Time, tell ...AppResult) (bool, error)
	ApplyAppRemoved(ctx context.Context, tenantID, appID string, at time.Time, tell ...AppResult) (bool, error)
	ApplyAppFailed(ctx context.Context, tenantID, appID string, at time.Time, tell ...AppResult) (bool, error)

	// Launches is what a launch reads and writes; launches.go changes it.
	Launches() LaunchRecords
	// Events is where the events of a change go. A launch sends its event
	// through it, outside a hand-over, because it may have to send it again
	// (launches.go).
	Events() Events

	// AddMember writes a member row. ErrTenantNotFound: the Organization is gone,
	// and nothing was written; a row without one would be found by nobody who
	// ends Organizations.
	AddMember(ctx context.Context, m *Member) error
	// LockTeam holds the team of an Organization for a change that spans the
	// member rows and the Organization's record in Git: nobody else changes the
	// team until release, which is called exactly once. It waits for a running
	// change of the Organization first, but holds none up afterwards.
	LockTeam(ctx context.Context, tenantID string) (release func(), err error)
	// SetMemberRole gives a member row its role and its address.
	SetMemberRole(ctx context.Context, tenantID, memberID, email, role string) error
	// RemoveMemberByID removes a member row; one that is gone is no error. Who
	// may be removed is decided by the caller, who holds the team.
	RemoveMemberByID(ctx context.Context, tenantID, memberID string) error
	// BindInvitation gives an invitation to the person who signed in with its
	// address. One that is bound stays with its person, and one that was
	// withdrawn is not written again. A person who is in the Organization
	// already keeps that row and takes no second one.
	BindInvitation(ctx context.Context, tenantID, memberID, userID string) error
	// DeleteMembersByTenant removes every member row of an Organization that is
	// deleted or gone and says how many there were. applied is false when the
	// Organization stands; its members stay then.
	DeleteMembersByTenant(ctx context.Context, tenantID string) (n int64, applied bool, err error)

	// The reads. They take no lock. A record that does not exist is nil, the
	// role of somebody who is no member is "".

	GetTenant(ctx context.Context, id string) (*Tenant, error)
	// TenantsBySlug returns every record that has the name slug; an empty list
	// says that the name is free. The oldest is the first.
	TenantsBySlug(ctx context.Context, slug string) ([]Tenant, error)
	ListTenantsByOwner(ctx context.Context, ownerID string) ([]Tenant, error)
	ListOwnedOrganizations(ctx context.Context, ownerID string) ([]Tenant, error)
	ListAllTenants(ctx context.Context, offset, limit int) ([]Tenant, int64, error)
	SearchTenants(ctx context.Context, query string) ([]Tenant, error)
	// ListMembers returns every row of an Organization, the oldest first.
	ListMembers(ctx context.Context, tenantID string) ([]Member, error)
	GetMemberRole(ctx context.Context, tenantID, userID string) (string, error)
	// InvitationsOf returns the member rows written for an address whose person
	// has not signed in yet, in every Organization, the newest first: where one
	// Organization has several, the person gets the role of the first.
	InvitationsOf(ctx context.Context, email string) ([]Member, error)
	// MembershipsAndInvitations returns, in every Organization, the member rows
	// of the person userID and every row whose person has not signed in yet.
	MembershipsAndInvitations(ctx context.Context, userID string) ([]Member, error)
}

// documents is Organizations on the document store.
type documents struct {
	store *Store
	out   Events
}

// Organizations puts the seam in front of the store. The events of its changes
// go to out, which is nil for a caller whose changes have none.
func (s *Store) Organizations(out Events) Organizations {
	return &documents{store: s, out: knownEvents{out}}
}

func (o *documents) Events() Events { return o.out }

var (
	// ErrStillChanging says that the caller's time ended while he waited for
	// another change of the Organization. Nothing was written.
	ErrStillChanging = errors.New("store: another change of the organization is still running")

	// ErrNotAnnounced says that the change was written, its events were not
	// taken, and the change was taken back.
	ErrNotAnnounced = errors.New("store: the change was not announced")
)

// Change is one change of an Organization's record.
type Change struct {
	// Edit decides on the record as it is at the moment of the write and
	// changes it. It refuses with an error, which comes back as it is; nothing
	// is written then. It may run more than once, so it changes nothing but
	// its argument and what it reports to its caller, and it calls no other
	// service.
	Edit func(*Tenant) error

	// Announce hands the events of the change to out, for the record as it was
	// written. nil: the change has no events.
	Announce func(ctx context.Context, out Events, written *Tenant) error

	// TakeBack undoes the change when its events were not taken, also when the
	// hand-over broke off in a panic; Change then returns ErrNotAnnounced. nil:
	// the change stands without its events, and the failure is logged. A store
	// with transactions has nothing to undo: without its events the change is
	// not written, and Change returns ErrNotAnnounced either way.
	TakeBack func(*Tenant)

	// Taken notes on the record that the events were taken, before the next
	// change of the Organization. nil: there is nothing to note.
	Taken func(*Tenant)
}

func (o *documents) Change(ctx context.Context, id string, c Change) (*Tenant, error) {
	org, err := o.hold(ctx, id)
	if err != nil {
		return nil, err
	}
	defer org.Release()

	written, err := org.UpdateTenant(ctx, id, c.Edit)
	if err != nil {
		return nil, err
	}
	return handOver(ctx, o.out, c, written, func(ctx context.Context, edit func(*Tenant)) error {
		_, err := org.UpdateTenant(ctx, id, func(t *Tenant) error {
			edit(t)
			return nil
		})
		return err
	})
}

// handOver gives the events of a written change to out and lets write put on
// the record what became of them. Neither ends with the caller; each has a
// limit of its own.
func handOver(ctx context.Context, out Events, c Change, written *Tenant,
	write func(ctx context.Context, edit func(*Tenant)) error) (*Tenant, error) {
	if c.Announce == nil {
		return written, nil
	}
	follow := func(edit func(*Tenant), failed string) {
		if edit == nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), HandOverLimit)
		defer cancel()
		if err := write(ctx, edit); err != nil {
			slog.Error(failed, "tenant_id", written.ID, "error", err)
		}
	}
	const notUndone = "the change did not go out and is not taken back"
	brokeOff := true
	defer func() {
		if brokeOff {
			follow(c.TakeBack, notUndone)
		}
	}()
	sendCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), HandOverLimit)
	defer cancel()
	notTaken := c.Announce(sendCtx, out, written)
	brokeOff = false
	if notTaken == nil {
		follow(c.Taken, "the change went out and the record does not say so")
		return written, nil
	}
	if c.TakeBack == nil {
		slog.Error("the change stands and its events did not go out", "tenant_id", written.ID, "error", notTaken)
		return written, nil
	}
	follow(c.TakeBack, notUndone)
	return nil, fmt.Errorf("%w: %w", ErrNotAnnounced, notTaken)
}

func (o *documents) CreateOwned(ctx context.Context, t *Tenant) error {
	return CreateOwned(ctx, o.store, t)
}

func (o *documents) TakeUp(ctx context.Context, t *Tenant, unpaid string) (bool, error) {
	wait, cancel := context.WithTimeout(ctx, takeUpLimit)
	defer cancel()
	org, err := o.hold(wait, t.ID)
	if err != nil {
		return false, err
	}
	defer org.Release()
	return TakeUpUnpaid(ctx, org, t, unpaid)
}

func (o *documents) EndOrder(ctx context.Context, id, is string, unchangedSince time.Time) (bool, error) {
	return o.store.EndOrder(ctx, id, is, unchangedSince)
}

func (o *documents) Remove(ctx context.Context, id string) (bool, error) {
	return o.store.DeleteTenant(ctx, id)
}

func (o *documents) FailDeletion(ctx context.Context, id, sentence string) (bool, error) {
	return o.store.FailDeletion(ctx, id, sentence)
}

func (o *documents) CorrectOwner(ctx context.Context, t *Tenant, address string, c Commerce, is LaunchStatuses, send Announce) (*Tenant, error) {
	return CorrectOwner(ctx, o.store, t, address, c, is, send)
}

func (o *documents) ApplyAppReady(ctx context.Context, tenantID, appID string, at time.Time, tell ...AppResult) (bool, error) {
	return o.store.ApplyAppReady(ctx, tenantID, appID, at, tell...)
}

func (o *documents) ApplyAppRemoved(ctx context.Context, tenantID, appID string, at time.Time, tell ...AppResult) (bool, error) {
	return o.store.ApplyAppRemoved(ctx, tenantID, appID, at, tell...)
}

func (o *documents) ApplyAppFailed(ctx context.Context, tenantID, appID string, at time.Time, tell ...AppResult) (bool, error) {
	return o.store.ApplyAppFailed(ctx, tenantID, appID, at, tell...)
}

func (o *documents) AddMember(ctx context.Context, m *Member) error {
	org, err := o.hold(ctx, m.TenantID)
	if err != nil {
		return err
	}
	defer org.Release()
	switch t, err := o.store.GetTenant(ctx, m.TenantID); {
	case err != nil:
		return err
	case t == nil:
		return fmt.Errorf("store: add member: %w: %s", ErrTenantNotFound, m.TenantID)
	}
	return org.AddMember(ctx, m)
}

func (o *documents) LockTeam(ctx context.Context, tenantID string) (func(), error) {
	release, err := o.store.LockTeam(ctx, tenantID)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrStillChanging, err)
	}
	org, err := o.hold(ctx, tenantID)
	if err != nil {
		release()
		return nil, err
	}
	org.Release()
	return release, nil
}

func (o *documents) SetMemberRole(ctx context.Context, tenantID, memberID, email, role string) error {
	return o.store.SetMemberRole(ctx, tenantID, memberID, email, role)
}

func (o *documents) RemoveMemberByID(ctx context.Context, tenantID, memberID string) error {
	return o.store.RemoveMemberByID(ctx, tenantID, memberID)
}

func (o *documents) BindInvitation(ctx context.Context, tenantID, memberID, userID string) error {
	return o.store.BindInvitation(ctx, tenantID, memberID, userID)
}

func (o *documents) DeleteMembersByTenant(ctx context.Context, tenantID string) (int64, bool, error) {
	return o.store.DeleteMembersByTenant(ctx, tenantID)
}

func (o *documents) Launches() LaunchRecords { return o.store }

// Together is LaunchWrites.Together. The documents have no transaction: the
// record says that an announcement is due (launch_announcement.go).
func (s *Store) Together(ctx context.Context, steps func(ctx context.Context) error) error {
	return steps(ctx)
}

func (o *documents) hold(ctx context.Context, id string) (*LockedOrganization, error) {
	org, err := o.store.LockOrganization(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrStillChanging, err)
	}
	return org, nil
}

// The reads. They take no lock.

func (o *documents) GetTenant(ctx context.Context, id string) (*Tenant, error) {
	return o.store.GetTenant(ctx, id)
}

func (o *documents) TenantsBySlug(ctx context.Context, slug string) ([]Tenant, error) {
	return o.store.TenantsBySlug(ctx, slug)
}

func (o *documents) ListTenantsByOwner(ctx context.Context, ownerID string) ([]Tenant, error) {
	return o.store.ListTenantsByOwner(ctx, ownerID)
}

func (o *documents) ListOwnedOrganizations(ctx context.Context, ownerID string) ([]Tenant, error) {
	return o.store.ListOwnedOrganizations(ctx, ownerID)
}

func (o *documents) ListAllTenants(ctx context.Context, offset, limit int) ([]Tenant, int64, error) {
	return o.store.ListAllTenants(ctx, offset, limit)
}

func (o *documents) SearchTenants(ctx context.Context, query string) ([]Tenant, error) {
	return o.store.SearchTenants(ctx, query)
}

func (o *documents) ListMembers(ctx context.Context, tenantID string) ([]Member, error) {
	return o.store.ListMembers(ctx, tenantID)
}

func (o *documents) GetMemberRole(ctx context.Context, tenantID, userID string) (string, error) {
	return o.store.GetMemberRole(ctx, tenantID, userID)
}

func (o *documents) InvitationsOf(ctx context.Context, email string) ([]Member, error) {
	return o.store.InvitationsOf(ctx, email)
}

func (o *documents) MembershipsAndInvitations(ctx context.Context, userID string) ([]Member, error) {
	return o.store.MembershipsAndInvitations(ctx, userID)
}
