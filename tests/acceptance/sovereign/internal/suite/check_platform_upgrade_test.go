package suite

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
)

// platformUpgradeJob is the CronJob release-sync of slot 06c as the cluster
// serves it after one successful run, changed by edit.
func platformUpgradeJob(edit func(spec, status obj)) string {
	container := obj{"name": "release-sync", "image": "ghcr.io/openova-io/openova/sovereign-ops:1a2b3c4", "args": []any{"release-sync"}}
	spec := obj{"schedule": "0 3 * * *", "concurrencyPolicy": "Forbid", "suspend": false,
		"jobTemplate": obj{"spec": obj{"template": obj{"spec": obj{"containers": []obj{container}}}}}}
	status := obj{"lastScheduleTime": "2026-12-01T03:00:00Z", "lastSuccessfulTime": "2026-12-01T03:04:10Z"}
	if edit != nil {
		edit(spec, status)
	}
	other := obj{"metadata": kubeMeta("flux-system", "mirror-resync"), "spec": obj{"schedule": "0 * * * *", "concurrencyPolicy": "Allow"}}
	return kubeList(other, obj{"metadata": kubeMeta("flux-system", "release-sync"), "spec": spec, "status": status})
}

// platformUpgradeMaps is the ConfigMap list of flux-system of one region:
// sovereign-variables, and sovereign-release with version unless version is
// "-".
func platformUpgradeMaps(version string) string {
	items := []obj{{"metadata": kubeMeta("flux-system", "sovereign-variables"), "data": obj{"RELEASE_CHANNEL": "stable", "RELEASE_AUTO": "true"}}}
	if version != "-" {
		items = append(items, obj{"metadata": kubeMeta("flux-system", "sovereign-release"),
			"data": obj{"RELEASE_VERSION": version, "RELEASE_RUNNING_VERSION": version}})
	}
	return kubeList(items...)
}

func init() {
	scenario := func(change map[string]string) map[string]string {
		s := map[string]string{
			"* cronjobs flux-system":   platformUpgradeJob(nil),
			"* configmaps flux-system": platformUpgradeMaps("1.4.0"),
		}
		for k, v := range change {
			if v == "" {
				delete(s, k)
			} else {
				s[k] = v
			}
		}
		return s
	}
	job := func(edit func(spec, status obj)) map[string]string {
		return scenario(map[string]string{"b cronjobs flux-system": platformUpgradeJob(edit)})
	}
	fakeAnswers["platform-upgrade"] = scenario(nil)
	fakeAnswers["platform-upgrade-running"] = job(func(_, status obj) {
		status["lastScheduleTime"] = "2026-12-02T03:00:00Z"
		status["active"] = []obj{{"kind": "Job", "namespace": "flux-system", "name": "release-sync-29411280"}}
	})
	fakeAnswers["platform-upgrade-no-cronjob"] = scenario(map[string]string{"b cronjobs flux-system": kubeList()})
	fakeAnswers["platform-upgrade-unreachable"] = scenario(map[string]string{"* cronjobs flux-system": "", "a cronjobs flux-system": platformUpgradeJob(nil)})
	fakeAnswers["platform-upgrade-suspended"] = job(func(spec, _ obj) { spec["suspend"] = true })
	fakeAnswers["platform-upgrade-no-schedule"] = job(func(spec, _ obj) { delete(spec, "schedule") })
	fakeAnswers["platform-upgrade-allow"] = job(func(spec, _ obj) { spec["concurrencyPolicy"] = "Allow" })
	fakeAnswers["platform-upgrade-no-policy"] = job(func(spec, _ obj) { delete(spec, "concurrencyPolicy") })
	fakeAnswers["platform-upgrade-args"] = job(func(spec, _ obj) {
		spec["jobTemplate"] = obj{"spec": obj{"template": obj{"spec": obj{"containers": []obj{
			{"name": "release-sync", "args": []any{"release-sync", "--dry-run"}}}}}}}
	})
	fakeAnswers["platform-upgrade-no-container"] = job(func(spec, _ obj) {
		spec["jobTemplate"] = obj{"spec": obj{"template": obj{"spec": obj{"containers": []obj{{"name": "copy", "args": []any{"release-sync"}}}}}}}
	})
	fakeAnswers["platform-upgrade-never-ran"] = job(func(_, status obj) { delete(status, "lastSuccessfulTime") })
	fakeAnswers["platform-upgrade-last-failed"] = job(func(_, status obj) { status["lastScheduleTime"] = "2026-12-02T03:00:00Z" })
	fakeAnswers["platform-upgrade-bad-time"] = job(func(_, status obj) { status["lastSuccessfulTime"] = "yesterday" })
	fakeAnswers["platform-upgrade-bad-schedule-time"] = job(func(_, status obj) { status["lastScheduleTime"] = "at three" })
	fakeAnswers["platform-upgrade-no-release"] = scenario(map[string]string{"a configmaps flux-system": platformUpgradeMaps("-")})
	fakeAnswers["platform-upgrade-empty-release"] = scenario(map[string]string{"a configmaps flux-system": platformUpgradeMaps(" ")})
	fakeAnswers["platform-upgrade-differ"] = scenario(map[string]string{"b configmaps flux-system": platformUpgradeMaps("1.3.2")})
}

