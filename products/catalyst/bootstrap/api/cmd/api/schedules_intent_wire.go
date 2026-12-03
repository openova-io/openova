package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/cache"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// scheduleIntent gives the schedule routes (CTL-224) the dependencies of
// package intent once the console's live CronJobs are adopted
// (intent.AdoptSchedules): at start, once the informer of CronJobs has synced
// (start, from setK8sCache), or within the first request that finds them not
// adopted (get). Until then the routes answer 503 intent-not-ready.
type scheduleIntent struct {
	deps    func() (intent.Deps, error)
	list    func(clusterID, kind string) ([]*unstructured.Unstructured, error)
	synced  func(clusterID, kind string) bool
	log     *slog.Logger
	mu      sync.Mutex // held while adopting
	adopted bool
}

// newScheduleIntent builds the gate of the schedule routes over the informer
// cache f, with the intent dependencies deps (those of the Application
// routes, so one cache adapter serves both).
func newScheduleIntent(log *slog.Logger, f *k8scache.Factory, deps func() (intent.Deps, error)) *scheduleIntent {
	return &scheduleIntent{
		deps: deps,
		list: func(clusterID, kind string) ([]*unstructured.Unstructured, error) {
			items, _, err := f.List(clusterID, kind, nil)
			return items, err
		},
		synced: func(clusterID, kind string) bool { return f.Synced()[clusterID][kind] },
		log:    log,
	}
}

// get gives a request the dependencies of the schedule routes, adopting the
// console's CronJobs first when they are not adopted yet; a failed adoption
// is intent.ErrNotReady, and the next request adopts again.
func (s *scheduleIntent) get(ctx context.Context) (intent.Deps, error) {
	d, err := s.deps()
	if err != nil {
		return intent.Deps{}, err
	}
	if err := s.adopt(ctx, d); err != nil {
		return intent.Deps{}, fmt.Errorf("%w: %v", intent.ErrNotReady, err)
	}
	return d, nil
}

// start adopts the console's CronJobs once the informer of CronJobs has
// synced, or gives up when the process context ctx ends.
func (s *scheduleIntent) start(ctx context.Context) {
	ready := func() bool {
		d, err := s.deps()
		return err == nil && s.synced(d.ClusterID, "cronjob")
	}
	if !cache.WaitForCacheSync(ctx.Done(), ready) {
		return
	}
	d, err := s.deps()
	if err == nil {
		err = s.adopt(ctx, d)
	}
	if err != nil {
		s.log.Warn("schedule intent: adoption failed; the next schedule request adopts again", "err", err)
	}
}

// adopt adopts the live CronJobs of the console once, one adoption at a time.
// An unsynced informer would list nothing, so it is refused.
func (s *scheduleIntent) adopt(ctx context.Context, d intent.Deps) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.adopted {
		return nil
	}
	if !s.synced(d.ClusterID, "cronjob") {
		return errors.New("the informer of CronJobs has not synced")
	}
	live, err := s.list(d.ClusterID, "cronjob")
	if err != nil {
		return err
	}
	adopted, err := intent.AdoptSchedules(ctx, d, live)
	if err != nil {
		return err
	}
	s.adopted = true
	s.log.Info("schedule intent: console CronJobs adopted; the schedule routes commit to Git", "schedules", adopted)
	return nil
}
