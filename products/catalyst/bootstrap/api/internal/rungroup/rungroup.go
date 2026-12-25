// Package rungroup joins a set of background runs, bounded by a context.
//
// The handler starts a provisioning run for a create (runProvisioning) and for
// a retry (runProvisioningRetry) on a Group. A run persists the deployment
// again after its status turns terminal, so the status alone never shows when
// its last write has landed. The SIGTERM drain waits on the Group within its
// budget, and a test waits on it before it restores any value the run reads.
package rungroup

import (
	"context"
	"sync"
)

// Group tracks the runs started with Go. The zero value is ready to use; a
// Group must not be copied after its first Go.
type Group struct {
	wg sync.WaitGroup
}

// Go starts f in a goroutine the Group tracks until f returns.
func (g *Group) Go(f func()) {
	g.wg.Go(f)
}

// Wait joins every run started with Go, bounded by ctx. It reports whether
// every run had returned; false means ctx ended first and a run may still be
// running.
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
