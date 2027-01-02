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
	// any record is waited for, by the API server's own watch (kubectl wait); one
	// that differs or is not known is not.
	watchWithin = 80 * time.Minute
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
	faults, missing, err := c.watchFaults(ctx, region, clouds, ev)
	if err != nil {
		return err
	}
	if len(missing) > 0 && c.watchWithin > 0 {
		end := time.Now().Add(c.watchWithin)
		for _, g := range missing {
			left := max(time.Until(end).Round(time.Second), time.Second)
			if _, err := c.kubectl(region, ctx, nil, "-n", ownershipStatusNS, "wait", "configmap/"+watchRecordName,
				"--for=jsonpath={.data."+g.Group+"}", "--timeout="+left.String()); err != nil {
				return fmt.Errorf("%s: %w", strings.Join(faults, "; "), err)
			}
		}
		if faults, _, err = c.watchFaults(ctx, region, clouds, ev); err != nil {
			return err
		}
	}
	if len(faults) > 0 {
		return errors.New(strings.Join(faults, "; "))
	}
	return nil
}

// watchFaults reads the record once: what is wrong with it, and the clouds it
// has no entry of.
func (c ownershipCheck) watchFaults(ctx context.Context, region kube.Region, clouds []cloudGroup, ev Evidence) (faults []string, missing []cloudGroup, err error) {
	cm, err := c.get(ctx, region, "-n", ownershipStatusNS, "get", "configmap", watchRecordName, "-o", "json")
	if err != nil {
		return nil, nil, err
	}
	for _, g := range clouds {
		raw := cm.Str("data", g.Group)
		ev[g.Group] = raw
		if raw == "" {
			missing = append(missing, g)
			faults = append(faults, g.watched()+": no plan of it is recorded")
		} else if why := g.watchFault(raw, time.Now()); why != "" {
			faults = append(faults, g.watched()+": "+why)
		}
	}
	return faults, missing, nil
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
