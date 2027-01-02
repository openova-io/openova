package intent

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"

	"golang.org/x/sync/semaphore"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

// applicationFiles holds one lock per Organization, by its name: who decides
// on what the Organization runs and commits an Application on that decision
// has it alone (Exclusive), every other commit of an Application file, a
// create, an adoption, an update or a delete, also that of every Application
// of a removed Organization, shares it. It is a lock of this
// process. That decides every request, because catalyst-api runs as one replica
// (its volume is attached to one Pod, strategy Recreate); what a person commits
// to the repository by hand, or by merging a proposal, passes it by. It is a
// semaphore and no sync.RWMutex because a request that has gone, a caller that
// hung up or a deadline that passed, stops waiting and leaves the line. Who
// waits is served in the order of arrival.
var applicationFiles sync.Map

// alone is the whole of the lock; a commit that shares it takes 1.
const alone = 1 << 30

func applicationLock(org string) *semaphore.Weighted {
	lock, _ := applicationFiles.LoadOrStore(org, semaphore.NewWeighted(alone))
	return lock.(*semaphore.Weighted)
}

// take waits for n of the lock of org, or for the end of ctx.
func take(ctx context.Context, org string, n int64) (*semaphore.Weighted, error) {
	lock := applicationLock(org)
	if err := lock.Acquire(ctx, n); err != nil {
		return nil, fmt.Errorf("intent: the wait for another change of the Applications of %s ended, nothing is written: %w", org, err)
	}
	return lock, nil
}

// hold is one Exclusive: the Application files of org for a change of the file
// at path. It ends once.
type hold struct {
	org, path string
	lock      *semaphore.Weighted
	ended     atomic.Bool
}

type holdKey struct{}

func (h *hold) end() {
	if h.ended.CompareAndSwap(false, true) {
		h.lock.Release(alone)
	}
}

// Exclusive returns once no commit of an Application file of org runs in this
// process, and lets none run but those of the returned context. It ends with
// the first commit of that context that writes the file of Application name, or
// with release: what was checked has landed then, so nobody else waits until
// Flux has applied it. From there on the context commits like any other. It
// must not be given to Exclusive. When ctx ends first it holds nothing and err
// is not nil.
func Exclusive(ctx context.Context, org, name string) (exclusive context.Context, release func(), err error) {
	lock, err := take(ctx, org, alone)
	if err != nil {
		return nil, nil, err
	}
	h := &hold{org: org, path: ApplicationPath(name), lock: lock}
	return context.WithValue(ctx, holdKey{}, h), h.end, nil
}

// commitApplications is the commit of a change of Application files of org,
// kept out while another request has them alone. Every write of this API to an
// Application file is one of its calls, so here it is recorded what the
// platform wrote (ApplicationRecords). It takes the lock for the commit only
// and never twice: d.Git is the writer itself, never applicationGit.
func commitApplications(ctx context.Context, d Deps, org string, change gitwrite.Change) (gitwrite.Result, error) {
	commit := func() (gitwrite.Result, error) {
		committed, err := d.Records.before(ctx, d.Git, org, change)
		if err != nil {
			return gitwrite.Result{}, err
		}
		res, err := d.Git.Commit(ctx, change)
		if err == nil && res.PullRequestURL == "" {
			committed()
		}
		return res, err
	}
	if h, _ := ctx.Value(holdKey{}).(*hold); h != nil && h.org == org && !h.ended.Load() {
		res, err := commit()
		if err == nil && slices.ContainsFunc(change.Files, func(f gitwrite.FileChange) bool { return f.Path == h.path }) {
			h.end()
		}
		return res, err
	}
	lock, err := take(ctx, org, 1)
	if err != nil {
		return gitwrite.Result{}, err
	}
	defer lock.Release(1)
	return commit()
}

// applicationGit is the Git writer of org whose commits are commitApplications.
type applicationGit struct {
	gitwrite.Writer
	d   Deps // with the writer itself
	org string
}

func (g applicationGit) Commit(ctx context.Context, change gitwrite.Change) (gitwrite.Result, error) {
	return commitApplications(ctx, g.d, g.org, change)
}

// submitApplications is Submit of Application files of org, its commit by
// commitApplications.
func submitApplications(ctx context.Context, d Deps, org string, upserts []*unstructured.Unstructured, deletes []Target, msg string, author gitwrite.Identity, via gitwrite.Via, ifMatch string) (Outcome, error) {
	if d.Git != nil {
		d.Git = applicationGit{d.Git, d, org}
	}
	return Submit(ctx, d, gitwrite.OrgIntent(org), TenantRepo(org), upserts, deletes, applicationPathOf, msg, author, via, ifMatch, nil)
}
