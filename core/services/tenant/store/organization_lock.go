package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
)

// The deployed document database answers a conditional change in two steps: it
// reads and filters the record, then writes the whole record back by its id.
// Two changes of one record in the same moment therefore both see their
// condition fulfilled, and the later write takes the earlier one away.
//
// So this process lets the changes of one Organization's records wait for each
// other. The lock is taken in the store itself, so that no caller can forget
// it. It is the cheap first net: it holds between the changes of ONE process.
// Between two processes (the short overlap while a Pod is replaced, a Pod whose
// node is cut off) the claim of a version holds: organization_change.go.

// organizationLocks holds one lock per Organization, for as long as somebody
// holds it or waits for it.
type organizationLocks struct {
	mu sync.Mutex
	m  map[string]*organizationLock
}

type organizationLock struct {
	held  chan struct{} // holds one element while the lock is held
	users int           // the holder and everybody who waits; guarded by organizationLocks.mu
}

// acquire waits until nobody else holds the lock of the Organization id, or
// until ctx ends. waited: somebody else held it at first. The caller releases it
// exactly once.
func (l *organizationLocks) acquire(ctx context.Context, id string) (release func(), waited bool, err error) {
	l.mu.Lock()
	if l.m == nil {
		l.m = make(map[string]*organizationLock)
	}
	lock, ok := l.m[id]
	if !ok {
		lock = &organizationLock{held: make(chan struct{}, 1)}
		l.m[id] = lock
	}
	waited = lock.users > 0
	lock.users++
	l.mu.Unlock()

	select {
	case lock.held <- struct{}{}:
		return func() {
			<-lock.held
			l.leave(id, lock)
		}, waited, nil
	case <-ctx.Done():
		l.leave(id, lock)
		return nil, waited, fmt.Errorf("store: waiting for another change of organization %s: %w", id, ctx.Err())
	}
}

func (l *organizationLocks) leave(id string, lock *organizationLock) {
	l.mu.Lock()
	defer l.mu.Unlock()
	lock.users--
	if lock.users == 0 {
		delete(l.m, id)
	}
}

// errNotHeld is a mistake in this service's own code: a change through a
// LockedOrganization that is released, or that is another Organization's.
var errNotHeld = errors.New("store: a change of an organization whose lock is not held")

// LockedOrganization is the one way to change an Organization's records. Its
// methods take no lock: whoever has the value holds it. The methods of Store
// with the same names take the lock for that one change.
type LockedOrganization struct {
	store   *Store
	id      string
	release func()
	waited  bool // another change of this process held the lock at first
}

// LockOrganization waits for the lock of the Organization id, for a change that
// first reads the record and then decides what to write. The caller defers
// Release and, until then, changes the records of this Organization only
// through the value it got: a method of Store would wait for its own caller.
// Reads take no lock.
func (s *Store) LockOrganization(ctx context.Context, id string) (*LockedOrganization, error) {
	release, waited, err := s.locks.acquire(ctx, id)
	if err != nil {
		return nil, err
	}
	return &LockedOrganization{store: s, id: id, release: release, waited: waited}, nil
}

// LockTeam waits for the lock of the Organization's team: a change of a team
// spans the member rows and the Organization's record in Git. It has a key of
// its own, because the commit may take a while and nobody else's change of the
// Organization waits for it. The caller releases it exactly once, and may take
// the lock of the Organization while it holds this one, never the other way.
func (s *Store) LockTeam(ctx context.Context, id string) (release func(), err error) {
	release, _, err = s.locks.acquire(ctx, "team/"+id)
	return release, err
}

// Release lets the next change of this Organization in. A second call does
// nothing.
func (o *LockedOrganization) Release() {
	if o.release != nil {
		o.release()
		o.release = nil
	}
}

// holds refuses a change of any other Organization than the held one.
func (o *LockedOrganization) holds(id string) error {
	if o.release == nil || o.id != id {
		return fmt.Errorf("%w: %q", errNotHeld, id)
	}
	return nil
}

// GetMemberRole is Store.GetMemberRole, a read.
func (o *LockedOrganization) GetMemberRole(ctx context.Context, tenantID, userID string) (string, error) {
	return o.store.GetMemberRole(ctx, tenantID, userID)
}
