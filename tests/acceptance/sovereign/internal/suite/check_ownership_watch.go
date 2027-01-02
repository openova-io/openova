package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Step 5 of check SOV-G04: the Sovereign watches every one of its clouds. The
// record is the ConfigMap that the CronJob catalyst/cloud-watch writes
// (clusters/_template/infrastructure/base/cloud-watch.yaml), with the words of
// core/controllers/pkg/cloudwatch; check_cloud_drift_rules_test.go holds the two
// together, because this module has no dependency.
const (
	watchRecordName = "cloud-watch"
	watchFirst      = "first"
	watchNoChange   = "no-change"
	watchDifference = "difference"
	watchNotKnown   = "not-known"
	watchTooOld     = 9 * time.Hour
	// watchWithin is how long the step waits for the first plan of a cloud: the
	// CronJob starts each half hour and a run has 50 minutes. Only a cloud without
	// any record is waited for; one that differs or is not known fails at once.
	watchWithin = 80 * time.Minute
	watchPause  = 30 * time.Second
)

// cloudWatchRecord is what the step reads of the record of one cloud.
type cloudWatchRecord struct {
	Cloud        string `json:"cloud"`
	Provider     string `json:"provider"`
	Result       string `json:"result"`
	CheckedAt    string `json:"checkedAt"`
	WatchedSince string `json:"watchedSince"`
	Reason       string `json:"reason"`
	Changes      []struct {
		Address string `json:"address"`
		Action  string `json:"action"`
	} `json:"changes"`
	More int `json:"more"`
}

// watch holds the record to the clouds of the kit: each was planned lately, has
// no change, and its watch has begun.
func (c ownershipCheck) watch(ctx context.Context, region kube.Region, ev Evidence) error {
	kit, err := c.get(ctx, region, "-n", "flux-system", "get", "configmap", "sovereign-variables", "-o", "json")
	if err != nil {
		return err
	}
	further, err := kitClouds(kit.Str("data", "SOVEREIGN_REGIONS_JSON"))
	if err != nil {
		return err
	}
	clouds := append([]cloudGroup{{Group: watchFirst}}, further...)
	ev["clouds"] = len(clouds)
	for end := time.Now().Add(c.watchWithin); ; {
		cm, err := c.get(ctx, region, "-n", ownershipStatusNS, "get", "configmap", watchRecordName, "-o", "json")
		if err != nil {
			return err
		}
		var faults []string
		missing := false
		for _, g := range clouds {
			raw := cm.Str("data", g.Group)
			ev[g.Group] = raw
			if raw == "" {
				missing = true
				faults = append(faults, g.watched()+": no plan of it is recorded")
			} else if why := g.watchFault(raw, time.Now()); why != "" {
				faults = append(faults, g.watched()+": "+why)
			}
		}
		if len(faults) == 0 {
			return nil
		}
		if !missing || !time.Now().Before(end) {
			return errors.New(strings.Join(faults, "; "))
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s: %w", strings.Join(faults, "; "), ctx.Err())
		case <-time.After(watchPause):
		}
	}
}

// watched is the name of a cloud of the record.
func (g cloudGroup) watched() string {
	if g.Group == watchFirst {
		return "the first cloud"
	}
	return g.String()
}

// watchFault says why the record of a cloud is no proof that it is watched and
// has no change, or nothing.
func (g cloudGroup) watchFault(raw string, now time.Time) string {
	var r cloudWatchRecord
	if err := json.Unmarshal([]byte(raw), &r); err != nil || r.Cloud != g.Group {
		return "its entry is no record of this cloud"
	}
	if g.Provider != "" && r.Provider != g.Provider {
		return fmt.Sprintf("its entry is the record of a cloud at %q", r.Provider)
	}
	at, err := time.Parse(time.RFC3339, r.CheckedAt)
	if err != nil {
		return "its entry does not say when it was planned"
	}
	if now.Sub(at) > watchTooOld {
		return "its last plan was made at " + r.CheckedAt + ", too long ago"
	}
	switch r.Result {
	case watchNoChange:
		if r.WatchedSince == "" {
			return "a plan had no change and no watch has begun"
		}
		return ""
	case watchDifference:
		named := make([]string, 0, len(r.Changes))
		for _, ch := range r.Changes {
			named = append(named, ch.Address+" ("+ch.Action+")")
		}
		if r.More > 0 {
			named = append(named, fmt.Sprintf("and %d more", r.More))
		}
		return "it differs from what the Sovereign declares: " + strings.Join(named, ", ")
	case watchNotKnown:
		return "whether it differs is not known: " + r.Reason
	}
	return fmt.Sprintf("its entry has the result %q, which is none", r.Result)
}
