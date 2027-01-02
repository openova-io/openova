package store

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func TestOrganizationLockLetsOneChangeInAtATime(t *testing.T) {
	s := &Store{}
	var wg sync.WaitGroup
	inside := 0 // unguarded on purpose: the race detector is the second judge
	for range 50 {
		wg.Go(func() {
			o, err := s.LockOrganization(context.Background(), "a")
			if err != nil {
				t.Error(err)
				return
			}
			defer o.Release()
			if inside++; inside != 1 {
				t.Errorf("%d changes of one Organization at once", inside)
			}
			inside--
		})
	}
	wg.Wait()
	if n := len(s.locks.m); n != 0 {
		t.Errorf("%d locks are kept after the last change; want 0", n)
	}
}

func TestOrganizationLockKeepsNobodyElseWaiting(t *testing.T) {
	s := &Store{}
	a, err := s.LockOrganization(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}
	defer a.Release()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	b, err := s.LockOrganization(ctx, "b")
	if err != nil {
		t.Fatalf("another Organization waits: %v", err)
	}
	b.Release()
}

// A change of a team may wait for a commit. Another change of the same team
// waits for it, a change of the Organization itself does not.
func TestTeamLockHoldsTheTeamAlone(t *testing.T) {
	s := &Store{}
	release, err := s.LockTeam(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	o, err := s.LockOrganization(ctx, "a")
	if err != nil {
		t.Fatalf("a change of the Organization waits for its team: %v", err)
	}
	o.Release()
	gone, leave := context.WithCancel(context.Background())
	leave()
	if _, err := s.LockTeam(gone, "a"); !errors.Is(err, context.Canceled) {
		t.Errorf("a second change of the team: %v, want the end of its wait", err)
	}
	release()
	if release, err = s.LockTeam(ctx, "a"); err != nil {
		t.Fatalf("the team stays locked after its change: %v", err)
	}
	release()
	if n := len(s.locks.m); n != 0 {
		t.Errorf("%d locks are kept after the last change; want 0", n)
	}
}

// A caller who has gone does not wait on, and does not keep the lock.
func TestOrganizationLockEndsTheWaitWithTheCaller(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &Store{}
		first, err := s.LockOrganization(context.Background(), "a")
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		answer := make(chan error)
		go func() {
			_, err := s.LaunchTenant(ctx, "a", "x", "y", "", Commerce{})
			answer <- err
		}()
		synctest.Wait() // it waits for the first change
		cancel()
		if err := <-answer; !errors.Is(err, context.Canceled) {
			t.Fatalf("the caller has gone and got %v", err)
		}
		first.Release()
		next, err := s.LockOrganization(context.Background(), "a")
		if err != nil {
			t.Fatal(err)
		}
		next.Release()
		if n := len(s.locks.m); n != 0 {
			t.Errorf("%d locks are kept; want 0", n)
		}
	})
}

// Whoever waited for the lock and then has no time left to read the record is
// told that another change ran, and nobody else is.
func TestAChangeThatWaitedForTheLockSaysSo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, err := mongo.Connect(options.Client().ApplyURI("mongodb://127.0.0.1:1"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = client.Disconnect(context.Background()) }()
		s := New(client, "none")
		gone, cancel := context.WithCancel(context.Background())
		cancel()
		change := func(o *LockedOrganization) error {
			defer o.Release()
			_, err := o.EndLaunch(gone, "a", "x", "", "y", "")
			return err
		}
		first, err := s.LockOrganization(context.Background(), "a")
		if err != nil {
			t.Fatal(err)
		}
		answer := make(chan error)
		go func() {
			o, err := s.LockOrganization(context.Background(), "a")
			if err == nil {
				err = change(o)
			}
			answer <- err
		}()
		synctest.Wait() // it waits for the first change
		if err := change(first); err == nil || errors.Is(err, ErrAnotherChange) {
			t.Errorf("the first change waited for nobody and got %v", err)
		}
		if err := <-answer; !errors.Is(err, ErrAnotherChange) {
			t.Errorf("the second change waited for the first and got %v", err)
		}
	})
}

// The held value changes its own Organization only, and only until Release.
func TestLockedOrganizationRefusesWhatItDoesNotHold(t *testing.T) {
	s := &Store{}
	o, err := s.LockOrganization(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.EndLaunch(context.Background(), "b", "x", "", "y", ""); !errors.Is(err, errNotHeld) {
		t.Errorf("a change of another Organization got %v", err)
	}
	o.Release()
	o.Release()
	if _, err := o.EndLaunch(context.Background(), "a", "x", "", "y", ""); !errors.Is(err, errNotHeld) {
		t.Errorf("a change after the release got %v", err)
	}
}
