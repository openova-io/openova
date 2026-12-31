package store

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestDomainLockLetsOneChangeInAtATime(t *testing.T) {
	var locks domainLocks
	var wg sync.WaitGroup
	changes := 0 // not atomic on purpose: the race detector sees a missing lock
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release, err := locks.acquire(context.Background(), "one")
			if err != nil {
				t.Error(err)
				return
			}
			defer release()
			before := changes
			time.Sleep(time.Millisecond)
			changes = before + 1
		}()
	}
	wg.Wait()
	if changes != 50 {
		t.Errorf("%d of 50 changes are left", changes)
	}
	if len(locks.m) != 0 {
		t.Errorf("%d locks are kept although nobody uses them", len(locks.m))
	}
}

func TestDomainLockWaitsOnlyForTheSameDomainAndOnlyAsLongAsItsCaller(t *testing.T) {
	var locks domainLocks
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	release, err := locks.acquire(ctx, "one")
	if err != nil {
		t.Fatal(err)
	}

	other, err := locks.acquire(ctx, "two")
	if err != nil {
		t.Fatalf("another domain has to wait: %v", err)
	}
	other()

	gone, leave := context.WithCancel(ctx)
	leave()
	if _, err := locks.acquire(gone, "one"); !errors.Is(err, context.Canceled) {
		t.Errorf("a caller that is gone still waits or gets in: %v", err)
	}

	release()
	again, err := locks.acquire(ctx, "one")
	if err != nil {
		t.Fatalf("the lock is not free after its release: %v", err)
	}
	again()
	if len(locks.m) != 0 {
		t.Errorf("%d locks are kept although nobody uses them", len(locks.m))
	}
}
