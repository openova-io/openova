package intent

import (
	"context"
	"sync"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

// applicationFiles holds one lock per Organization, by its name: who decides
// on what the Organization runs and commits an Application on that decision
// has it alone (Exclusive), every other commit of an Application file shares
// it. It is a lock of this process. That decides every request, because
// catalyst-api runs as one replica (its volume is attached to one Pod, strategy
// Recreate); what a person commits to the repository by hand passes it by.
var applicationFiles sync.Map

type exclusiveKey struct{}

func applicationLock(org string) *sync.RWMutex {
	lock, _ := applicationFiles.LoadOrStore(org, &sync.RWMutex{})
	return lock.(*sync.RWMutex)
}

// Exclusive returns once no commit of an Application file of org runs in this
// process, and lets none run but those of the returned context until release is
// called. The context must not outlive release, nor be given to Exclusive.
func Exclusive(ctx context.Context, org string) (exclusive context.Context, release func()) {
	lock := applicationLock(org)
	lock.Lock()
	return context.WithValue(ctx, exclusiveKey{}, org), lock.Unlock
}

// commitApplications is d.Git.Commit of a change of Application files of org,
// kept out while another request has them alone.
func commitApplications(ctx context.Context, d Deps, org string, change gitwrite.Change) (gitwrite.Result, error) {
	if ctx.Value(exclusiveKey{}) != org {
		lock := applicationLock(org)
		lock.RLock()
		defer lock.RUnlock()
	}
	return d.Git.Commit(ctx, change)
}
