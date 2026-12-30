package intent

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

// applicationFiles holds one lock per Organization, by its name: who decides
// on what the Organization runs and commits an Application on that decision
// has it alone (Exclusive), every other commit of an Application file, a
// create, an adoption, an update or a delete, shares it. It is a lock of this
// process. That decides every request, because catalyst-api runs as one replica
// (its volume is attached to one Pod, strategy Recreate); what a person commits
// to the repository by hand, or by merging a proposal, passes it by.
var applicationFiles sync.Map

func applicationLock(org string) *sync.RWMutex {
	lock, _ := applicationFiles.LoadOrStore(org, &sync.RWMutex{})
	return lock.(*sync.RWMutex)
}

// hold is one Exclusive: the Application files of org for a change of the file
// at path. It ends once.
type hold struct {
	org, path string
	lock      *sync.RWMutex
	ended     atomic.Bool
}

type holdKey struct{}

func (h *hold) end() {
	if h.ended.CompareAndSwap(false, true) {
		h.lock.Unlock()
	}
}

// Exclusive returns once no commit of an Application file of org runs in this
// process, and lets none run but those of the returned context. It ends with
// the first commit of that context that writes the file of Application name, or
// with release: what was checked has landed then, so nobody else waits until
// Flux has applied it. From there on the context commits like any other. It
// must not be given to Exclusive.
func Exclusive(ctx context.Context, org, name string) (exclusive context.Context, release func()) {
	h := &hold{org: org, path: ApplicationPath(name), lock: applicationLock(org)}
	h.lock.Lock()
	return context.WithValue(ctx, holdKey{}, h), h.end
}

// commitApplications is git.Commit of a change of Application files of org,
// kept out while another request has them alone. It takes the lock for the
// commit only and never twice: git is the writer itself, never applicationGit.
func commitApplications(ctx context.Context, git gitwrite.Writer, org string, change gitwrite.Change) (gitwrite.Result, error) {
	if h, _ := ctx.Value(holdKey{}).(*hold); h != nil && h.org == org && !h.ended.Load() {
		res, err := git.Commit(ctx, change)
		if err == nil && slices.ContainsFunc(change.Files, func(f gitwrite.FileChange) bool { return f.Path == h.path }) {
			h.end()
		}
		return res, err
	}
	lock := applicationLock(org)
	lock.RLock()
	defer lock.RUnlock()
	return git.Commit(ctx, change)
}

// applicationGit is the Git writer of org whose commits are commitApplications.
type applicationGit struct {
	gitwrite.Writer
	org string
}

func (g applicationGit) Commit(ctx context.Context, change gitwrite.Change) (gitwrite.Result, error) {
	return commitApplications(ctx, g.Writer, g.org, change)
}

// submitApplications is Submit of Application files of org, its commit by
// commitApplications.
func submitApplications(ctx context.Context, d Deps, org string, upserts []*unstructured.Unstructured, deletes []Target, msg string, author gitwrite.Identity, via gitwrite.Via, ifMatch string) (Outcome, error) {
	if d.Git != nil {
		d.Git = applicationGit{d.Git, org}
	}
	return Submit(ctx, d, gitwrite.OrgIntent(org), TenantRepo(org), upserts, deletes, applicationPathOf, msg, author, via, ifMatch, nil)
}
