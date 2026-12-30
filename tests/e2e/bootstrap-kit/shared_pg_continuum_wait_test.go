package bootstrapkit

// A database release does not wait on a Continuum nobody governs.
//
// Once the parent switches the database pair on, and until the region file
// brings the openova.topology contract, bp-postgres renders in the primary the
// Continuum dr-<instance> without spec.transition.repo. The
// continuum-controller moves only Git-delivered Applications (ADR-0015 D8); on
// any other Continuum it writes Ready Unknown, reason NotGitDelivered, and
// never anything else. Flux 2.8 judges every object of a release with kstatus,
// which reads that as InProgress, so the upgrade that builds the pair timed out
// on "Continuum/shared-data/dr-shared-pg status: 'InProgress'" and was rolled
// back to one instance. The contract that ends that render comes from the
// Sovereign's own Gitea, which dependsOn the first of these releases.
//
// Each slot gives spec.healthCheckExprs for the Continuum. The tests judge
// objects with it as the helm-controller does (pgwVerdict):
//
//	N1  a Continuum that names no Git region files is Current: before any
//	    status, and with the controller's NotGitDelivered.
//	N2  narrow: a Continuum that names its region files is waited on until it
//	    is Ready.
//	N3  on the render, the database pair switched on: the primary holds exactly
//	    one Continuum, N1 holds for it, and the Cluster of the same render is
//	    still waited on. The secondary holds none, and with the contract
//	    neither side holds one.
//	N4  every kit slot whose chart can render a Continuum either gives the
//	    expression or does not wait on its objects at all (disableWait).

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const pgcAPI = "dr.openova.io/v1"

// pgcNotGoverned is the status the continuum-controller writes on a Continuum
// without spec.transition.repo (controller.go, Reconcile and phaseFor).
var pgcNotGoverned = pgwReady("Unknown", "NotGitDelivered", "this Continuum names no Git region files (spec.transition.repo)")

// pgcContinuum is a Continuum with the given spec.transition (none when nil).
func pgcContinuum(transition map[string]any) map[string]any {
	spec := map[string]any{"applicationRef": "shared-data/shared-pg"}
	if transition != nil {
		spec["transition"] = transition
	}
	return map[string]any{"apiVersion": pgcAPI, "kind": "Continuum",
		"metadata": map[string]any{"name": "dr-shared-pg", "namespace": "shared-data"}, "spec": spec}
}

// pgcUngovernedIsCurrent applies N1 to one Continuum.
func pgcUngovernedIsCurrent(checks []pgwCheck, dr map[string]any) []string {
	var out []string
	for what, st := range map[string]map[string]any{"before any status": nil, "reported NotGitDelivered": pgcNotGoverned} {
		if got := pgwVerdict(checks, pgwWithStatus(dr, st)); got != "Current" {
			out = append(out, fmt.Sprintf("N1 a Continuum without Git region files, %s: the wait reads %s, want Current (it never ends)", what, got))
		}
	}
	return out
}

// pgcGovernedIsWaitedOn applies N2.
func pgcGovernedIsWaitedOn(checks []pgwCheck) []string {
	var out []string
	dr := pgcContinuum(map[string]any{"repo": map[string]any{"owner": "openova", "name": "sovereign-regions"}})
	for _, s := range []struct {
		what   string
		status map[string]any
		ready  bool
	}{
		{"before any status", nil, false},
		{"while it moves", pgwReady("False", "Transitioning", ""), false},
		{"before its region files", pgwReady("Unknown", "NoRegionFiles", ""), false},
		{"converged", pgwReady("True", "Converged", ""), true},
	} {
		if got := pgwVerdict(checks, pgwWithStatus(dr, s.status)); (got == "Current") != s.ready {
			out = append(out, fmt.Sprintf("N2 a Continuum with Git region files, %s: the wait reads %s", s.what, got))
		}
	}
	return out
}

// pgcPairVars are the variables of one side after the parent switched the
// database pair on.
func pgcPairVars(side string) map[string]string {
	vars := pgwVars(side)
	vars["SOVEREIGN_ENABLE_CNPG_PAIR"] = "true"
	vars["SOVEREIGN_PRIMARY_REGION"] = pgwSelf["primary"]
	vars["SOVEREIGN_REPLICA_REGION"] = pgwSelf["secondary"]
	return vars
}

func TestSharedPgContinuumWait_ExpressionsJudge(t *testing.T) {
	for _, slot := range pgwSlots {
		for _, side := range []string{"primary", "secondary"} {
			hr := pgwReleaseWith(t, slot, pgcPairVars(side))
			checks, err := pgwChecks(hr)
			if err != nil {
				t.Errorf("%s (%s): %v", slot, side, err)
				continue
			}
			found := append(pgwKeepsWait(hr), pgcUngovernedIsCurrent(checks, pgcContinuum(nil))...)
			found = append(found, pgcUngovernedIsCurrent(checks, pgcContinuum(map[string]any{"app": "shared-pg"}))...)
			for _, p := range append(found, pgcGovernedIsWaitedOn(checks)...) {
				t.Errorf("%s (%s): %s", slot, side, p)
			}
		}
	}
}

// TestSharedPgContinuumWait_ExpressionsCanFail proves the judge is not vacuous.
func TestSharedPgContinuumWait_ExpressionsCanFail(t *testing.T) {
	if len(pgcUngovernedIsCurrent(nil, pgcContinuum(nil))) == 0 {
		t.Error("N1 holds without an expression: the judge cannot see the upgrade that never ends")
	}
	if len(pgcGovernedIsWaitedOn([]pgwCheck{{group: "dr.openova.io", kind: "Continuum", current: "true"}})) == 0 {
		t.Error("N2 does not see an expression that stops waiting on every Continuum")
	}
	if pgcSlotFinding(map[string]any{"spec": map[string]any{"install": map[string]any{"disableWait": true}}}) == "" {
		t.Error("N4 does not see a slot that waits on upgrade without the expression")
	}
}

