package writerlease

import (
	"context"

	"github.com/openova-io/openova/core/controllers/continuum/internal/controller"
)

// Fence lets the Continuum commit only while this region holds the writer
// lease. A refused write is controller.ErrConflict, the answer of a lost
// compare-and-swap: the controller treats it as "another region acted" and
// re-reads on its next tick. Reads pass through.
type Fence struct {
	Store controller.Store
	Holds func() bool
}

// Read reads through the wrapped store.
func (f Fence) Read(ctx context.Context, repo controller.Repo, path string) ([]byte, string, bool, error) {
	return f.Store.Read(ctx, repo, path)
}

// Write commits through the wrapped store only while the lease is held.
func (f Fence) Write(ctx context.Context, repo controller.Repo, path string, data []byte, sha, message string) error {
	if f.Holds == nil || !f.Holds() {
		return controller.ErrConflict
	}
	return f.Store.Write(ctx, repo, path, data, sha, message)
}
