package main

import (
	"context"
	"errors"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// recordStanding records, once per Organization, what stands in it
// (intent.RecordStanding): a pass over every Organization of the cache at once
// and one after each change of an Organization, so a new one is recorded before
// it has a repository. An Organization that fails stops no other; the pass is
// tried again after the wait, which doubles from first up to maxWait. Until one
// is recorded the application-controller refuses nothing there. It ends with
// ctx, or at once where this API keeps no records.
func (a *applicationIntent) recordStanding(ctx context.Context, first, maxWait time.Duration) {
	d, err := a.deps()
	if err != nil || d.Records == nil {
		return
	}
	events, cancel := d.Cache.Watch(d.ClusterID, "organization")
	defer cancel()
	recorded := map[string]bool{}
	for wait := first; ; {
		var retry <-chan time.Time
		if err := a.recordStandingPass(ctx, d, recorded); err != nil {
			a.log.Warn("application records: what stands in an Organization is not recorded yet; nothing is refused there and its changes that need the record wait; trying again", "wait", wait.String(), "err", err)
			retry = time.After(wait)
			wait = min(2*wait, maxWait)
		} else {
			wait = first
		}
		select {
		case <-ctx.Done():
			return
		case _, open := <-events:
			if !open {
				return
			}
		case <-retry:
		}
	}
}

// recordStandingPass records every Organization that is not in recorded and
// adds it there.
func (a *applicationIntent) recordStandingPass(ctx context.Context, d intent.Deps, recorded map[string]bool) error {
	orgs, err := a.list(d.ClusterID, "organization")
	if err != nil {
		return err
	}
	apps, err := a.list(d.ClusterID, "application")
	if err != nil {
		return err
	}
	var failed []error
	for _, o := range orgs {
		org := o.GetName()
		if recorded[org] {
			continue
		}
		now, err := intent.RecordStanding(ctx, d, org, apps)
		if err != nil {
			failed = append(failed, err)
			continue
		}
		recorded[org] = true
		if now {
			a.log.Info("application records: what stands in the Organization is recorded; from here on its Applications are judged by the record", "organization", org)
		}
	}
	return errors.Join(failed...)
}
