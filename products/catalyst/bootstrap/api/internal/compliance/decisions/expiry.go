package decisions

import (
	"sync"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// Expiry holds one timer, set to the nearest instant at which a waiver of
// any cluster ends (Source.NextChange). When it fires, Fire is called for
// each cluster in which a waiver ended since the last firing, and the timer
// is set again. Nothing polls: Arm runs at start (StartExpiry), when the
// store already holds the decisions read from the cache's snapshot, and
// after every event that can move the nearest instant (Observe: a decision
// or a model of a cluster). Stop ends it: the watch that started it returned.
type Expiry struct {
	Source   *Source
	Clusters func() []string                         // the clusters to watch
	Fire     func(cluster string)                    // recompute the scopes of the cluster and send a change frame of kind decision
	Now      func() time.Time                        // time.Now when nil
	After    func(time.Duration, func()) func() bool // time.AfterFunc when nil; returns the timer's Stop

	mu    sync.Mutex
	at    time.Time   // the instant the timer is set to; zero when none
	stop  func() bool // stops the set timer
	since time.Time   // the end of the last firing; a waiver that ended after it fires next
	done  bool        // Stop was called: no timer is set and a firing calls no Fire
}

// StartExpiry returns an Expiry over source and arms it.
func StartExpiry(source *Source, clusters func() []string, now func() time.Time, fire func(cluster string)) *Expiry {
	e := &Expiry{Source: source, Clusters: clusters, Now: now, Fire: fire}
	e.Arm()
	return e
}

// Observe arms the timer after an event of an informer kind that can move
// the nearest end of a waiver: a ComplianceDecision or a ComplianceModel.
func (e *Expiry) Observe(kind string) {
	if kind == k8scache.KindComplianceDecision || kind == k8scache.KindComplianceModel {
		e.Arm()
	}
}

func (e *Expiry) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

// Stop stops the timer; a firing that starts after it calls no Fire and sets
// no timer again.
func (e *Expiry) Stop() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stop != nil {
		e.stop()
	}
	e.done, e.at, e.stop = true, time.Time{}, nil
}

// Arm sets the timer to the nearest end of a waiver after now, when that is
// earlier than the instant it is set to or when it is set to none. It
// reports the instant the timer is set to (zero: none).
func (e *Expiry) Arm() time.Time {
	now := e.now()
	var next time.Time
	for _, c := range e.Clusters() {
		if t := e.Source.NextChange(c, now); !t.IsZero() && (next.IsZero() || t.Before(next)) {
			next = t
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.since.IsZero() {
		e.since = now
	}
	if e.done || next.IsZero() || (!e.at.IsZero() && !next.Before(e.at)) {
		return e.at
	}
	if e.stop != nil {
		e.stop()
	}
	after := e.After
	if after == nil {
		after = func(d time.Duration, f func()) func() bool { return time.AfterFunc(d, f).Stop }
	}
	e.at = next
	e.stop = after(next.Sub(now), e.fire)
	return e.at
}

// fire calls Fire for each cluster in which a waiver active at the last
// firing ended by now, then sets the timer again.
func (e *Expiry) fire() {
	now := e.now()
	e.mu.Lock()
	since, done := e.since, e.done
	e.at, e.stop, e.since = time.Time{}, nil, now
	e.mu.Unlock()
	if done {
		return
	}
	for _, c := range e.Clusters() {
		if t := e.Source.NextChange(c, since); !t.IsZero() && !t.After(now) {
			e.Fire(c)
		}
	}
	e.Arm()
}
