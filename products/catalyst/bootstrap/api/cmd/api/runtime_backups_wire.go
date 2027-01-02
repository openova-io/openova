package main

import (
	"context"
	"log/slog"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/cache"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability/binding"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// runtimeBackups orders the bucket of the backup of every Organization's agent
// runtime (docs/adr/0083; binding.OrderRuntimeBackup): at the start and after
// every change of an Organization or of a HelmRelease, because the agent
// platform may come after the Organization. Each life of an Organization is
// ordered once per process; later writes of its section keep the order. A pass
// that fails is tried again after a wait that doubles from retryFirst up to
// retryMax, and an Organization that fails holds no other back.
//
// A database that runs already restarts once when its bucket arrives, and it is
// the runtime's only instance. So a pass ends with the first order it places, and
// no pass orders again before next, when wake starts one: the runtimes of an
// installation restart one after another. An order that stood already ends no pass.
type runtimeBackups struct {
	deps       func() (intent.Deps, error)
	list       func(clusterID, kind string) ([]*unstructured.Unstructured, error)
	synced     func(clusterID, kind string) bool
	order      func(ctx context.Context, org string) (done, wrote bool, err error)
	spread     time.Duration
	next       time.Time
	wake       chan intent.CacheEvent
	retryFirst time.Duration
	retryMax   time.Duration
	log        *slog.Logger
	ordered    map[string]bool // <Organization>/<identity>
}

// runtimeBackupSpread is the wait between two orders: longer than one restart
// takes, in which the database operator waits up to three minutes for the sessions
// of its clients to end.
const runtimeBackupSpread = 5 * time.Minute

func newRuntimeBackups(log *slog.Logger, f *k8scache.Factory, deps func() (intent.Deps, error), get intent.DepsFunc) *runtimeBackups {
	return &runtimeBackups{
		deps: deps,
		list: func(clusterID, kind string) ([]*unstructured.Unstructured, error) {
			items, _, err := f.List(clusterID, kind, nil)
			return items, err
		},
		synced: func(clusterID, kind string) bool { return f.Synced()[clusterID][kind] },
		order: func(ctx context.Context, org string) (bool, bool, error) {
			return binding.OrderRuntimeBackup(ctx, get, org)
		},
		spread:     runtimeBackupSpread,
		wake:       make(chan intent.CacheEvent, 1),
		retryFirst: environmentRetryFirst,
		retryMax:   environmentRetryMax,
		log:        log,
		ordered:    map[string]bool{},
	}
}

// start waits for the caches, then runs the passes until ctx ends.
func (r *runtimeBackups) start(ctx context.Context) {
	if !cache.WaitForCacheSync(ctx.Done(), r.cacheSynced) {
		return
	}
	d, err := r.deps()
	if err != nil {
		r.log.Warn("agent runtime backups: the intent dependencies are gone; none is ordered", "err", err)
		return
	}
	orgs, stopOrgs := d.Cache.Watch(d.ClusterID, "organization")
	defer stopOrgs()
	releases, stopReleases := d.Cache.Watch(d.ClusterID, "helmrelease")
	defer stopReleases()
	runPasses(ctx, eitherOf(ctx, eitherOf(ctx, orgs, releases), r.wake), r.retryFirst, r.retryMax, r.pass, func(wait time.Duration, err error) {
		r.log.Warn("agent runtime backups: a pass failed; trying again", "wait", wait.String(), "err", err)
	})
}

// eitherOf answers the events of a and b as one channel, which closes when one of
// them does or ctx ends. An event that finds one waiting is dropped: a pass reads
// the cache.
func eitherOf(ctx context.Context, a, b <-chan intent.CacheEvent) <-chan intent.CacheEvent {
	out := make(chan intent.CacheEvent, 1)
	go func() {
		defer close(out)
		for {
			var e intent.CacheEvent
			var ok bool
			select {
			case <-ctx.Done():
				return
			case e, ok = <-a:
			case e, ok = <-b:
			}
			if !ok {
				return
			}
			select {
			case out <- e:
			default:
			}
		}
	}()
	return out
}

func (r *runtimeBackups) cacheSynced() bool {
	d, err := r.deps()
	return err == nil && r.synced(d.ClusterID, "organization") && r.synced(d.ClusterID, "helmrelease")
}

// pass orders the backup of the live Organizations that have none yet of this
// process, up to the first order it places, and returns the first failure.
func (r *runtimeBackups) pass(ctx context.Context) error {
	d, err := r.deps()
	if err != nil {
		return err
	}
	if !binding.RuntimeBacked(d) || time.Now().Before(r.next) {
		return nil
	}
	orgs, err := r.list(d.ClusterID, "organization")
	if err != nil {
		return err
	}
	var first error
	for _, o := range orgs {
		key := o.GetName() + "/" + intent.OrganizationID(o)
		if r.ordered[key] || o.GetDeletionTimestamp() != nil {
			continue
		}
		done, wrote, err := r.order(ctx, o.GetName())
		r.ordered[key] = done
		if err != nil && first == nil {
			first = err
		}
		if wrote {
			r.next = time.Now().Add(r.spread)
			time.AfterFunc(r.spread, func() {
				select {
				case r.wake <- intent.CacheEvent{}:
				default:
				}
			})
			break
		}
	}
	return first
}
