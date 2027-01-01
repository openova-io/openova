package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/cache"

	"github.com/openova-io/openova/core/services/shared/endedsessions"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// accessIntent gives the access routes (CTL-210) the dependencies of package
// intent once catalyst-api's live UserAccess grants are adopted
// (intent.AdoptAccess): at start, once the informer of UserAccess has synced
// (start, from setK8sCache), or within the first request that finds them not
// adopted (get). Until then the routes answer 503 intent-not-ready.
type accessIntent struct {
	deps    func() (intent.Deps, error)
	list    func(clusterID, kind string) ([]*unstructured.Unstructured, error)
	synced  func(clusterID, kind string) bool
	log     *slog.Logger
	mu      sync.Mutex // held while adopting
	adopted bool
}

// newAccessIntent builds the gate of the access routes over the informer
// cache f, with the intent dependencies deps (those of the Application
// routes, so one cache adapter serves both).
func newAccessIntent(log *slog.Logger, f *k8scache.Factory, deps func() (intent.Deps, error)) *accessIntent {
	return &accessIntent{
		deps: deps,
		list: func(clusterID, kind string) ([]*unstructured.Unstructured, error) {
			items, _, err := f.List(clusterID, kind, nil)
			return items, err
		},
		synced: func(clusterID, kind string) bool { return f.Synced()[clusterID][kind] },
		log:    log,
	}
}

// endingSessions is deps for the access routes and the Organization routes: a
// changed or revoked grant, and a changed role or a removal on a team, ends the
// person's sessions and the support sessions the person opened.
func endingSessions(deps func() (intent.Deps, error), ended *endedsessions.Record, standing *auth.Standing) func() (intent.Deps, error) {
	return func() (intent.Deps, error) {
		d, err := deps()
		d.EndSessions = func(ctx context.Context, person string) (func(context.Context, bool), error) {
			return standing.EndPerson(ctx, ended, person)
		}
		return d, err
	}
}

// get gives a request the dependencies of the access routes, adopting the
// live grants first when they are not adopted yet; a failed adoption is
// intent.ErrAccessNotReady, and the next request adopts again.
func (a *accessIntent) get(ctx context.Context) (intent.Deps, error) {
	d, err := a.deps()
	if err != nil {
		return intent.Deps{}, err
	}
	if err := a.adopt(ctx, d); err != nil {
		return intent.Deps{}, fmt.Errorf("%w: %v", intent.ErrAccessNotReady, err)
	}
	return d, nil
}

// start adopts the live grants once the informer of UserAccess has synced,
// or gives up when the process context ctx ends.
func (a *accessIntent) start(ctx context.Context) {
	ready := func() bool {
		d, err := a.deps()
		return err == nil && a.synced(d.ClusterID, "useraccess")
	}
	if !cache.WaitForCacheSync(ctx.Done(), ready) {
		return
	}
	d, err := a.deps()
	if err == nil {
		err = a.adopt(ctx, d)
	}
	if err != nil {
		a.log.Warn("access intent: adoption failed; the next access request adopts again", "err", err)
	}
}

// adopt adopts the live grants of catalyst-api once, one adoption at a time.
// An unsynced informer would list nothing, so it is refused.
func (a *accessIntent) adopt(ctx context.Context, d intent.Deps) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.adopted {
		return nil
	}
	if !a.synced(d.ClusterID, "useraccess") {
		return errors.New("the informer of UserAccess has not synced")
	}
	live, err := a.list(d.ClusterID, "useraccess")
	if err != nil {
		return err
	}
	adopted, err := intent.AdoptAccess(ctx, d, live)
	if err != nil {
		return err
	}
	a.adopted = true
	a.log.Info("access intent: grants adopted; the access routes commit to Git", "path", intent.AccessDir(d.FQDN), "grants", adopted)
	return nil
}
