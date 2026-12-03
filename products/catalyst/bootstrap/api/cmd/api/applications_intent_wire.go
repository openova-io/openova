package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/cache"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// applicationIntent gives the Application routes (CTL-162) of an
// Organization the dependencies of package intent once that Organization is
// adopted (intent.AdoptApplications). Adoption runs for every Organization
// at start, once the informer cache has synced (start, from setK8sCache), and
// for one Organization within the request that asks for it while it is not
// adopted (get), so that request is served. It needs the synced cache: an
// unsynced one would list nothing.
type applicationIntent struct {
	deps    func() (intent.Deps, error)
	list    func(clusterID, kind string) ([]*unstructured.Unstructured, error)
	synced  func(clusterID, kind string) bool
	log     *slog.Logger
	mu      sync.Mutex      // guards adopted
	adopted map[string]bool // the Organizations whose Applications all have a file
	run     chan struct{}   // one token: one adoption at a time
}

// newApplicationIntent builds the gate of the Application routes over the
// informer cache f; getenv reads the environment (os.Getenv in production).
func newApplicationIntent(log *slog.Logger, f *k8scache.Factory, getenv func(string) string) *applicationIntent {
	return &applicationIntent{
		deps: (&intentOnce{factory: func() *k8scache.Factory { return f }, getenv: getenv}).get,
		list: func(clusterID, kind string) ([]*unstructured.Unstructured, error) {
			items, _, err := f.List(clusterID, kind, nil)
			return items, err
		},
		synced: func(clusterID, kind string) bool { return f.Synced()[clusterID][kind] },
		log:    log,
		run:    make(chan struct{}, 1),
	}
}

// get gives a request with context ctx the dependencies of Organization org.
// An Organization not adopted yet is adopted here, synchronously, under ctx:
// the request waits for the cache to sync within its deadline (SyncWait when
// it has none), then adopts org and is served. It is intent.ErrNotReady only
// when the cache has not synced by then, or org has no repository (or its
// adoption fails).
func (a *applicationIntent) get(ctx context.Context, org string) (intent.Deps, error) {
	d, err := a.deps()
	if err != nil {
		return intent.Deps{}, err
	}
	if a.isAdopted(org) {
		return d, nil
	}
	wait := ctx
	if _, ok := ctx.Deadline(); !ok {
		bound := d.SyncWait
		if bound <= 0 {
			bound = intent.DefaultSyncWait
		}
		var cancel context.CancelFunc
		wait, cancel = context.WithTimeout(ctx, bound)
		defer cancel()
	}
	if !cache.WaitForCacheSync(wait.Done(), a.cacheSynced) {
		return intent.Deps{}, fmt.Errorf("%w: the informer cache has not synced", intent.ErrNotReady)
	}
	a.adopt(ctx, org)
	if !a.isAdopted(org) {
		return intent.Deps{}, intent.ErrNotReady
	}
	return d, nil
}

// start adopts every Organization once the informers adoption lists have
// synced. Factory.Start does not wait for them: start waits with the wait of
// the factory's own sync watcher (cache.WaitForCacheSync, runSyncWatcher in
// internal/k8scache/factory.go) until they have, or until the process
// context ctx ends.
func (a *applicationIntent) start(ctx context.Context) {
	if cache.WaitForCacheSync(ctx.Done(), a.cacheSynced) {
		a.adopt(ctx)
	}
}

// cacheSynced reports whether the dependencies are there and the informers
// adoption lists have synced.
func (a *applicationIntent) cacheSynced() bool {
	d, err := a.deps()
	if err != nil {
		return false
	}
	for _, kind := range []string{"organization", "application", "blueprint"} {
		if !a.synced(d.ClusterID, kind) {
			return false
		}
	}
	return true
}

func (a *applicationIntent) isAdopted(org string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.adopted[org]
}

// adopt adopts the Applications of orgs, or of every Organization when none
// is named, that are not adopted yet, one adoption at a time; it gives up
// when ctx ends while it waits for its turn. An Organization without its
// repository, or whose adoption fails, stays not adopted: its next call of
// get adopts it again.
func (a *applicationIntent) adopt(ctx context.Context, orgs ...string) {
	select {
	case a.run <- struct{}{}:
	case <-ctx.Done():
		return
	}
	defer func() { <-a.run }()
	d, err := a.deps()
	if err != nil {
		a.log.Info("application intent: adoption waits for the intent dependencies", "err", err)
		return
	}
	if !a.cacheSynced() {
		a.log.Info("application intent: adoption waits for the informer cache", "cluster", d.ClusterID)
		return
	}
	if len(orgs) == 0 {
		all, err := a.list(d.ClusterID, "organization")
		if err != nil {
			a.log.Warn("application intent: the Organizations cannot be listed; adoption waits", "err", err)
			return
		}
		for _, o := range all {
			orgs = append(orgs, o.GetName())
		}
		sort.Strings(orgs)
	}
	apps, err := a.list(d.ClusterID, "application")
	if err != nil {
		a.log.Warn("application intent: the Applications cannot be listed; adoption waits", "err", err)
		return
	}
	for _, org := range orgs {
		if a.isAdopted(org) {
			continue
		}
		adopted, err := intent.AdoptApplications(ctx, d, org, apps)
		if errors.Is(err, gitwrite.ErrNotFound) {
			a.log.Warn("application intent: the Organization has no repository yet; its routes answer 503 until it exists", "organization", org, "repo", org+"/"+intent.TenantRepoName)
			continue
		}
		if err != nil {
			a.log.Warn("application intent: adoption failed; it runs again on the next call", "organization", org, "err", err)
			continue
		}
		a.mu.Lock()
		if a.adopted == nil {
			a.adopted = map[string]bool{}
		}
		a.adopted[org] = true
		a.mu.Unlock()
		a.log.Info("application intent: Organization adopted; its Application routes commit to Git", "organization", org, "applications", adopted)
	}
}
