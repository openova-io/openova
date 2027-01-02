package suite

import (
	"sort"
	"strings"
	"testing"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

func TestMigrationLand_LandsRollsBackAcceptsAndRefusesAForeignModule(t *testing.T) {
	c := newMigrationCluster()
	r := runMigration(t, migrationLandCheck{env: c.env()}, migrationRepo)
	if f := failedSteps(r); len(f) != 0 {
		t.Fatalf("failed steps: %v", f)
	}
	got := migrationSteps(r)
	for _, id := range []string{"MIG-G02.1", "MIG-G02.2", "MIG-G02.3", "MIG-G02.4", "MIG-G02.5", "MIG-G02.6", "MIG-G02.end-pool", "MIG-G02.end-" + migrationRelease, "MIG-G02.end-" + migrationKinds} {
		if got[id] != string(Pass) {
			t.Errorf("step %s: %q", id, got[id])
		}
	}
	if left := c.leftBehind(); len(left) != 0 {
		t.Errorf("the run left behind %v", left)
	}
	migrations := c.createdOf(resMigration)
	if len(migrations) != 2 {
		t.Fatalf("created %d Migrations, want one rolled back and one accepted", len(migrations))
	}
	for _, m := range migrations {
		if m.Get("spec", "cutover") == nil {
			t.Errorf("Migration %s was started with no cutover time", m.Name())
		}
	}
	dialled := map[string]bool{}
	for _, d := range c.dials {
		dialled[d] = true
	}
	var addresses []string
	for a := range dialled {
		addresses = append(addresses, a)
	}
	sort.Strings(addresses)
	if strings.Join(addresses, ",") != "10.0.0.41:22,10.0.0.42:22" {
		t.Errorf("dialled %v, want the port 22 of both landed machines", addresses)
	}
	calls := strings.Join(c.calls, "\n")
	for _, want := range []string{`"rollback": {"requested": true`, `{"spec": {"accept": true}}`} {
		if !strings.Contains(calls, want) {
			t.Errorf("no call carried %s: %v", want, c.calls)
		}
	}
	if end := migrationStepWithPrefix(got, migrationLandID+".end-adopt-"); got[end] != string(Pass) {
		t.Errorf("the run-end destroy of the accepted machine: step %q: %q", end, got[end])
	}
	var adopting []kube.Object
	for _, w := range c.createdOf(resWorkspace) {
		if w.Str("spec", "forProvider", "module") == migrationForeignModule {
			t.Errorf("the foreign Workspace was written: %v", w)
			continue
		}
		adopting = append(adopting, w)
	}
	if len(adopting) != 1 {
		t.Fatalf("created %d Workspaces that adopt the accepted machine, want one", len(adopting))
	}
	w := adopting[0]
	list := w.Objects("spec", "forProvider", "vars")
	vars := map[string]string{}
	for _, v := range list {
		vars[v.Str("key")] = v.Str("value")
	}
	accepted := migrations[0].Name() // the names sort accept- before land-
	if !strings.HasPrefix(accepted, "accept-") || vars[migrationAdoptVar] != "vm-"+accepted || vars["machine_name"] != migrationVM || len(list) != 3 {
		t.Errorf("the Workspace %s does not adopt the server of %s with the landing variables: %v", w.Name(), accepted, vars)
	}
	if w.Str("spec", "forProvider", "module") != migrationLandingModule || w.Str("spec", "forProvider", "source") != "Remote" ||
		len(w.Objects("spec", "forProvider", "varFiles")) != 1 || w.Str("spec", "providerConfigRef", "name") != "vm-migration-landing" {
		t.Errorf("the Workspace %s is not the landing module with its variable file and provider: %v", w.Name(), w)
	}
	if w.Get("metadata", "labels") != nil {
		t.Errorf("the Workspace %s carries labels a landing Workspace of the controller has: %v", w.Name(), w.Get("metadata", "labels"))
	}
}

// migrationStepWithPrefix is the id of the step of a run that starts with
// prefix, "" when there is none.
func migrationStepWithPrefix(steps map[string]string, prefix string) string {
	for id := range steps {
		if strings.HasPrefix(id, prefix) {
			return id
		}
	}
	return ""
}

func TestMigrationLand_FailuresNameTheirCauseAndCleanUp(t *testing.T) {
	for _, tc := range []struct {
		name     string
		set      func(c *migrationCluster)
		step     string
		want     string
		notAfter string // a step that must not run
		passes   []string
	}{
		{"the machine fails", func(c *migrationCluster) { c.machine = "failed" }, "MIG-G02.3", "SourceNotDescribable", "MIG-G02.4", []string{"MIG-G02.6"}},
		{"the landing stops at the port", func(c *migrationCluster) { c.stage = "port" }, "MIG-G02.3", `at landing stage "port", want server`, "MIG-G02.5", []string{"MIG-G02.6"}},
		{"the machine records no address", func(c *migrationCluster) { c.noPortIP = true }, "MIG-G02.3", "records no port address", "MIG-G02.4", []string{"MIG-G02.6"}},
		{"the landed Migration has no Workspace", func(c *migrationCluster) { c.landings = -1 }, "MIG-G02.3", "has 0 Workspaces, want one", "MIG-G02.4", []string{"MIG-G02.6"}},
		{"the landed Migration has two Workspaces", func(c *migrationCluster) { c.landings = 2 }, "MIG-G02.3", "has 2 Workspaces, want one", "MIG-G02.4", []string{"MIG-G02.6"}},
		{"the landing Workspace is not Ready", func(c *migrationCluster) { c.landingNotReady = true }, "MIG-G02.3", "is not Ready: Ready=False", "MIG-G02.4", []string{"MIG-G02.6"}},
		{"the landed machine records no claim or volume", func(c *migrationCluster) { c.disks = []any{obj{"volumeId": "local-disk"}} }, "MIG-G02.4",
			"recorded no claim or volume to see removed", "", []string{"MIG-G02.3", "MIG-G02.5", "MIG-G02.6"}},
		{"the machine never answers", func(c *migrationCluster) { c.unreachable = true }, "MIG-G02.3",
			"the machine answers on 10.0.0.41:22: not reached within 5m0s; last state: dial tcp 10.0.0.41:22: connect: connection refused", "MIG-G02.4", []string{"MIG-G02.6"}},
		{"the rollback keeps the volume", func(c *migrationCluster) { c.keepVolume = true }, "MIG-G02.4", "still present: persistentvolume/pvc-", "", []string{"MIG-G02.3", "MIG-G02.5", "MIG-G02.6"}},
		{"the accepted Migration keeps its Workspace", func(c *migrationCluster) { c.keepWorkspace = true }, "MIG-G02.5", "the accepted Migration keeps Workspaces [landing-", "", []string{"MIG-G02.4", "MIG-G02.6"}},
		{"the accepted machine goes down", func(c *migrationCluster) { c.downAfterAccept = true }, "MIG-G02.5", "the accepted machine no longer answers on 10.0.0.42:22", "", []string{"MIG-G02.4", "MIG-G02.6"}},
		{"the foreign module is admitted", func(c *migrationCluster) { c.admitForeign = true }, "MIG-G02.6", "was admitted in " + migrationNS, "", []string{"MIG-G02.5"}},
		{"the foreign module is refused for another reason", func(c *migrationCluster) {
			c.refusal = `Error from server (Forbidden): workspaces.opentofu.m.upbound.io is forbidden`
		}, "MIG-G02.6", "refused for another reason", "", []string{"MIG-G02.5"}},
		{"the accepted machine records no server id", func(c *migrationCluster) { c.noServerID = true }, "MIG-G02.end-adopt-",
			"the accepted Migration recorded no server id to adopt", "", []string{"MIG-G02.5", "MIG-G02.6"}},
		{"the adopting Workspace never gets Ready", func(c *migrationCluster) { c.notReady = resWorkspace }, "MIG-G02.end-adopt-",
			"adopts server vm-accept-", "", []string{"MIG-G02.5", "MIG-G02.6"}},
		{"a read of the adopting Workspace fails", func(c *migrationCluster) {
			c.fault = func(call string) string {
				if strings.HasPrefix(call, "get "+resWorkspace+" adopt-") {
					return "etcdserver: request timed out"
				}
				return ""
			}
		}, "MIG-G02.end-adopt-", "etcdserver: request timed out", "", []string{"MIG-G02.5", "MIG-G02.6"}},
		{"a read of the deleted adopting Workspace fails", func(c *migrationCluster) {
			deleted := false
			c.fault = func(call string) string {
				deleted = deleted || strings.HasPrefix(call, "delete "+resWorkspace+" adopt-")
				if deleted && strings.HasPrefix(call, "get "+resWorkspace+" adopt-") {
					return "etcdserver: leader changed"
				}
				return ""
			}
		}, "MIG-G02.end-adopt-", "etcdserver: leader changed", "", []string{"MIG-G02.5", "MIG-G02.6"}},
		{"the list of the landed Workspaces fails", func(c *migrationCluster) {
			c.fault = func(call string) string {
				if strings.HasPrefix(call, "get "+resWorkspace+" -o json -l") {
					return "etcdserver: request timed out"
				}
				return ""
			}
		}, "MIG-G02.3", "etcdserver: request timed out", "MIG-G02.4", []string{"MIG-G02.6"}},
		{"a list of the rolled-back Workspaces fails", func(c *migrationCluster) {
			rolled := false
			c.fault = func(call string) string {
				rolled = rolled || strings.Contains(call, `"rollback"`)
				if rolled && strings.HasPrefix(call, "get "+resWorkspace+" -o json -l") {
					rolled = false
					return "etcdserver: request timed out"
				}
				return ""
			}
		}, "MIG-G02.4", "etcdserver: request timed out", "", []string{"MIG-G02.3", "MIG-G02.5", "MIG-G02.6"}},
		{"a read of a rolled-back claim fails", func(c *migrationCluster) {
			rolled := false
			c.fault = func(call string) string {
				rolled = rolled || strings.Contains(call, `"rollback"`)
				if rolled && strings.HasPrefix(call, "get persistentvolumeclaim ") {
					rolled = false
					return "etcdserver: leader changed"
				}
				return ""
			}
		}, "MIG-G02.4", "etcdserver: leader changed", "", []string{"MIG-G02.3", "MIG-G02.5", "MIG-G02.6"}},
		{"the rollback keeps a claim", func(c *migrationCluster) {
			c.put("persistentvolumeclaim", migrationNS, obj{"metadata": obj{"name": "data-kept", "namespace": migrationNS}})
			c.disks = []any{obj{"claim": "data-kept"}}
		}, "MIG-G02.4", "still present: persistentvolumeclaim/data-kept", "", []string{"MIG-G02.3", "MIG-G02.5", "MIG-G02.6"}},
		{"the adopting Workspace cannot be written", func(c *migrationCluster) {
			accepted, creates := false, 0
			c.fault = func(call string) string {
				accepted = accepted || strings.Contains(call, `{"spec": {"accept": true}}`)
				if accepted && call == "create -f -" {
					// The first write after the accept is the foreign Workspace of
					// MIG-G02.6, the second the adopting one at the end of the run.
					if creates++; creates == 2 {
						return "Error from server (Forbidden): workspaces is forbidden"
					}
				}
				return ""
			}
		}, "MIG-G02.end-adopt-", "create Workspace adopt-", "", []string{"MIG-G02.5", "MIG-G02.6"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newMigrationCluster()
			tc.set(c)
			r := runMigration(t, migrationLandCheck{env: c.env()}, migrationRepo)
			got := migrationSteps(r)
			if strings.HasSuffix(tc.step, "-") {
				tc.step = migrationStepWithPrefix(got, tc.step)
			}
			if !strings.HasPrefix(got[tc.step], string(Fail)+": ") || !strings.Contains(got[tc.step], tc.want) {
				t.Errorf("step %s: %q, want a failure naming %q", tc.step, got[tc.step], tc.want)
			}
			if _, ran := got[tc.notAfter]; ran && tc.notAfter != "" {
				t.Errorf("step %s ran after the failure of %s", tc.notAfter, tc.step)
			}
			for _, id := range tc.passes {
				if got[id] != string(Pass) {
					t.Errorf("step %s: %q, want it to pass", id, got[id])
				}
			}
			if left := c.leftBehind(); len(left) != 0 {
				t.Errorf("the failed run left behind %v", left)
			}
		})
	}
}

// A Workspace that adopted the server and stays being deleted has not
// destroyed the machine: the run-end step fails after the full wait.
func TestMigrationLand_TheAdoptingWorkspaceMustBeGone(t *testing.T) {
	c := newMigrationCluster()
	c.lingers = "adopt-"
	r := runMigration(t, migrationLandCheck{env: c.env()}, migrationRepo)
	got := migrationSteps(r)
	end := migrationStepWithPrefix(got, migrationLandID+".end-adopt-")
	name := strings.TrimPrefix(end, migrationLandID+".end-")
	want := "are destroyed: not reached within 5m0s; last state: workspace/" + name + " is being deleted"
	if end == "" || !strings.HasPrefix(got[end], string(Fail)+": ") || !strings.Contains(got[end], want) {
		t.Errorf("step %q: %q, want a failure naming %q", end, got[end], want)
	}
	if got["MIG-G02.5"] != string(Pass) {
		t.Errorf("step MIG-G02.5: %q, want it to pass", got["MIG-G02.5"])
	}
}

// A removal the cluster refuses is named, and the object it could not remove
// is the one thing the run leaves.
func TestMigrationLand_ARefusedRemovalIsNamed(t *testing.T) {
	for _, tc := range []struct {
		name, prefix, step, want string
		admit                    bool
	}{
		{"the adopting Workspace", "adopt-", migrationLandID + ".end-adopt-", "remove Workspace adopt-", false},
		{"the admitted foreign Workspace", "foreign-", "MIG-G02.6", "was admitted, and removing it failed", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newMigrationCluster()
			c.admitForeign = tc.admit
			c.fault = func(call string) string {
				if strings.HasPrefix(call, "delete "+resWorkspace+" "+tc.prefix) {
					return "Error from server (Forbidden): the deletion is refused"
				}
				return ""
			}
			r := runMigration(t, migrationLandCheck{env: c.env()}, migrationRepo)
			got := migrationSteps(r)
			step := tc.step
			if strings.HasSuffix(step, "-") {
				step = migrationStepWithPrefix(got, step)
			}
			if !strings.HasPrefix(got[step], string(Fail)+": ") || !strings.Contains(got[step], tc.want) || !strings.Contains(got[step], "the deletion is refused") {
				t.Errorf("step %q: %q, want a failure naming %q and the refusal", step, got[step], tc.want)
			}
			if left := c.leftBehind(); len(left) != 1 || !strings.HasPrefix(left[0], migrationKey(resWorkspace, migrationNS, tc.prefix)) {
				t.Errorf("the run left behind %v, want only the Workspace %s... whose removal was refused", left, tc.prefix)
			}
		})
	}
}
