package main

import (
	"context"
	"log/slog"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/cache"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// releaseNamespace holds the HelmReleases of the bootstrap kit.
const releaseNamespace = "flux-system"

// platformApplications registers the platform's own Applications of this
// Sovereign's spine (CTL-650, ADR-0021 C1; package intent,
// platform_applications.go): once its informers have synced and the
// control-plane Environment needs no other try, it commits the file of each
// component whose HelmRelease the cache shows, at the start and after every
// change of a HelmRelease. Each component is handled once per process, after
// its commit or after its file was found: an Application a User deletes stays
// deleted until the API starts again. A pass that fails for a reason another
// try can change is tried again after a wait that doubles from retryFirst up
// to retryMax.
type platformApplications struct {
	deps       func() (intent.Deps, error)
	list       func(clusterID, kind string) ([]*unstructured.Unstructured, error)
	synced     func(clusterID, kind string) bool
	render     func(present map[string]bool) ([]*unstructured.Unstructured, error)
	after      <-chan struct{} // closed once the control plane is committed
	retryFirst time.Duration
	retryMax   time.Duration
	log        *slog.Logger
	handled    map[string]bool // the names that need no other pass of this process
	noRecord   bool            // render failed: this process's own environment lacks the Sovereign's record
}

// newPlatformApplications builds the registration over the informer cache f,
// with the intent dependencies deps, the entries render gives
// (handler.PlatformApplications) and the signal after.
func newPlatformApplications(log *slog.Logger, f *k8scache.Factory, deps func() (intent.Deps, error), render func(map[string]bool) ([]*unstructured.Unstructured, error), after <-chan struct{}) *platformApplications {
	return &platformApplications{
		deps: deps,
		list: func(clusterID, kind string) ([]*unstructured.Unstructured, error) {
			items, _, err := f.List(clusterID, kind, nil)
			return items, err
		},
		synced:     func(clusterID, kind string) bool { return f.Synced()[clusterID][kind] },
		render:     render,
		after:      after,
		retryFirst: environmentRetryFirst,
		retryMax:   environmentRetryMax,
		log:        log,
		handled:    map[string]bool{},
	}
}

// start waits for the caches and for the control plane, then runs the passes
// until the process context ctx ends.
func (p *platformApplications) start(ctx context.Context) {
	if !cache.WaitForCacheSync(ctx.Done(), p.cacheSynced) {
		return
	}
	select {
	case <-ctx.Done():
		return
	case <-p.after:
	}
	d, err := p.deps()
	if err != nil {
		p.log.Warn("platform applications: the intent dependencies are gone; none is committed", "err", err)
		return
	}
	events, cancel := d.Cache.Watch(d.ClusterID, "helmrelease")
	defer cancel()
	runPasses(ctx, events, p.retryFirst, p.retryMax, p.pass, func(wait time.Duration, err error) {
		p.log.Warn("platform applications: a pass failed; trying again", "wait", wait.String(), "err", err)
	})
}

// cacheSynced reports whether the dependencies are there and every informer a
// pass reads has synced: an unsynced one shows a live Application as missing,
// and its file would hold the render instead of what runs.
func (p *platformApplications) cacheSynced() bool {
	d, err := p.deps()
	if err != nil {
		return false
	}
	for _, kind := range []string{"application", "helmrelease", "environment", "organization"} {
		if !p.synced(d.ClusterID, kind) {
			return false
		}
	}
	return true
}

// pass commits the file of every component that runs and is not handled yet.
// What no other try can change (permanent) is logged once and handled.
func (p *platformApplications) pass(ctx context.Context) error {
	if p.noRecord {
		return nil
	}
	d, err := p.deps()
	if err != nil {
		return err
	}
	releases, err := p.list(d.ClusterID, "helmrelease")
	if err != nil {
		return err
	}
	present := map[string]bool{}
	for _, r := range releases {
		if r.GetNamespace() == releaseNamespace {
			present[r.GetName()] = true
		}
	}
	rendered, err := p.render(present)
	if err != nil {
		// The render reads only this process's environment, which no try changes.
		p.noRecord = true
		p.log.Error("platform applications: the Applications of the spine are not computed; none is committed", "err", err)
		return nil
	}
	var first error
	for _, app := range rendered {
		name := app.GetName()
		if p.handled[name] {
			continue
		}
		// One commit each: a component that cannot be committed keeps no other back.
		committed, found, err := intent.CommitPlatformApplications(ctx, d, []*unstructured.Unstructured{app})
		switch {
		case err == nil:
			p.handled[name] = len(committed)+len(found) > 0
			if len(committed) > 0 {
				p.log.Info("platform applications: an Application of the spine is committed", "application", name, "path", intent.PlatformApplicationPath(d.FQDN, name))
			}
		case permanent(err):
			p.handled[name] = true
			p.log.Error("platform applications: an Application of the spine cannot be committed", "application", name, "err", err)
		case first == nil:
			first = err
		}
	}
	return first
}
