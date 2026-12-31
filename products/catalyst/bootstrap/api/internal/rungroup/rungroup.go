// Package rungroup joins a set of background runs, bounded by a context, and
// ends the run of one deployment.
//
// The handler starts a provisioning run for a create (runProvisioning) and for
// a retry (runProvisioningRetry) on a Group. A run persists the deployment
// again after its status turns terminal, so the status alone never shows when
// its last write has landed. The SIGTERM drain waits on the Group within its
// budget, and a test waits on it before it restores any value the run reads.
//
// A run started with Run belongs to one deployment id. A wipe calls End(id)
// before it removes anything; a removal of the record calls it once the removal
// can no longer be refused and before any file goes. So no run takes, imports or
// writes anything beside or after it (CLD-605).
package rungroup

import (
	"context"
	"sync"
)

// Group tracks the runs started with Go and Run. The zero value is ready to
// use; a Group must not be copied after its first use.
type Group struct {
	wg sync.WaitGroup

	mu    sync.Mutex
	runs  map[string]map[*run]bool // the runs End waits for, by id
	ended map[string]bool          // the ids End was called for
}

type run struct {
	cancel context.CancelFunc
	over   chan struct{} // closed when the run returned or left
}

// Go starts f in a goroutine the Group tracks until f returns.
func (g *Group) Go(f func()) {
	g.wg.Go(f)
}

// Run starts f as Go does, as the run of id: End(id) ends f's context. The run
// is known when Run returns, so an End that follows never misses it. After an
// End of id, f gets a context that has ended already.
func (g *Group) Run(id string, f func(ctx context.Context)) {
	ctx, cancel := context.WithCancel(context.Background())
	r := &run{cancel: cancel, over: make(chan struct{})}
	g.mu.Lock()
	if g.runs == nil {
		g.runs, g.ended = map[string]map[*run]bool{}, orEmpty(g.ended)
	}
	if g.runs[id] == nil {
		g.runs[id] = map[*run]bool{}
	}
	g.runs[id][r] = true
	if g.ended[id] {
		cancel()
	}
	g.mu.Unlock()
	g.wg.Go(func() {
		defer cancel()
		defer func() {
			g.mu.Lock()
			defer g.mu.Unlock()
			g.release(id, r)
		}()
		f(ctx)
	})
}

// Leave takes the run of id out of End's reach without ending it, for a last
// part that has an end of its own. It reports whether the run may go on: after
// an End of id it changes nothing and returns false, and the run must return.
func (g *Group) Leave(id string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.ended[id] {
		return false
	}
	for r := range g.runs[id] {
		g.release(id, r)
	}
	return true
}

// End ends the context of every run of id and returns when each has returned.
// It reports whether there was one. The id stays ended.
func (g *Group) End(id string) bool {
	g.mu.Lock()
	g.ended = orEmpty(g.ended)
	g.ended[id] = true
	var over []chan struct{}
	for r := range g.runs[id] {
		r.cancel()
		over = append(over, r.over)
	}
	g.mu.Unlock()
	for _, o := range over {
		<-o
	}
	return len(over) > 0
}

// release tells End that r is over, once. The caller holds g.mu.
func (g *Group) release(id string, r *run) {
	if !g.runs[id][r] {
		return
	}
	close(r.over)
	delete(g.runs[id], r)
	if len(g.runs[id]) == 0 {
		delete(g.runs, id)
	}
}

func orEmpty(m map[string]bool) map[string]bool {
	if m == nil {
		return map[string]bool{}
	}
	return m
}

// Wait joins every run started with Go or Run, bounded by ctx. It reports
// whether every run had returned; false means ctx ended first and a run may
// still be running.
func (g *Group) Wait(ctx context.Context) bool {
	ended := make(chan struct{})
	go func() {
		g.wg.Wait()
		close(ended)
	}()
	select {
	case <-ended:
		return true
	case <-ctx.Done():
		return false
	}
}
