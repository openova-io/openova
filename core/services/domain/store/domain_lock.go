package store

import (
	"context"
	"fmt"
	"sync"
)

// The deployed document database answers a conditional change in two steps: it
// reads and filters the record, then writes the whole record back by its id.
// Two changes of one record in the same moment therefore both see their
// condition fulfilled, and the later write takes the earlier one away.
//
// So this process lets the changes of one domain wait for each other. The lock
// is taken in the store itself, so that no caller can forget it. It holds
// between the changes of ONE process, which is all of them while this service
// is the only writer of its records and runs as one Pod. The chart declares one
// replica and a roll that adds no second Pod, and
// products/catalyst/chart/tests/domain-one-writer.sh keeps it. In such a roll the
// new process can start while the old one still ends; it ends at once on the
// signal, so the two share a moment only when the signal reaches it late.

// domainLocks holds one lock per domain, for as long as somebody holds it or
// waits for it. The zero value is ready.
type domainLocks struct {
	mu sync.Mutex
	m  map[string]*domainLock
}

type domainLock struct {
	held  chan struct{} // holds one element while the lock is held
	users int           // the holder and everybody who waits; guarded by domainLocks.mu
}

// acquire waits until nobody else holds the lock of the domain id, or until
// ctx ends. The caller releases it exactly once.
func (l *domainLocks) acquire(ctx context.Context, id string) (release func(), err error) {
	l.mu.Lock()
	if l.m == nil {
		l.m = make(map[string]*domainLock)
	}
	lock, ok := l.m[id]
	if !ok {
		lock = &domainLock{held: make(chan struct{}, 1)}
		l.m[id] = lock
	}
	lock.users++
	l.mu.Unlock()

	select {
	case lock.held <- struct{}{}:
		return func() {
			<-lock.held
			l.leave(id, lock)
		}, nil
	case <-ctx.Done():
		l.leave(id, lock)
		return nil, fmt.Errorf("store: waiting for another change of domain %s: %w", id, ctx.Err())
	}
}

func (l *domainLocks) leave(id string, lock *domainLock) {
	l.mu.Lock()
	defer l.mu.Unlock()
	lock.users--
	if lock.users == 0 {
		delete(l.m, id)
	}
}