func TestPlatformUpgradeCheck(t *testing.T) {
	if _, ok := registry[platformUpgradeID]; !ok || platformUpgradeID != "SOV-G12" {
		t.Fatalf("check %s is not registered", platformUpgradeID)
	}
	const unread = "the release of the regions [region-b] was not read, so it is not compared"
	for name, c := range map[string]struct {
		scenario string
		want     []string // the errors of the failed steps, in order; none = PASS
	}{
		"each region syncs and runs one release": {"platform-upgrade", nil},
		"a run is active after the last success": {"platform-upgrade-running", nil},
		"a region has no CronJob":                {"platform-upgrade-no-cronjob", []string{"region region-b has no CronJob flux-system/release-sync", unread}},
		"a region cannot be read": {"platform-upgrade-unreachable", []string{
			`scenario platform-upgrade-unreachable cannot reach "b" for "cronjobs"`, unread}},
		"the CronJob is suspended":           {"platform-upgrade-suspended", []string{"region region-b: the CronJob is suspended", unread}},
		"the CronJob has no schedule":        {"platform-upgrade-no-schedule", []string{"region region-b: the CronJob has no schedule", unread}},
		"two runs may overlap":               {"platform-upgrade-allow", []string{`concurrencyPolicy is "Allow", want Forbid`, unread}},
		"the policy is not set":              {"platform-upgrade-no-policy", []string{`concurrencyPolicy is "", want Forbid`, unread}},
		"the container runs another way":     {"platform-upgrade-args", []string{"the container runs with the arguments [release-sync --dry-run], want [release-sync]", unread}},
		"the container is missing":           {"platform-upgrade-no-container", []string{"the CronJob has no container release-sync", unread}},
		"the CronJob never completed":        {"platform-upgrade-never-ran", []string{"region region-b: the CronJob has never completed a run", unread}},
		"the last scheduled run failed":      {"platform-upgrade-last-failed", []string{"the run scheduled at 2026-12-02T03:00:00Z ended without success; the last success was at 2026-12-01T03:04:10Z", unread}},
		"the time of success is no time":     {"platform-upgrade-bad-time", []string{`lastSuccessfulTime "yesterday" is no time`, unread}},
		"the scheduled time is no time":      {"platform-upgrade-bad-schedule-time", []string{`lastScheduleTime "at three" is no time`, unread}},
		"the kit wrote no running release":   {"platform-upgrade-no-release", []string{"region region-a: no ConfigMap flux-system/sovereign-release: the kit wrote no running release", "the release of the regions [region-a] was not read"}},
		"the running release is empty":       {"platform-upgrade-empty-release", []string{"region region-a: sovereign-release holds no RELEASE_RUNNING_VERSION", "the release of the regions [region-a] was not read"}},
		"the regions run different releases": {"platform-upgrade-differ", []string{"the regions run different releases [1.3.2 1.4.0]"}},
	} {
		r := runCheck(t, c.scenario, platformUpgradeCheck{}, &CheckContext{})
		got := failedSteps(r)
		if len(got) != len(c.want) {
			t.Errorf("%s: want the failed steps %q, got %q", name, c.want, got)
			continue
		}
		for i, want := range c.want {
			if !strings.Contains(got[i], want) {
				t.Errorf("%s: failed step %d is %q, want it to contain %q", name, i+1, got[i], want)
			}
		}
		status := r.run.Checks[0].Status
		if (len(c.want) == 0) != (status == Pass) {
			t.Errorf("%s: the check is %s with the failed steps %q", name, status, got)
		}
	}

	r := runCheck(t, "platform-upgrade", platformUpgradeCheck{}, &CheckContext{})
	if len(r.run.Steps) != 3 || r.run.Steps[0].ID != "SOV-G12.1" || r.run.Steps[1].ID != "SOV-G12.2" || r.run.Steps[2].ID != "SOV-G12.3" {
		t.Fatalf("want the steps SOV-G12.1 to SOV-G12.3, got %+v", r.run.Steps)
	}
	for i, wants := range [][]string{
		{`"running":"1.4.0"`, `"concurrencyPolicy":"Forbid"`, `"schedule":"0 3 * * *"`, `"args":["release-sync"]`, `"lastSuccessfulTime":"2026-12-01T03:04:10Z"`},
		{`"running":{"region-a":"1.4.0","region-b":"1.4.0"}`},
	} {
		b, err := json.Marshal(r.run.Steps[i*2].Evidence)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range wants {
			if !strings.Contains(string(b), want) {
				t.Errorf("the evidence of %s lacks %s: %s", r.run.Steps[i*2].ID, want, b)
			}
		}
	}

	none := &runner{out: io.Discard, run: &Run{Mode: "run"}}
	none.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(platformUpgradeID, StateExpectedFail)}}, []Check{platformUpgradeCheck{}}, &CheckContext{}, true)
	if got := failedSteps(none); len(got) != 1 || got[0] != "the run names no region" {
		t.Errorf("a run without a region: want the one failure %q, got %q", "the run names no region", got)
	}
}