// TestSharedPgContinuumWait_OnTheRender applies N3.
func TestSharedPgContinuumWait_OnTheRender(t *testing.T) {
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
			for _, contract := range []bool{false, true} {
				where := fmt.Sprintf("%s (%s, contract %v)", slot, side, contract)
				hr := pgwReleaseWith(t, slot, pgcPairVars(side))
				checks, err := pgwChecks(hr)
				if err != nil {
					t.Errorf("%s: %v", where, err)
					continue
				}
				if contract {
					pgcAddContract(t, hr, side)
				}
				docs, err := pgwRender(t, helmBin, dir, hr, pgaAPI, pgcAPI)
				if err != nil {
					t.Errorf("%s: %v", where, err)
					continue
				}
				var continuums, clusters int
				for _, d := range docs {
					switch {
					case d["kind"] == "Continuum" && d["apiVersion"] == pgcAPI:
						continuums++
						for _, p := range pgcUngovernedIsCurrent(checks, d) {
							t.Errorf("%s: %s", where, p)
						}
					case d["kind"] == "Cluster" && d["apiVersion"] == "postgresql.cnpg.io/v1":
						clusters++
						if got := pgwVerdict(checks, pgwWithStatus(d, pgwReady("False", "ClusterIsNotReady", "Cluster Is Not Ready"))); got != "InProgress" {
							t.Errorf("%s: N3 a Cluster that is not Ready: the wait reads %s, want InProgress", where, got)
						}
					}
				}
				want := 0
				if side == "primary" && !contract {
					want = 1
				}
				if continuums != want || clusters == 0 {
					t.Errorf("%s: %d Continuums and %d Clusters rendered, want %d and at least one", where, continuums, clusters, want)
				}
			}
		}
	}
}

// pgcAddContract adds the values the region file delivers through valuesFrom.
func pgcAddContract(t *testing.T, hr map[string]any, side string) {
	t.Helper()
	values, ok := ftbDig(hr, "spec", "values").(map[string]any)
	if !ok {
		t.Fatal("the HelmRelease holds no values")
	}
	peer := pgwSelf["secondary"]
	if side == "secondary" {
		peer = pgwSelf["primary"]
	}
	values["openova"] = map[string]any{"topology": map[string]any{
		"mode": "active-hot-standby", "self": pgwSelf[side], "primary": pgwSelf["primary"], "peers": []any{peer}}}
}

var pgcRendersContinuum = regexp.MustCompile(`(?m)^kind: Continuum\s*$`)

// pgcSlotFinding applies N4 to the HelmRelease of a chart that can render a
// Continuum ("" when it holds).
func pgcSlotFinding(hr map[string]any) string {
	if ftbDig(hr, "spec", "install", "disableWait") == true && ftbDig(hr, "spec", "upgrade", "disableWait") == true {
		return ""
	}
	checks, err := pgwChecks(hr)
	if err != nil {
		return err.Error()
	}
	return strings.Join(pgcUngovernedIsCurrent(checks, pgcContinuum(nil)), "; ")
}

// TestContinuumWait_EverySlotOfTheKit applies N4 to every slot of the kit.
func TestContinuumWait_EverySlotOfTheKit(t *testing.T) {
	root := repoRoot(t)
	renders := map[string]bool{}
	for name, dir := range ftbChartDirs(t, root) {
		err := filepath.WalkDir(filepath.Join(dir, "templates"), func(path string, d os.DirEntry, err error) error {
			if err != nil {
				if os.IsNotExist(err) {
					return nil
				}
				return err
			}
			if d.IsDir() {
				return nil
			}
			raw, err := os.ReadFile(path) //nolint:gosec // a chart template of this repository
			if err == nil && pgcRendersContinuum.Match(raw) {
				renders[name] = true
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	files, err := filepath.Glob(filepath.Join(root, "clusters", "_template", "bootstrap-kit", "*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	judged := map[string]int{}
	for _, f := range files {
		raw, err := os.ReadFile(f) //nolint:gosec // a slot file of this repository
		if err != nil {
			t.Fatal(err)
		}
		dec := yaml.NewDecoder(strings.NewReader(ftbSubstitute(string(raw))))
		for {
			var doc map[string]any
			if err := dec.Decode(&doc); err != nil {
				if errors.Is(err, io.EOF) {
					break
				}
				t.Fatalf("%s: %v", filepath.Base(f), err)
			}
			chart, _ := ftbDig(doc, "spec", "chart", "spec", "chart").(string)
			if doc["kind"] != "HelmRelease" || !renders[chart] {
				continue
			}
			if ftbDig(doc, "spec", "values", "enabled") == false {
				continue // the retire gate of slot 16c: the chart's master gate is off, no Continuum
			}
			judged[chart]++
			if p := pgcSlotFinding(doc); p != "" {
				t.Errorf("%s: %s", filepath.Base(f), p)
			}
		}
	}
	if judged["bp-postgres"] != len(pgwSlots) || judged["bp-cnpg-pair"] != 1 {
		t.Errorf("judged %v, want %d slots of bp-postgres and one of bp-cnpg-pair: the scan does not see the kit", judged, len(pgwSlots))
	}
	t.Logf("judged %v", judged)
}
