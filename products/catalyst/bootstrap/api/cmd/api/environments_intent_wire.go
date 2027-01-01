package main

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/cache"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// environmentIntent writes the Environment files of this Sovereign (CTL-182,
// ADR-0039; package intent, environments.go): once the informers of
// Organizations and Environments have synced, it commits the control-plane
// Organization and Environment (intent.CommitControlPlane) and adopts every
// live Environment that has no file (intent.AdoptEnvironments), once; then,
// on that start and after every change of an Organization the cache shows,
// it commits the Environment of every Organization whose vCluster is ready
// and that has none (intent.CommitOrganizationEnvironment), and the grant of
// every owner of every Organization that has none or whose role changed
// (intent.CommitOwnerGrants; the organization-controller only reads them). It
// starts once the informer of UserAccess has synced as well: that informer
// syncs only when the cluster that applies the intent serves the kind, so no
// grant file reaches the folder of the Kustomization sovereign-intent before
// its CustomResourceDefinition, which would fail the whole folder. A pass that fails
// for a reason another try can change is tried again after a wait that
// doubles from retryFirst up to retryMax.
type environmentIntent struct {
	deps         func() (intent.Deps, error)
	list         func(clusterID, kind string) ([]*unstructured.Unstructured, error)
	synced       func(clusterID, kind string) bool
	controlPlane func() (org, env *unstructured.Unstructured, err error)
	provider     string        // CLOUD_PROVIDER: the provider of an Organization's Environment
	retryFirst   time.Duration // the wait after the first failed pass, doubled after each failure
	retryMax     time.Duration // the longest wait
	log          *slog.Logger
	started      bool // the control plane is committed and the Environments are adopted
	planned      bool // controlPlane has been called; cpOrg and cpEnv hold what it computed
	cpOrg, cpEnv *unstructured.Unstructured

	// controlPlaneDone, when set, is closed once the control plane needs no
	// other try: the platform's own Applications are registered after it
	// (platformApplications).
	controlPlaneDone chan struct{}
}

// newEnvironmentIntent builds the writer of the Environment files over the
// informer cache f, with the intent dependencies deps (those of the
// Application routes), the control-plane objects controlPlane gives
// (handler.ControlPlaneIntent) and the provider pack provider.
func newEnvironmentIntent(log *slog.Logger, f *k8scache.Factory, deps func() (intent.Deps, error), controlPlane func() (org, env *unstructured.Unstructured, err error), provider string) *environmentIntent {
	return &environmentIntent{
		deps: deps,
		list: func(clusterID, kind string) ([]*unstructured.Unstructured, error) {
			items, _, err := f.List(clusterID, kind, nil)
			return items, err
		},
		synced:       func(clusterID, kind string) bool { return f.Synced()[clusterID][kind] },
		controlPlane: controlPlane,
		provider:     provider,
		retryFirst:   environmentRetryFirst,
		retryMax:     environmentRetryMax,
		log:          log,
	}
}

// The waits between the tries of a failed pass: the first after the first
// failed try, then doubled, at most environmentRetryMax; the start values of
// retryFirst and retryMax.
const (
	environmentRetryFirst = 5 * time.Second
	environmentRetryMax   = 5 * time.Minute
)

// start waits until the informers of Organizations and Environments have
// synced, then runs the passes until the process context ctx ends.
func (e *environmentIntent) start(ctx context.Context) {
	if !cache.WaitForCacheSync(ctx.Done(), e.cacheSynced) {
		return
	}
	d, err := e.deps()
	if err != nil {
		e.log.Warn("environment intent: the intent dependencies are gone; no Environment is committed", "err", err)
		return
	}
	events, cancel := d.Cache.Watch(d.ClusterID, "organization")
	defer cancel()
	e.run(ctx, events, e.retryFirst, e.retryMax)
}

// cacheSynced reports whether the dependencies are there and the informers
// of Organizations, Environments and UserAccess have synced: an unsynced one
// would list nothing, and an unsynced UserAccess informer means the kind may
// not be served yet.
func (e *environmentIntent) cacheSynced() bool {
	d, err := e.deps()
	return err == nil && e.synced(d.ClusterID, "organization") && e.synced(d.ClusterID, "environment") && e.synced(d.ClusterID, "useraccess")
}

// run runs the passes of the Environments (runPasses).
func (e *environmentIntent) run(ctx context.Context, events <-chan intent.CacheEvent, first, maxWait time.Duration) {
	runPasses(ctx, events, first, maxWait, e.pass, func(wait time.Duration, err error) {
		e.log.Warn("environment intent: a pass failed; trying again", "wait", wait.String(), "err", err)
	})
}

