package bootstrapkit

// The shared database's releases do not wait on the Application that mirrors
// them.
//
// With bootstrapOwned.enabled and the Application API present, bp-postgres
// renders an Application (spec.bootstrap: true) that names the slot's own
// HelmRelease in spec.helmRelease. The application-controller installs nothing
// for it: it copies that HelmRelease's Ready condition into the Application's.
// During an upgrade the HelmRelease is not Ready, so the Application is not
// either; Flux 2.8 judges every object of a release with kstatus, so the
// upgrade waited on the Application, the Application on the upgrade, and the
// release timed out on "Application/shared-data/shared-pg status:
// 'InProgress'". The first install passes, because the Application API is not
// there yet and the chart renders no Application.
//
// Each slot gives spec.healthCheckExprs for the Application. The tests judge
// objects with it as the helm-controller does (pgwVerdict):
//
//	A1  the slot's own mirror is Current whatever it mirrors: no status yet,
//	    Ready Unknown (upgrade running), Ready False, Ready True.
//	A2  narrow: an Application that is not a mirror, or that mirrors another
//	    release, is waited on until it is Ready.
//	A3  the database is still waited on: the slot keeps Helm's wait, and a
//	    CNPG Cluster that is not Ready stays InProgress.
//	A4  on the render, the database pair not switched on: the primary holds
//	    exactly one Application, A1 holds for it, and the Cluster is in the
//	    same render. The secondary holds neither (SOV-649): an ordinary
//	    Cluster there would mint the authority the switch then replaces.
//
// The controller judges status.observedGeneration before any expression, so
// the mirror must also follow the generation; that half is in the
// application-controller (TestReconcile_BootstrapOwnedAdoption_FollowsTheGeneration).

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

const pgaAPI = "apps.openova.io/v1"

// pgaMirror is an Application of the chart's shape that mirrors one release.
func pgaMirror(name, namespace string) map[string]any {
	return map[string]any{
		"apiVersion": pgaAPI, "kind": "Application",
		"metadata": map[string]any{"name": "shared-pg", "namespace": "shared-data"},
		"spec":     map[string]any{"bootstrap": true, "helmRelease": map[string]any{"name": name, "namespace": namespace}},
	}
}

// pgaStates are the statuses the application-controller gives a mirror while
// its release is upgraded, after it failed and after it succeeded.
var pgaStates = []struct {
	what   string
	status map[string]any
}{
	{"before any status", nil},
	{"while the release is upgraded", pgwReady("Unknown", "BootstrapAdopted", "adopted bootstrap install (no Ready condition yet)")},
	{"after the release failed", pgwReady("False", "BootstrapAdopted", "adopted bootstrap install not Ready: upgrade failed")},
	{"after the release succeeded", pgwReady("True", "BootstrapAdopted", "adopted bootstrap install: upgrade succeeded")},
}

// pgaMirrorIsCurrent applies A1 to one Application.
func pgaMirrorIsCurrent(checks []pgwCheck, app map[string]any) []string {
	var out []string
	for _, s := range pgaStates {
		if got := pgwVerdict(checks, pgwWithStatus(app, s.status)); got != "Current" {
			out = append(out, fmt.Sprintf("A1 the release's own mirror, %s: the wait reads %s, want Current (the release waits on itself)", s.what, got))
		}
	}
	return out
}

// pgaStillWaits applies A2 and A3 to a slot's checks.
func pgaStillWaits(checks []pgwCheck) []string {
	var out []string
	installed := map[string]any{"apiVersion": pgaAPI, "kind": "Application",
		"metadata": map[string]any{"name": "other"}, "spec": map[string]any{"environmentRef": "other-prod"}}
	for what, app := range map[string]map[string]any{
		"an Application that is no mirror":                         installed,
		"the mirror of another release":                            pgaMirror("bp-another", "flux-system"),
		"the mirror of a release of the name in another namespace": pgaMirror("bp-postgres-shared", "another"),
	} {
		for _, s := range pgaStates {
			got := pgwVerdict(checks, pgwWithStatus(app, s.status))
			ready := s.what == "after the release succeeded"
			if (got == "Current") != ready {
				out = append(out, fmt.Sprintf("A2 %s, %s: the wait reads %s", what, s.what, got))
			}
		}
	}
	cluster := map[string]any{"apiVersion": "postgresql.cnpg.io/v1", "kind": "Cluster", "metadata": map[string]any{"name": "shared-pg"},
		"status": pgwReady("False", "ClusterIsNotReady", "Cluster Is Not Ready")}
	if got := pgwVerdict(checks, cluster); got != "InProgress" {
		out = append(out, fmt.Sprintf("A3 a CNPG Cluster that is not Ready: the wait reads %s, want InProgress", got))
	}
	return out
}

