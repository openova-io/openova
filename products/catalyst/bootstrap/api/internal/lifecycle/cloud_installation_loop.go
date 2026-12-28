package lifecycle

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"reflect"
	"sync"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// InstallationLoopName is the name of the loop in Loops.
const InstallationLoopName = "cloud-installation"

const (
	installationInterval = time.Minute
	installationMaxPause = time.Hour
)

// InstallationState holds the last look at a deployment's installation
// document. The zero value has not looked. It is safe for concurrent use.
type InstallationState struct {
	mu   sync.Mutex
	last *store.InstallationDelivery
}

// Get returns the last look, or nil. The caller does not change it.
func (s *InstallationState) Get() *store.InstallationDelivery {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last
}

// Set replaces the last look.
func (s *InstallationState) Set(d *store.InstallationDelivery) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.last = d
}

// Owe notes, before the first look, that the document has to be delivered. The
// hand-over saves it with its own fact, so a restart between the hand-over and
// the first look does not lose the delivery.
func (s *InstallationState) Owe() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.last == nil {
		s.last = &store.InstallationDelivery{Error: "the parent has not looked at the regions yet"}
	}
}

// Settled is true once a look found nothing more to deliver.
func (s *InstallationState) Settled() bool { return s.Get().Settled() }

// InstallationLoop drives one deployment to the state in which every region
// holds the installation document. It is level-triggered: each look compares
// the regions with the parent's document and writes only what is missing, so a
// look too many is harmless and a restart begins with a look. The record keeps
// the last look (State, Save) and is the one source of what is owed.
//
// It is the one standing loop that goes on after the hand-over (SEC-613): the
// hand-over promised the document to every region, and a region may be out of
// reach at that hour. It ends when nothing is owed any more, when a wipe is
// asked for, or when the installation releases the parent.
type InstallationLoop struct {
	Loops    *Loops
	Log      *slog.Logger
	ID       string
	Interval time.Duration               // the first pause; zero = one minute
	Request  func() *provisioner.Request // a copy the loop may read without a lock
	Clusters Clusters
	State    *InstallationState

	// Due is false once the parent has nothing to deliver to: the record is
	// gone, its wipe was asked for, or the parent released the installation.
	Due func() bool
	// HandedOver: the installation has taken over its own document.
	HandedOver func() bool
	// Save writes the record with State.
	Save func()
}

// Run looks once, calls then (if any), and looks again with a growing pause
// until nothing is owed any more or the record is no longer due. The
// first look does not ask Due: the caller has just decided it. Where the loop
// of this deployment runs already, Run only calls then.
func (l InstallationLoop) Run(then func()) {
	if then == nil {
		then = func() {}
	}
	wake, started := l.Loops.Start(l.ID, InstallationLoopName)
	if !started {
		then()
		return
	}
	defer l.Loops.Stop(l.ID, InstallationLoopName)
	defer func() {
		if r := recover(); r != nil {
			l.Log.Error("cloud-installation: panic recovered", "id", l.ID, "panic", r)
		}
	}()
	interval := l.Interval
	if interval <= 0 {
		interval = installationInterval
	}
	settled := l.look()
	then()
	for failures := 0; !settled && l.Due(); failures++ {
		_ = Wait(context.Background(), Backoff(interval, installationMaxPause, failures), wake)
		if l.Due() {
			settled = l.look()
		}
	}
}

// HasClusters is false where this process runs without its cluster cache.
func (l InstallationLoop) HasClusters() bool {
	_, err := deploymentClusters(l.Clusters, l.ID)
	return !errors.Is(err, ErrNoClusterCache)
}

// look is one reconcile. It logs what changed since the last look and saves
// the result; it reports whether nothing is owed any more.
func (l InstallationLoop) look() bool {
	last := l.State.Get()
	now := reconcileInstallation(context.Background(), l.Request(), l.ID, l.Clusters, l.HandedOver(), last)
	now.Attempts, now.CheckedAt = 1, time.Now().UTC()
	if last != nil {
		now.Attempts += last.Attempts
	}
	if last == nil || last.Error != now.Error || last.Complete != now.Complete || last.Differs != now.Differs || !reflect.DeepEqual(last.Regions, now.Regions) {
		if now.Error != "" {
			l.Log.Warn("cloud-installation: not delivered; tried again", "id", l.ID, "err", now.Error)
		}
		for _, r := range now.Regions {
			if !r.Held {
				l.Log.Warn("cloud-installation: a region does not hold the document; tried again", "id", l.ID, "region", r.Cluster, "err", r.Detail)
			}
		}
		if now.Differs {
			l.Log.Warn("cloud-installation: every region holds a document, and at least one keeps its own version; the parent does not write over it", "id", l.ID, "documents", now.Documents, "regions", now.Regions, "attempts", now.Attempts)
		}
		if now.Complete {
			l.Log.Info("cloud-installation: every region holds what its cloud requires", "id", l.ID, "documents", now.Documents, "regions", now.Regions, "attempts", now.Attempts)
		}
	}
	l.State.Set(&now)
	// A record that was deleted or released during the look is not written back.
	if l.Due() {
		l.Save()
	}
	return now.Settled()
}

// Backoff doubles interval with each failure, up to limit, and adds up to a
// fifth so that several records do not come back together.
func Backoff(interval, limit time.Duration, failures int) time.Duration {
	pause := interval
	for ; failures > 0 && pause < limit; failures-- {
		pause *= 2
	}
	pause = min(pause, limit)
	return pause + rand.N(pause/5+1) //nolint:gosec // spreads retries, guards nothing
}