// runPasses runs pass at once and after each event of events, until ctx ends
// or events closes. Events that arrive during a pass make one more pass: each
// pass reads its objects from the cache, so none is missed. A failed pass is
// told to failed and tried again after the wait, which doubles from first up
// to maxWait.
func runPasses(ctx context.Context, events <-chan intent.CacheEvent, first, maxWait time.Duration, pass func(context.Context) error, failed func(wait time.Duration, err error)) {
	for wait := first; ; {
		if err := pass(ctx); err != nil {
			if ctx.Err() != nil {
				return
			}
			failed(wait, err)
			t := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-t.C:
			}
			if wait *= 2; wait > maxWait {
				wait = maxWait
			}
			continue
		}
		wait = first
		select {
		case <-ctx.Done():
			return
		case _, ok := <-events:
			if !ok {
				return
			}
		}
		for drained := false; !drained; {
			select {
			case _, ok := <-events:
				if !ok {
					return
				}
			default:
				drained = true
			}
		}
	}
}

// pass commits the control plane and adopts the Environments once, then
// commits the Environment of every ready Organization that has none and the
// owner grants of every Organization that lack a file or differ from its
// owner list. It returns the first error another try can change; an error no
// try can change (permanent) is logged and leaves that part done.
func (e *environmentIntent) pass(ctx context.Context) error {
	d, err := e.deps()
	if err != nil {
		return err
	}
	if !e.started {
		if err := e.startUp(ctx, d); err != nil {
			return err
		}
		e.started = true
	}
	orgs, err := e.list(d.ClusterID, "organization")
	if err != nil {
		return err
	}
	var first error
	for _, o := range orgs {
		name, err := intent.CommitOrganizationEnvironment(ctx, d, o, e.provider)
		switch {
		case err == nil && name != "":
			e.log.Info("environment intent: the Environment of an Organization is committed", "organization", o.GetName(), "environment", name, "path", intent.EnvironmentPath(d.FQDN, name))
		case err == nil:
		case permanent(err):
			e.log.Error("environment intent: the Environment of an Organization cannot be committed", "organization", o.GetName(), "err", err)
		case first == nil:
			first = err
		}
		grants, err := intent.CommitOwnerGrants(ctx, d, o)
		switch {
		case err == nil && len(grants) > 0:
			e.log.Info("environment intent: the owner grants of an Organization are committed", "organization", o.GetName(), "grants", grants, "path", intent.AccessDir(d.FQDN))
		case err == nil:
		case permanent(err):
			e.log.Error("environment intent: the owner grants of an Organization cannot be committed", "organization", o.GetName(), "err", err)
		case first == nil:
			first = err
		}
	}
	return first
}

// startUp commits the control-plane Organization and Environment, then
// adopts the live Environments that have no file: the control-plane
// Environment is committed as the Sovereign's own API computes it before an
// adoption could record the one the parent applied. The control plane is
// computed once, at the first start-up pass, and what cannot be computed is
// logged then, once: the environment of this process does not change while
// it runs. What is computed is committed, the Organization without the
// Environment when only the Environment is missing.
func (e *environmentIntent) startUp(ctx context.Context, d intent.Deps) error {
	if !e.planned {
		var err error
		e.cpOrg, e.cpEnv, err = e.controlPlane()
		e.planned = true
		if err != nil {
			e.log.Error("environment intent: the control plane is not computed in full; what is missing is not committed",
				"organization", e.cpOrg != nil, "environment", e.cpEnv != nil, "err", err)
		}
	}
	if e.cpOrg != nil || e.cpEnv != nil {
		committed, err := intent.CommitControlPlane(ctx, d, e.cpOrg, e.cpEnv)
		switch {
		case err == nil:
			e.log.Info("environment intent: the control-plane Organization and Environment have their files", "committed", committed)
		case !permanent(err):
			return err
		default:
			e.log.Error("environment intent: the control-plane Organization and Environment cannot be committed", "err", err)
		}
		e.cpOrg, e.cpEnv = nil, nil // done: a later try of the start-up does not commit or log them again
	}
	if e.controlPlaneDone != nil {
		close(e.controlPlaneDone)
		e.controlPlaneDone = nil
	}
	live, err := e.list(d.ClusterID, "environment")
	if err != nil {
		return err
	}
	adopted, err := intent.AdoptEnvironments(ctx, d, live)
	if err != nil {
		return err
	}
	e.log.Info("environment intent: Environments adopted; Flux applies them from Git", "path", intent.EnvironmentsDir(d.FQDN), "environments", adopted)
	return nil
}

// permanent reports whether no new try can change err: a refusal of the
// schema or before any call to Git, or of the commit library.
func permanent(err error) bool {
	var schema *intent.SchemaError
	return errors.As(err, &schema) || errors.Is(err, intent.ErrInvalid) || errors.Is(err, gitwrite.ErrInvalid) ||
		errors.Is(err, gitwrite.ErrForbiddenPath)
}
