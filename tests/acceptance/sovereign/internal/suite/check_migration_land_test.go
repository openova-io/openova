package suite

import (
	"sort"
	"strings"
	"testing"
)

func TestMigrationLand_LandsRollsBackAcceptsAndRefusesAForeignModule(t *testing.T) {
	c := newMigrationCluster()
	r := runMigration(t, migrationLandCheck{env: c.env()}, migrationRepo)
	if f := failedSteps(r); len(f) != 0 {
		t.Fatalf("failed steps: %v", f)
	}
	got := migrationSteps(r)
	for _, id := range []string{"MIG-G02.1", "MIG-G02.2", "MIG-G02.3", "MIG-G02.4", "MIG-G02.5", "MIG-G02.6", "MIG-G02.end-pool", "MIG-G02.end-" + migrationRelease} {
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
	if workspaces := c.createdOf(resWorkspace); len(workspaces) != 0 {
		t.Errorf("the foreign Workspace was written: %v", workspaces)
	}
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
		{"the machine never answers", func(c *migrationCluster) { c.unreachable = true }, "MIG-G02.3",
			"the machine answers on 10.0.0.41:22: not reached within 5m0s; last state: dial tcp 10.0.0.41:22: connect: connection refused", "MIG-G02.4", []string{"MIG-G02.6"}},
		{"the rollback keeps the volume", func(c *migrationCluster) { c.keepVolume = true }, "MIG-G02.4", "still present: persistentvolume/pvc-", "", []string{"MIG-G02.3", "MIG-G02.5", "MIG-G02.6"}},
		{"the accepted Migration keeps its Workspace", func(c *migrationCluster) { c.keepWorkspace = true }, "MIG-G02.5", "the accepted Migration keeps Workspaces [landing-", "", []string{"MIG-G02.4", "MIG-G02.6"}},
		{"the accepted machine goes down", func(c *migrationCluster) { c.downAfterAccept = true }, "MIG-G02.5", "the accepted machine no longer answers on 10.0.0.42:22", "", []string{"MIG-G02.4", "MIG-G02.6"}},
		{"the foreign module is admitted", func(c *migrationCluster) { c.admitForeign = true }, "MIG-G02.6", "was admitted in " + migrationNS, "", []string{"MIG-G02.5"}},
		{"the foreign module is refused for another reason", func(c *migrationCluster) {
			c.refusal = `Error from server (Forbidden): workspaces.opentofu.m.upbound.io is forbidden`
		}, "MIG-G02.6", "refused for another reason", "", []string{"MIG-G02.5"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newMigrationCluster()
			tc.set(c)
			r := runMigration(t, migrationLandCheck{env: c.env()}, migrationRepo)
			got := migrationSteps(r)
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
