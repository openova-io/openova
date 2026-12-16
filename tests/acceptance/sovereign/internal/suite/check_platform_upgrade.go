package suite

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check SOV-G12, Platform upgrade: every region runs release-sync, the CronJob
// of slot 06c (core/cmd/sovereign-ops/internal/releasesync). From the CronJobs
// and ConfigMaps of flux-system, a region fails when:
//
//   - it has no CronJob release-sync, or it is suspended, has no schedule, is
//     not concurrencyPolicy Forbid, or its container release-sync does not run
//     with the arguments [release-sync];
//   - it never completed a run, or its last scheduled run ended without
//     success (lastScheduleTime after lastSuccessfulTime with no run active);
//   - the ConfigMap sovereign-release is absent or has no RELEASE_RUNNING_VERSION.
//
// A last step fails when the regions run different releases or one could not
// be read (never taken as equal). The check only runs `kubectl get`.
const platformUpgradeID = "SOV-G12"

const (
	platformUpgradeCronJob   = "release-sync"
	platformUpgradeConfigMap = "sovereign-release"
	platformUpgradeVersion   = "RELEASE_RUNNING_VERSION"
)

type platformUpgradeCheck struct{}

func init() { RegisterCheck(platformUpgradeCheck{}) }

func (platformUpgradeCheck) ID() string { return platformUpgradeID }

func (platformUpgradeCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	versions := map[string]string{}
	for i, region := range cc.Regions {
		rec.Step(platformUpgradeID+"."+strconv.Itoa(i+1), "region "+region.ID+" runs release-sync, closure first and the local tag last", func(ev Evidence) error {
			v, err := platformUpgradeRegion(ctx, region, ev)
			if err == nil {
				versions[region.ID] = v
			}
			return err
		})
	}
	rec.Step(platformUpgradeID+"."+strconv.Itoa(len(cc.Regions)+1), "every region runs the same release", func(ev Evidence) error {
		ev["running"] = versions
		var unread []string
		seen := map[string]bool{}
		for _, region := range cc.Regions {
			v, ok := versions[region.ID]
			if !ok {
				unread = append(unread, region.ID)
				continue
			}
			seen[v] = true
		}
		switch {
		case len(cc.Regions) == 0:
			return fmt.Errorf("the run names no region")
		case len(unread) > 0:
			return fmt.Errorf("the release of the regions [%s] was not read, so it is not compared", strings.Join(unread, " "))
		case len(seen) > 1:
			list := make([]string, 0, len(seen))
			for v := range seen {
				list = append(list, v)
			}
			sort.Strings(list)
			return fmt.Errorf("the regions run different releases [%s]", strings.Join(list, " "))
		}
		return nil
	})
	return nil
}

// platformUpgradeRegion checks the CronJob release-sync of one region and
// returns the release the region runs.
func platformUpgradeRegion(ctx context.Context, region kube.Region, ev Evidence) (string, error) {
	jobs, err := region.GetList(ctx, "cronjobs", "flux-system")
	if err != nil {
		return "", err
	}
	var job kube.Object
	for _, j := range jobs {
		if j.Name() == platformUpgradeCronJob {
			job = j
		}
	}
	if job == nil {
		return "", fmt.Errorf("region %s has no CronJob flux-system/%s", region.ID, platformUpgradeCronJob)
	}
	failures := []string{}
	seen := Evidence{"schedule": job.Str("spec", "schedule"), "concurrencyPolicy": job.Str("spec", "concurrencyPolicy"),
		"lastScheduleTime": job.Str("status", "lastScheduleTime"), "lastSuccessfulTime": job.Str("status", "lastSuccessfulTime")}
	ev["cronjob"] = seen
	if job.Get("spec", "suspend") == true {
		failures = append(failures, "the CronJob is suspended")
	}
	if strings.TrimSpace(job.Str("spec", "schedule")) == "" {
		failures = append(failures, "the CronJob has no schedule")
	}
	if p := job.Str("spec", "concurrencyPolicy"); p != "Forbid" {
		failures = append(failures, fmt.Sprintf("concurrencyPolicy is %q, want Forbid: two runs could move the tag at once", p))
	}
	var args any
	found := false
	for _, c := range job.Objects("spec", "jobTemplate", "spec", "template", "spec", "containers") {
		if c.Str("name") == platformUpgradeCronJob {
			args, found = c.Get("args"), true
		}
	}
	seen["args"] = args
	if !found {
		failures = append(failures, "the CronJob has no container "+platformUpgradeCronJob)
	} else if !reflect.DeepEqual(args, []any{"release-sync"}) {
		failures = append(failures, fmt.Sprintf("the container runs with the arguments %v, want [release-sync]", args))
	}
	if reason := platformUpgradeLastRun(job); reason != "" {
		failures = append(failures, reason)
	}

	maps, err := region.GetList(ctx, "configmaps", "flux-system")
	if err != nil {
		return "", err
	}
	version, present := "", false
	for _, m := range maps {
		if m.Name() == platformUpgradeConfigMap {
			version, present = strings.TrimSpace(sovereignObjectStrings(m.Get("data"))[platformUpgradeVersion]), true
		}
	}
	ev["running"] = version
	switch {
	case !present:
		failures = append(failures, "no ConfigMap flux-system/"+platformUpgradeConfigMap+": the kit wrote no running release")
	case version == "":
		failures = append(failures, platformUpgradeConfigMap+" holds no "+platformUpgradeVersion)
	}
	if len(failures) > 0 {
		return "", fmt.Errorf("region %s: %s", region.ID, strings.Join(failures, "; "))
	}
	return version, nil
}

// platformUpgradeLastRun returns why the runs of the CronJob do not show a
// completed last run, or "".
func platformUpgradeLastRun(job kube.Object) string {
	success := job.Str("status", "lastSuccessfulTime")
	if success == "" {
		return "the CronJob has never completed a run"
	}
	done, err := time.Parse(time.RFC3339, success)
	if err != nil {
		return fmt.Sprintf("lastSuccessfulTime %q is no time", success)
	}
	scheduled := job.Str("status", "lastScheduleTime")
	if scheduled == "" || len(job.Objects("status", "active")) > 0 {
		return ""
	}
	last, err := time.Parse(time.RFC3339, scheduled)
	if err != nil {
		return fmt.Sprintf("lastScheduleTime %q is no time", scheduled)
	}
	if last.After(done) {
		return fmt.Sprintf("the run scheduled at %s ended without success; the last success was at %s", scheduled, success)
	}
	return ""
}
