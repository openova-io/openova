package bootstrapkit

// The database operator's replicas (CTL-827): kit slot 16 hands the kit key
// CNPG_OPERATOR_REPLICAS to bp-cnpg. The slot is substituted as Flux does and
// the chart rendered with the result: two replicas, never on one machine,
// where the provider module writes 2; one replica without the key.
//
// The first boot has one machine for a while. The second replica then waits
// for the second machine, and the release must be Ready without it: the
// helm-controller waits with kstatus, which wants every replica available, so
// slot 16 states its own reading of a Deployment. Both halves are judged here.

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// cnpgPlaces says how many of the replicas get a machine when the scheduler
// knows these machines, all empty: the filter of a hard topology spread
// constraint (kube-scheduler, podtopologyspread), where the smallest count is
// zero as long as fewer machines than minDomains are known.
func cnpgPlaces(spread map[string]any, replicas, machines int) int {
	maxSkew, _ := spread["maxSkew"].(float64)
	minDomains, ok := spread["minDomains"].(float64)
	if !ok {
		minDomains = 1
	}
	on := make([]int, machines)
	placed := 0
	for range replicas {
		least := 0
		if machines >= int(minDomains) {
			least = on[0]
			for _, n := range on {
				least = min(least, n)
			}
		}
		for m := range on {
			if on[m]+1-least <= int(maxSkew) {
				on[m]++
				placed++
				break
			}
		}
	}
	return placed
}

func TestDatabaseOperatorReplicasCTL827(t *testing.T) {
	helmBin, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm is not on the PATH")
	}
	root := repoRoot(t)
	text, err := os.ReadFile(filepath.Clean(filepath.Join(root, "clusters/_template/bootstrap-kit/16-cnpg.yaml")))
	if err != nil {
		t.Fatal(err)
	}
	chart := filepath.Join(root, "platform/cnpg/chart")
	ensureChartDeps(t, helmBin, chart)
	for _, c := range []struct {
		name string
		vars map[string]string
		want int
	}{
		{"no key", map[string]string{}, 1},
		{"a single machine", map[string]string{"CNPG_OPERATOR_REPLICAS": "1"}, 1},
		{"two machines", map[string]string{"CNPG_OPERATOR_REPLICAS": "2"}, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			docs, msg := mpeRender(t, helmBin, chart, mpeSlot(t, string(text), c.vars))
			if msg != "" {
				t.Fatal(msg)
			}
			seen := 0
			for _, d := range docs {
				if d["kind"] != "Deployment" {
					continue
				}
				// The slot's reading holds for every Deployment of the release.
				if name := mpeGet(d, "spec", "template", "metadata", "labels", "app.kubernetes.io/name"); name != "cloudnative-pg" {
					t.Errorf("a second Deployment (%v): slot 16's healthCheckExprs would judge it too", name)
					continue
				}
				seen++
				if got := mpeGet(d, "spec", "replicas"); got != float64(c.want) {
					t.Errorf("replicas %v, want %v", got, c.want)
				}
				spread, _ := mpeGet(d, "spec", "template", "spec", "topologySpreadConstraints", 0).(map[string]any)
				if key, when := spread["topologyKey"], spread["whenUnsatisfiable"]; key != "kubernetes.io/hostname" || when != "DoNotSchedule" {
					t.Errorf("spread %v %v: two replicas may stand on one machine", key, when)
				}
				if got := cnpgPlaces(spread, c.want, 1); got != 1 {
					t.Errorf("while one machine is known %d replicas stand on it, want 1", got)
				}
				if got := cnpgPlaces(spread, c.want, 2); got != c.want {
					t.Errorf("with two machines %d replicas have a place, want %d", got, c.want)
				}
			}
			if seen != 1 {
				t.Fatalf("%d operator Deployments, want 1", seen)
			}
		})
	}
}

// TestDatabaseOperatorWaitCTL827 judges states of the operator's Deployment
// with the expressions slot 16 hands the helm-controller.
func TestDatabaseOperatorWaitCTL827(t *testing.T) {
	hr := pgwRelease(t, "16-cnpg.yaml", "primary")
	for _, p := range pgwKeepsWait(hr) {
		t.Error(p)
	}
	checks, err := pgwChecks(hr)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range checks {
		found = found || c.group == "apps" && c.kind == "Deployment"
	}
	if !found {
		t.Fatal("slot 16 has no healthCheckExprs entry for a Deployment: kstatus waits for every replica, " +
			"so one that waits for the second machine holds the install until it times out")
	}

	status := func(observed, replicas, updated, available int) map[string]any {
		st := map[string]any{"observedGeneration": observed}
		// The API server leaves a zero out.
		for k, v := range map[string]int{"replicas": replicas, "updatedReplicas": updated, "availableReplicas": available} {
			if v != 0 {
				st[k] = v
			}
		}
		return st
	}
	for _, c := range []struct {
		name  string
		st    map[string]any
		ready bool
	}{
		{"nothing observed yet", map[string]any{}, false},
		{"one replica, not available", status(2, 1, 1, 0), false},
		{"one replica, available", status(2, 1, 1, 1), true},
		{"two replicas, none available", status(2, 2, 2, 0), false},
		{"two replicas, one waits for its machine", status(2, 2, 2, 1), true},
		{"two replicas, both available", status(2, 2, 2, 2), true},
		{"the last revision's state", status(1, 2, 2, 2), false},
		{"upgrade: only the old revision is available", status(2, 3, 2, 1), false},
		{"upgrade: the old one and one of the new", status(2, 3, 2, 2), true},
		{"upgrade of one: only the old one is available", status(2, 2, 1, 1), false},
		{"upgrade of one: the new one is available too", status(2, 2, 1, 2), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			obj := map[string]any{
				"apiVersion": "apps/v1",
				"kind":       "Deployment",
				"metadata":   map[string]any{"name": "bp-cnpg-cloudnative-pg", "generation": 2},
				"status":     c.st,
			}
			if got := pgwVerdict(checks, obj); (got == "Current") != c.ready || got != "Current" && got != "InProgress" {
				t.Errorf("the wait reads %s, want ready=%v", got, c.ready)
			}
		})
	}
}
