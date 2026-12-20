package main

import (
	"context"
	"log/slog"
	"sync"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/cache"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// organizationIntent gives the Organization routes (CTL-180) the dependencies
// of package intent once the live Organizations are adopted
// (intent.AdoptOrganizations): at start, once the informer cache of
// Organizations has synced (start, from setK8sCache), and within a request
// while they are not adopted yet (get), so that request is served. Until then
// the routes answer 503 intent-not-ready.
type organizationIntent struct {
	deps    func() (intent.Deps, error)
	list    func(clusterID, kind string) ([]*unstructured.Unstructured, error)
	synced  func(clusterID, kind string) bool
	log     *slog.Logger
	mu      sync.Mutex // guards adopted
	adopted bool
	run     chan struct{} // one token: one adoption at a time
}

// newOrganizationIntent builds the gate of the Organization routes over the
// informer cache f, with the intent dependencies deps (those of the
// Application routes, so one cache adapter serves both).
func newOrganizationIntent(log *slog.Logger, f *k8scache.Factory, deps func() (intent.Deps, error)) *organizationIntent {
	return &organizationIntent{
		deps: deps,
		list: func(clusterID, kind string) ([]*unstructured.Unstructured, error) {
			items, _, err := f.List(clusterID, kind, nil)
			return items, err
		},
		synced: func(clusterID, kind string) bool { return f.Synced()[clusterID][kind] },
		log:    log,
		run:    make(chan struct{}, 1),
	}
}

// get gives a request with context ctx the dependencies of the Organization
// routes. While the Organizations are not adopted, it waits for the cache to
// sync within the request's deadline (SyncWait when it has none) and adopts
// them. It is intent.ErrOrganizationsNotReady when they are still not
// adopted.
func (o *organizationIntent) get(ctx context.Context) (intent.Deps, error) {
	d, err := o.deps()
	if err != nil {
		return intent.Deps{}, err
	}
	if o.isAdopted() {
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
	if cache.WaitForCacheSync(wait.Done(), o.cacheSynced) {
		o.adopt(ctx)
	}
	if !o.isAdopted() {
		return intent.Deps{}, intent.ErrOrganizationsNotReady
	}
	return d, nil
}

// start adopts the Organizations once the informer of Organizations has
// synced, or gives up when the process context ctx ends.
func (o *organizationIntent) start(ctx context.Context) {
	if cache.WaitForCacheSync(ctx.Done(), o.cacheSynced) {
		o.adopt(ctx)
	}
}

// cacheSynced reports whether the dependencies are there and the informers of
// Organizations and UserAccess have synced: an unsynced one would list
// nothing, and a create commits the grants of the owners with the
// Organization (intent.CreateOrganization), which the folder of the
// Kustomization sovereign-intent must not hold before the cluster serves the
// kind UserAccess; its informer syncs only once the cluster does.
func (o *organizationIntent) cacheSynced() bool {
	d, err := o.deps()
	return err == nil && o.synced(d.ClusterID, "organization") && o.synced(d.ClusterID, "useraccess")
}

func (o *organizationIntent) isAdopted() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.adopted
}

// adopt adopts the live Organizations, one adoption at a time; it gives up
// when ctx ends while it waits for its turn. A failure leaves them not
// adopted, and the next call of get adopts them again.
func (o *organizationIntent) adopt(ctx context.Context) {
	select {
	case o.run <- struct{}{}:
	case <-ctx.Done():
		return
	}
	defer func() { <-o.run }()
	if o.isAdopted() {
		return
	}
	d, err := o.deps()
	if err != nil {
		o.log.Info("organization intent: adoption waits for the intent dependencies", "err", err)
		return
	}
	all, err := o.list(d.ClusterID, "organization")
	if err != nil {
		o.log.Warn("organization intent: the Organizations cannot be listed; adoption waits", "err", err)
		return
	}
	adopted, err := intent.AdoptOrganizations(ctx, d, all)
	if err != nil {
		o.log.Warn("organization intent: adoption failed; it runs again on the next call", "err", err)
		return
	}
	o.mu.Lock()
	o.adopted = true
	o.mu.Unlock()
	o.log.Info("organization intent: Organizations adopted; the Organization routes commit to Git", "path", intent.OrganizationsDir(d.FQDN), "organizations", adopted)
}
