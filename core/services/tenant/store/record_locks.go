package store

import "sync"

// recordLocks lets one writer at a time at one Tenant record.
//
// The database version the platform deploys (FerretDB 1.24) evaluates an
// update's filter and writes the result in two separate steps: of two updates
// of one record at the same moment both can match, and the later write wins. A
// comparison in a filter is therefore no protection against a concurrent
// writer. Every event subject has a consumer of its own, so an older and a
// newer event do meet, in one process.
//
// Every Store method that changes a Tenant record, or that compares it before
// deleting, holds the record's lock for the whole of it. No such method calls
// another one. The lock holds within this process, and the chart runs the
// service with one replica; it says nothing about a second process, such as the
// old and the new Pod during a rollout.
type recordLocks struct {
	mu sync.Mutex
	m  map[string]*recordLock
}

type recordLock struct {
	mu    sync.Mutex
	users int
}

// acquire waits for the record's lock and returns the function that releases
// it. An entry goes with its last user, so the map does not grow.
func (l *recordLocks) acquire(id string) func() {
	l.mu.Lock()
	if l.m == nil {
		l.m = map[string]*recordLock{}
	}
	e := l.m[id]
	if e == nil {
		e = &recordLock{}
		l.m[id] = e
	}
	e.users++
	l.mu.Unlock()

	e.mu.Lock()
	return func() {
		e.mu.Unlock()
		l.mu.Lock()
		defer l.mu.Unlock()
		if e.users--; e.users == 0 {
			delete(l.m, id)
		}
	}
}
