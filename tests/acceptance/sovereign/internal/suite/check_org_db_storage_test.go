package suite

import (
	"maps"
	"strings"
	"testing"
)

// Fixtures of check CLD-G09. The check reads only the storage class of a region
// from the cluster; the volumes are the evidence of step J1.4.

func orgDBVariables(class string) string {
	data := obj{"PROVIDER": "local"}
	if class != "" {
		data[orgDBClassKey] = class
	}
	return kubeList(obj{"metadata": kubeMeta("flux-system", "sovereign-variables"), "data": data})
}

func init() {
	fakeAnswers["org-db-good"] = map[string]string{
		"a configmaps flux-system": orgDBVariables("durable-ssd"),
		"b configmaps flux-system": orgDBVariables("durable-ssd"),
		"w configmaps flux-system": orgDBVariables("disk"),
	}
	fakeAnswers["org-db-no-variable"] = maps.Clone(fakeAnswers["org-db-good"])
	fakeAnswers["org-db-no-variable"]["b configmaps flux-system"] = orgDBVariables("")
}

// j14 is a step J1.4 that recorded the given volumes per region id.
func j14(status string, volumes any) *Step {
	return &Step{Journey: "J1", ID: "J1.4", Status: status, Evidence: Evidence{dbVolumesKey: volumes}}
}

// j14Unread is a passed step J1.4 that could not read some volume lists.
func j14Unread(volumes, unread any) *Step {
	s := j14(Pass, volumes)
	s.Evidence[dbVolumesKey+"_unread"] = unread
	return s
}

// orgDBSteps returns the steps of the check with their status, and the errors
// of the failed ones.
func orgDBSteps(r *runner) (steps string, failed []string) {
	ids := []string{}
	for _, s := range r.run.Steps {
		if s.Journey != orgDBStorageID {
			continue
		}
		ids = append(ids, s.ID+" "+s.Status)
		if s.Status == Fail {
			failed = append(failed, s.Error)
		}
	}
	return strings.Join(ids, ", "), failed
}

const orgDBGoodLine = "acme/accept-db-1 Bound durable-ssd"

func TestOrgDBStorageCheck(t *testing.T) {
	for name, volumes := range map[string]any{
		"in memory": map[string][]string{"region-a": {orgDBGoodLine, "acme/accept-db-2 Bound durable-ssd"}, "region-b": {orgDBGoodLine}},
		// The form of a record read back from JSON.
		"from JSON": map[string]any{"region-a": []any{orgDBGoodLine}, "region-b": []any{orgDBGoodLine}},
	} {
		r := runCheck(t, "org-db-good", orgDBStorageCheck{}, &CheckContext{RunIn: RunInCloud}, j14(Pass, volumes))
		steps, failed := orgDBSteps(r)
		if want := "CLD-G09.1 PASS, CLD-G09.2 PASS, CLD-G09.3 PASS"; steps != want {
			t.Errorf("%s: steps %s, failing with %q; want %s", name, steps, failed, want)
		}
	}
}

// No part of the check passes because it found nothing, and each fault fails
// exactly the step that measures it.
func TestOrgDBStorageCheckFails(t *testing.T) {
	both := func(a, b string) *Step {
		return j14(Pass, map[string][]string{"region-a": {a}, "region-b": {b}})
	}
	good := map[string][]string{"region-a": {orgDBGoodLine}, "region-b": {orgDBGoodLine}}
	const (
		nothing = "no passed step J1.4 recorded a database volume, so nothing was measured"
		unread  = "step J1.4 could not read 1 volume lists, so they were not measured: region-b/acme: refused"
	)
	for name, tc := range map[string]struct {
		scenario string
		prior    []*Step
		want     string
	}{
		"wrong class":    {"org-db-good", []*Step{both(orgDBGoodLine, "acme/accept-db-1 Bound hdd-cold")}, "acme/accept-db-1 Bound hdd-cold"},
		"no class field": {"org-db-good", []*Step{both("acme/accept-db-1 Bound ", orgDBGoodLine)}, "acme/accept-db-1 Bound "},
		"not Bound":      {"org-db-good", []*Step{both("acme/accept-db-1 Pending durable-ssd", orgDBGoodLine)}, "acme/accept-db-1 Pending durable-ssd"},
		"no class in the variables of a region": {"org-db-no-variable", []*Step{both(orgDBGoodLine, orgDBGoodLine)},
			"have no value for SOVEREIGN_CNPG_STORAGE_CLASS"},
		"a region without a volume": {"org-db-good", []*Step{j14(Pass, map[string][]string{"region-a": {orgDBGoodLine}})},
			"step J1.4 recorded no database volume in region region-b, so nothing was measured there"},
		"an unread list":           {"org-db-good", []*Step{j14Unread(good, []string{"region-b/acme: refused"})}, unread},
		"an unread list from JSON": {"org-db-good", []*Step{j14Unread(good, []any{"region-b/acme: refused"})}, unread},
		"no step J1.4":             {"org-db-good", nil, nothing},
		"J1.4 failed":              {"org-db-good", []*Step{j14(Fail, good)}, nothing},
		"J1.4 recorded no volume":  {"org-db-good", []*Step{j14(Pass, map[string][]string{"region-a": {}})}, nothing},
	} {
		r := runCheck(t, tc.scenario, orgDBStorageCheck{}, &CheckContext{RunIn: RunInCloud}, tc.prior...)
		if _, failed := orgDBSteps(r); len(failed) != 1 || !strings.Contains(failed[0], tc.want) {
			t.Errorf("%s: want exactly one failed step that says %q, got %q", name, tc.want, failed)
		}
		if res := r.run.Checks[0]; res.Status != Fail {
			t.Errorf("%s: the check is %s, want FAIL", name, res.Status)
		}
	}
}

// A run with a workload region orders its Application there alone, so the check
// judges that region and no other.
func TestOrgDBStorageCheckWorkloadRegion(t *testing.T) {
	for name, tc := range map[string]struct {
		volumes map[string][]string
		want    string
	}{
		"the volume is there":     {map[string][]string{workloadID: {"acme/accept-db-1 Bound disk"}}, "CLD-G09.1 PASS, CLD-G09.2 PASS"},
		"the volume is elsewhere": {map[string][]string{"region-a": {orgDBGoodLine}}, "CLD-G09.1 PASS, CLD-G09.2 FAIL"},
	} {
		cc := &CheckContext{RunIn: RunInCloud, Workload: managedWorkload(t)}
		r := runCheck(t, "org-db-good", orgDBStorageCheck{}, cc, j14(Pass, tc.volumes))
		if steps, failed := orgDBSteps(r); steps != tc.want {
			t.Errorf("%s: steps %s, failing with %q; want %s", name, steps, failed, tc.want)
		}
	}
}