// pgaOwn is the HelmRelease's own name and namespace.
func pgaOwn(hr map[string]any) (string, string) {
	name, _ := ftbDig(hr, "metadata", "name").(string)
	ns, _ := ftbDig(hr, "metadata", "namespace").(string)
	return name, ns
}

// TestSharedPgApplicationWait_ExpressionsJudge applies A1 to A3 to each slot,
// for both sides, on objects of the chart's shape.
func TestSharedPgApplicationWait_ExpressionsJudge(t *testing.T) {
	for _, slot := range pgwSlots {
		for _, side := range []string{"primary", "secondary"} {
			hr := pgwRelease(t, slot, side)
			checks, err := pgwChecks(hr)
			if err != nil {
				t.Errorf("%s (%s): %v", slot, side, err)
				continue
			}
			found := append(pgwKeepsWait(hr), pgaMirrorIsCurrent(checks, pgaMirror(pgaOwn(hr)))...)
			for _, p := range append(found, pgaStillWaits(checks)...) {
				t.Errorf("%s (%s): %s", slot, side, p)
			}
		}
	}
}

// TestSharedPgApplicationWait_ExpressionsCanFail proves the judge is not
// vacuous: the shape before this repair breaks A1, and expressions that give
// up on every Application or on the database break A2 and A3.
func TestSharedPgApplicationWait_ExpressionsCanFail(t *testing.T) {
	if len(pgaMirrorIsCurrent(nil, pgaMirror("bp-postgres-shared", "flux-system"))) == 0 {
		t.Error("A1 holds without an expression: the judge cannot see the release that waits on itself")
	}
	if len(pgaStillWaits([]pgwCheck{{group: "apps.openova.io", kind: "Application", current: "true"}})) == 0 {
		t.Error("A2 does not see an expression that stops waiting on every Application")
	}
	if len(pgaStillWaits([]pgwCheck{{group: "postgresql.cnpg.io", kind: "Cluster", current: "true"}})) == 0 {
		t.Error("A3 does not see an expression that stops waiting on the database")
	}
}

// TestSharedPgApplicationWait_OnTheRender applies A4: it renders bp-postgres
// with each slot's values for both sides, the Application API present as on an
// upgrade.
func TestSharedPgApplicationWait_OnTheRender(t *testing.T) {
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	if _, err := exec.LookPath(helmBin); err != nil {
		t.Skipf("helm not on PATH (%v)", err)
	}
	dir := filepath.Join(repoRoot(t), "platform", "postgres", "chart")
	ftbChartDeps(t, helmBin, dir)
	for _, slot := range pgwSlots {
		for _, side := range []string{"primary", "secondary"} {
			hr := pgwRelease(t, slot, side)
			checks, err := pgwChecks(hr)
			if err != nil {
				t.Errorf("%s (%s): %v", slot, side, err)
				continue
			}
			docs, err := pgwRender(t, helmBin, dir, hr, pgaAPI)
			if err != nil {
				t.Errorf("%s (%s): %v", slot, side, err)
				continue
			}
			var apps, clusters int
			for _, d := range docs {
				switch {
				case d["kind"] == "Cluster" && d["apiVersion"] == "postgresql.cnpg.io/v1":
					clusters++
				case d["kind"] == "Application" && d["apiVersion"] == pgaAPI:
					apps++
					for _, p := range pgaMirrorIsCurrent(checks, d) {
						t.Errorf("%s (%s): %s", slot, side, p)
					}
				}
			}
			if side == "primary" && (apps != 1 || clusters == 0) {
				t.Errorf("%s (%s): %d Applications and %d Clusters rendered, want one and at least one", slot, side, apps, clusters)
			}
			if side == "secondary" && (apps != 0 || clusters != 0) {
				t.Errorf("%s (%s): %d Applications and %d Clusters rendered before the database pair is switched on, want none", slot, side, apps, clusters)
			}
			t.Logf("%s (%s): %d Applications, %d Clusters judged", slot, side, apps, clusters)
		}
	}
}
