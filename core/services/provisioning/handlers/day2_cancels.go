package handlers

import (
	"context"
	"sync"
)

// day2CancelRegistry tracks in-flight day-2 job wait contexts keyed by
// tenant slug + job ID so handleTenantDeleted can preempt them.
//
// Why: before issue #99 the provisioning consumer blocked serially on a
// 10-minute pod-ready wait per day-2 install. When tenant.deleted arrived
// behind a never-ready install, the teardown stalled for 10 min — the
// "leaked tenant" class of bug. With day-2 waits now async, we still want
// an in-flight wait for a doomed tenant to stop immediately rather than
// poll a terminating namespace for the full timeout.
//
// Each wait keeps the id of the record it runs for: a slug names an
// Organization, the id says whose work it is.
//
// Zero value is usable (sync.Map-ish). Registration creates the tenant map
// lazily; CancelAllFor and Unregister are safe on missing entries.
type day2CancelRegistry struct {
	mu       sync.Mutex
	byTenant map[string]map[string]day2Wait
}

// day2Wait is one registered wait: the id of its tenant record and its cancel.
type day2Wait struct {
	tenantID string
	cancel   context.CancelFunc
}

// Register returns a cancellable context derived from parent and stores
// its cancel function under (tenantSlug, jobID), with the id of the tenant
// record the wait runs for. Callers MUST pair this with
// Unregister(tenantSlug, jobID) in a defer to avoid leaks.
func (r *day2CancelRegistry) Register(parent context.Context, tenantSlug, tenantID, jobID string) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	r.mu.Lock()
	if r.byTenant == nil {
		r.byTenant = make(map[string]map[string]day2Wait)
	}
	jobs, ok := r.byTenant[tenantSlug]
	if !ok {
		jobs = make(map[string]day2Wait)
		r.byTenant[tenantSlug] = jobs
	}
	jobs[jobID] = day2Wait{tenantID: tenantID, cancel: cancel}
	r.mu.Unlock()
	return ctx, cancel
}

// Unregister drops the entry for (tenantSlug, jobID). Idempotent; safe to
// call after CancelAllFor already evicted the slug.
func (r *day2CancelRegistry) Unregister(tenantSlug, jobID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	jobs, ok := r.byTenant[tenantSlug]
	if !ok {
		return
	}
	delete(jobs, jobID)
	if len(jobs) == 0 {
		delete(r.byTenant, tenantSlug)
	}
}

// CancelAllFor cancels the registered day-2 contexts of tenantSlug that run
// for the record tenantID, and drops their entries; the waits of another
// record stay. An empty tenantID (the Organization carried no id) cancels all
// of the slug. Returns the count canceled so handleTenantDeleted can log it.
// Safe to call when nothing is registered.
func (r *day2CancelRegistry) CancelAllFor(tenantSlug, tenantID string) int {
	r.mu.Lock()
	jobs := r.byTenant[tenantSlug]
	cancels := make([]context.CancelFunc, 0, len(jobs))
	for jobID, wait := range jobs {
		if tenantID != "" && wait.tenantID != tenantID {
			continue
		}
		cancels = append(cancels, wait.cancel)
		delete(jobs, jobID)
	}
	if len(jobs) == 0 {
		delete(r.byTenant, tenantSlug)
	}
	r.mu.Unlock()
	// Fire cancels outside the lock so a cancel handler can't re-enter us.
	for _, c := range cancels {
		c()
	}
	return len(cancels)
}
