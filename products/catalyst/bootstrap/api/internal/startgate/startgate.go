// Package startgate holds background work back until the object that starts it is fully built.
//
// handler.New restores the deployments of the store and each one starts background work (a
// resumed Phase-1 watch, a mesh reconcile, the retry calls, ...). That work reads fields of
// the Handler which cmd/api's main sets only after New returns (the console gate, the
// k8s cache, the hand-over signer, ...). New therefore holds its gate, and main opens it once
// every option is applied: no restored work runs on a Handler that is still being built.
package startgate

import "sync"

// Gate runs work at once while it is open and queues it while it is held. The zero Gate is open.
type Gate struct {
	mu     sync.Mutex
	held   bool
	queued []func()
	joined sync.WaitGroup
}

// Hold makes the gate queue the work it is given until Open.
func (g *Gate) Hold() {
	g.mu.Lock()
	g.held = true
	g.mu.Unlock()
}

// Do calls fn now when the gate is open; while it is held, Open calls it.
func (g *Gate) Do(fn func()) {
	g.mu.Lock()
	if g.held {
		g.queued = append(g.queued, fn)
		g.mu.Unlock()
		return
	}
	g.mu.Unlock()
	fn()
}

// Go runs fn on its own goroutine: now when the gate is open, at Open while it is held.
func (g *Gate) Go(fn func()) {
	g.Do(func() { go fn() })
}

// GoJoined is Go for work that Wait joins. The work counts from this call on, so Wait also
// waits for work that is still queued.
func (g *Gate) GoJoined(fn func()) {
	g.joined.Add(1)
	g.Go(func() {
		defer g.joined.Done()
		fn()
	})
}

// Wait returns once every fn given to GoJoined has returned.
func (g *Gate) Wait() {
	g.joined.Wait()
}

// Open calls the queued work in the order it was given and lets later work through at once.
func (g *Gate) Open() {
	g.mu.Lock()
	queued := g.queued
	g.queued, g.held = nil, false
	g.mu.Unlock()
	for _, fn := range queued {
		fn()
	}
}
