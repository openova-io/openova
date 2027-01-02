package pivot

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/cloudvalues"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
)

// unitKeyFix is the key of the bucket the Workspace of the unit reads.
const unitKeyFix = "tofu-state/catalyst-infra-" + unitFix + "/terraform.tfstate"

// unitWorld is a Sovereign whose pack lists the bootstrap unit
// provisioner-access, with the pack's own base Workspace.
func unitWorld(t *testing.T) *world {
	t.Helper()
	w := newWorld(t, "huawei", "supplied")
	w.setOwnKey(ownKeyFix)
	w.withUnit()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "infra", "providers", "huawei", "workspaces", "base.yaml"))
	must(t, err)
	w.base = string(b)
	return w
}

// gitFile reads a file of the region's root in the world's repository.
func (w *world) gitFile(name string) []byte {
	w.t.Helper()
	scope := gitwrite.RegionPlatform("t42.omani.works", []string{"root"}, []string{selfFix})
	b, _, err := w.repo.Read(context.Background(), scope, repoFix, rootFix+name)
	must(w.t, err)
	return b
}

// TestStatePushMovesTheUnitAndThePivotCommitsItManaged: state-push moves the
// unit's state with the base state, each to its own key, and base-commit
// commits the unit's Workspace as managed beside the observed base.
func TestStatePushMovesTheUnitAndThePivotCommitsItManaged(t *testing.T) {
	w := unitWorld(t)
	ev, err := w.run()
	must(t, err)
	st := w.status()
	for k, v := range map[string]string{KeyBootstrapUnits: `["provisioner-access"]`, "pivot.unit.provisioner-access.stateSerial": "4",
		"pivot.unit.provisioner-access.stateLineage": unitLineageFix, "pivot.unit.provisioner-access.stateResources": "2",
		keyStateSerial: "9", keyStateLineage: lineageFix, "pivot.base-commit": "done"} {
		if st[k] != v {
			t.Errorf("status %s = %q, want %q", k, st[k], v)
		}
	}
	if !bytes.Equal(w.buckets[unitKeyFix], stateDoc(unitLineageFix, 4, 2)) || w.unitPush[unitKeyFix] != 1 || len(w.buckets) != 1 {
		t.Errorf("the bucket holds %v at the unit's keys, pushed %v, not the unit's state once at %s", w.buckets, w.unitPush, unitKeyFix)
	}
	if len(w.pushes) != 1 || !bytes.Equal(w.bucket, stateDoc(lineageFix, 9, 3)) {
		t.Errorf("the base state was pushed %d times or is not the custody's", len(w.pushes))
	}
	if len(ev) != 5 || !strings.Contains(ev[1], "pushed to the empty "+unitKeyFix) ||
		!strings.HasPrefix(ev[4], "base-commit: committed infrastructure-facts.yaml, sovereign-base-inputs.yaml, workspace-sovereign-base.yaml, provisioner-access-inputs.yaml, workspace-provisioner-access.yaml in ") {
		t.Errorf("evidence %q", ev)
	}
	if c := w.repo.Commits(); len(c) != 1 {
		t.Fatalf("%d commits, not one", len(c))
	}

	var ws struct {
		Metadata struct {
			Name        string            `json:"name"`
			Namespace   string            `json:"namespace"`
			Labels      map[string]string `json:"labels"`
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
		Spec map[string]json.RawMessage `json:"spec"`
	}
	must(t, yaml.Unmarshal(w.gitFile("workspace-provisioner-access.yaml"), &ws))
	var fp struct {
		Module   string `json:"module"`
		VarFiles []struct {
			ConfigMapKeyRef *struct{ Name, Key string } `json:"configMapKeyRef"`
			SecretKeyRef    *struct{ Name, Key string } `json:"secretKeyRef"`
		} `json:"varFiles"`
	}
	must(t, json.Unmarshal(ws.Spec["forProvider"], &fp))
	if ws.Metadata.Name != unitFix || ws.Metadata.Namespace != "catalyst-infra" || ws.Metadata.Labels[classKey] != "unit" ||
		ws.Metadata.Annotations[externalNameKey] != "catalyst-infra-"+unitFix || ws.Spec["managementPolicies"] != nil {
		t.Errorf("the unit's Workspace is not catalyst-infra/%s, managed, of class unit, its state at %s: %+v", unitFix, unitKeyFix, ws)
	}
	if want := "git::" + defaultRepoURL + "//infra/providers/huawei/day2/provisioner-access?ref=v1.4.0"; fp.Module != want {
		t.Errorf("the unit's module is %q, not %q", fp.Module, want)
	}
	if len(fp.VarFiles) != 2 || fp.VarFiles[0].ConfigMapKeyRef == nil || fp.VarFiles[0].ConfigMapKeyRef.Name != "provisioner-access-inputs" ||
		fp.VarFiles[1].SecretKeyRef == nil || fp.VarFiles[1].SecretKeyRef.Name != "sovereign-base-secret-inputs" {
		t.Errorf("the unit reads %+v, not its own plain inputs and the base's secret inputs", fp.VarFiles)
	}
	if b := w.gitFile("workspace-sovereign-base.yaml"); !bytes.Contains(b, []byte("Observe")) || bytes.Contains(b, []byte("day2")) {
		t.Errorf("the base Workspace is no longer observed or reads a unit's module:\n%s", b)
	}

	inputs := w.gitFile("provisioner-access-inputs.yaml")
	w.noSecret(string(inputs), "the unit's plain inputs")
	var cm struct {
		Metadata struct{ Name, Namespace string } `json:"metadata"`
		Data     map[string]string                `json:"data"`
	}
	must(t, yaml.Unmarshal(inputs, &cm))
	var vars map[string]interface{}
	must(t, json.Unmarshal([]byte(cm.Data[inputsKey]), &vars))
	if cm.Metadata.Name != "provisioner-access-inputs" || !reflect.DeepEqual(vars["provisioner_cidrs"], []interface{}{"192.0.2.10/32"}) ||
		vars["security_group_ids_json"] != `{"`+selfFix+`":"sg-fixture"}` || vars["huawei_access_key"] != nil || vars["huawei_secret_key"] != nil {
		t.Errorf("the unit's plain inputs are %s %v", cm.Metadata.Name, vars)
	}
	kz := string(w.gitFile("kustomization.yaml"))
	for _, f := range []string{"provisioner-access-inputs.yaml", "workspace-provisioner-access.yaml", "workspace-sovereign-base.yaml"} {
		if !strings.Contains(kz, "- "+f) {
			t.Errorf("kustomization.yaml does not list %s:\n%s", f, kz)
		}
	}
}

// TestAPackWithoutUnitsRecordsNone: a pack without a pack.yaml has no unit;
// the record says so and nothing of a unit is moved or committed.
func TestAPackWithoutUnitsRecordsNone(t *testing.T) {
	w := newWorld(t, "huawei", "supplied")
	w.setOwnKey(ownKeyFix)
	_, err := w.run()
	must(t, err)
	if st := w.status(); st[KeyBootstrapUnits] != "[]" || len(w.buckets) != 0 {
		t.Errorf("the record is %q and %d unit states moved", st[KeyBootstrapUnits], len(w.buckets))
	}
}

// TestAUnitWithoutItsStateStopsStatePush: the pack lists a unit whose state
// the custody bundle lacks; state-push pushes nothing, not even the base.
func TestAUnitWithoutItsStateStopsStatePush(t *testing.T) {
	w := unitWorld(t)
	w.addCustody(map[string][]byte{"tofu-state/" + unitFix + "/terraform.tfstate": nil})
	_, err := w.run()
	if err == nil || !strings.Contains(err.Error(), "the pack lists the bootstrap unit provisioner-access: the custody bundle holds no file tofu-state/provisioner-access/terraform.tfstate") {
		t.Errorf("the run gave %v", err)
	}
	if st := w.status(); st["pivot.state-push"] != "" || st[KeyBootstrapUnits] != "" || len(w.pushes) != 0 || len(w.buckets) != 0 || len(w.repo.Commits()) != 0 {
		t.Errorf("state-push left the status %v, %d base pushes, %v unit states, %d commits", st, len(w.pushes), w.buckets, len(w.repo.Commits()))
	}
}

// TestAUnitSecretUnlikeTheBaseIsRefused: the unit reads its secrets from the
// base's secret inputs, so a unit run with another secret is refused before
// anything is committed. The cloud's key is no such secret: whatever key the
// parent ran the unit with, the unit gets the Sovereign's own.
func TestAUnitSecretUnlikeTheBaseIsRefused(t *testing.T) {
	w := unitWorld(t)
	var vars map[string]interface{}
	must(t, json.Unmarshal(unitTfvars(), &vars))
	vars["huawei_secret_key"] = "another-sk/Fixture+Value=0008"
	b, _ := json.Marshal(vars)
	w.addCustody(map[string][]byte{"tofu-state/" + unitFix + "/tofu.auto.tfvars.json": b})
	_, err := w.run()
	must(t, err)
	// The unit's Workspace reads the secret from the base's Secret, so what the
	// run keeps there and what the unit's own inputs say is the key it got.
	var secrets map[string]interface{}
	must(t, json.Unmarshal([]byte(w.kv[baseSecretPath][cloudvalues.Key].(string)), &secrets))
	if secrets["huawei_access_key"] != ownKeyFix["access_key"] || secrets["huawei_secret_key"] != ownKeyFix["secret_key"] || w.unitVars()["huawei_project_id"] != ownKeyFix["project_id"] {
		t.Error("the unit did not get the Sovereign's own key")
	}
	w = unitWorld(t)
	vars["admin_password"] = "another-seed/Fixture+Value=0008"
	b, _ = json.Marshal(vars)
	w.addCustody(map[string][]byte{"tofu-state/" + unitFix + "/tofu.auto.tfvars.json": b})
	_, err = w.run()
	if err == nil || !strings.Contains(err.Error(), "the secret variable admin_password of the bootstrap unit provisioner-access is not the base's secret input admin_password") ||
		strings.Contains(err.Error(), "another-") {
		t.Errorf("the run gave %v", err)
	}
	if st := w.status(); st["pivot.base-commit"] != "" || len(w.repo.Commits()) != 0 {
		t.Errorf("base-commit left the status %v and %d commits", st, len(w.repo.Commits()))
	}
}

// TestAUnitStateThatNoLongerHoldsRunsStatePushAgain: state-push done runs
// again when the bucket lost the unit's state or the status its record of
// the units, and pushes only what is missing.
func TestAUnitStateThatNoLongerHoldsRunsStatePushAgain(t *testing.T) {
	for name, lose := range map[string]func(w *world){
		"state":  func(w *world) { delete(w.buckets, unitKeyFix) },
		"record": func(w *world) { delete(w.status(), KeyBootstrapUnits) },
	} {
		t.Run(name, func(t *testing.T) {
			w := unitWorld(t)
			_, err := w.run()
			must(t, err)
			lose(w)
			ev, err := w.run()
			must(t, err)
			if strings.Contains(ev[1], ": done before; ") || w.status()[KeyBootstrapUnits] != `["provisioner-access"]` {
				t.Errorf("state-push did not run again: %q, record %q", ev[1], w.status()[KeyBootstrapUnits])
			}
			pushes := 1
			if name == "state" {
				pushes = 2
			}
			if !bytes.Equal(w.buckets[unitKeyFix], stateDoc(unitLineageFix, 4, 2)) || w.unitPush[unitKeyFix] != pushes || len(w.pushes) != 1 {
				t.Errorf("the unit's state was pushed %d times, the base's %d times", w.unitPush[unitKeyFix], len(w.pushes))
			}
		})
	}
}

// TestResumeAfterAFailureAtEachUnitPoint: a run that fails at a point of the
// unit's state goes on at the next run and moves each state once.
func TestResumeAfterAFailureAtEachUnitPoint(t *testing.T) {
	for _, point := range []string{"pull:" + unitKeyFix, "push:" + unitKeyFix, "push:" + unitKeyFix + "-lost", "push:" + unitKeyFix + "-written"} {
		t.Run(point, func(t *testing.T) {
			w := unitWorld(t)
			w.failAt = point
			if _, err := w.run(); err == nil || w.failAt != "" {
				t.Fatalf("the run passed (%v) or never reached the failure at %s", err, point)
			}
			_, err := w.run()
			must(t, err)
			st := w.status()
			if st["pivot.state-push"]+st["pivot.base-commit"] != "donedone" || st["pivot.unit.provisioner-access.stateSerial"] != "4" {
				t.Errorf("the second run left the status %v", st)
			}
			if !bytes.Equal(w.buckets[unitKeyFix], stateDoc(unitLineageFix, 4, 2)) || w.unitPush[unitKeyFix] != 1 || len(w.pushes) != 1 || len(w.repo.Commits()) != 1 {
				t.Errorf("%d unit pushes, %d base pushes, %d commits", w.unitPush[unitKeyFix], len(w.pushes), len(w.repo.Commits()))
			}
		})
	}
}

// unitVars is the inputs of the unit's ConfigMap in the region's root.
func (w *world) unitVars() map[string]interface{} {
	w.t.Helper()
	var cm struct {
		Data map[string]string `json:"data"`
	}
	must(w.t, yaml.Unmarshal(w.gitFile("provisioner-access-inputs.yaml"), &cm))
	var vars map[string]interface{}
	must(w.t, json.Unmarshal([]byte(cm.Data[inputsKey]), &vars))
	return vars
}

// TestTheHandOverEmptiesTheAccessInputAndThePivotKeepsIt: after the pivot,
// EmptyAccess commits the unit's address list empty in one commit, every other
// input as it was; AccessLeft names the unit before and nothing after; a
// second EmptyAccess commits nothing, and base-commit run again keeps the
// empty list.
func TestTheHandOverEmptiesTheAccessInputAndThePivotKeepsIt(t *testing.T) {
	w := unitWorld(t)
	_, err := w.run()
	must(t, err)
	ctx := context.Background()
	g, err := RegionGit(w.repo, "t42.omani.works", selfFix, "openova/sovereign-regions")
	must(t, err)
	units := []string{unitFix}
	was := w.unitVars()
	left, err := AccessLeft(ctx, g, units)
	must(t, err)
	if len(left) != 1 || !strings.HasPrefix(left[0], "provisioner_cidrs of the bootstrap unit provisioner-access is not empty in "+rootFix) {
		t.Fatalf("before the hand-over AccessLeft = %q", left)
	}
	ev, err := EmptyAccess(ctx, g, units)
	must(t, err)
	c := w.repo.Commits()
	if len(c) != 2 || !strings.HasPrefix(ev, "emptied provisioner_cidrs of provisioner-access in ") ||
		!reflect.DeepEqual(c[1].Paths, []string{rootFix + "provisioner-access-inputs.yaml"}) {
		t.Fatalf("evidence %q, commits %+v", ev, c)
	}
	was["provisioner_cidrs"] = []interface{}{}
	if got := w.unitVars(); !reflect.DeepEqual(got, was) {
		t.Errorf("the emptied inputs are %v, not %v", got, was)
	}
	if left, err := AccessLeft(ctx, g, units); err != nil || len(left) != 0 {
		t.Errorf("after the hand-over AccessLeft = %q, %v", left, err)
	}
	if ev, err := EmptyAccess(ctx, g, units); err != nil || ev != "provisioner_cidrs of provisioner-access already empty" || len(w.repo.Commits()) != 2 {
		t.Errorf("a second EmptyAccess said %q, %v with %d commits", ev, err, len(w.repo.Commits()))
	}
	delete(w.status(), "pivot.base-commit")
	_, err = w.run()
	must(t, err)
	if got := w.unitVars(); !reflect.DeepEqual(got, was) {
		t.Errorf("base-commit run again filled the inputs: %v", got)
	}
}

// TestTheAccessInputIsRefusedWhenUnknownOrNotCommitted: AccessLeft and
// EmptyAccess refuse a unit with no known access input, a missing inputs file
// and inputs that are not a JSON object, and commit nothing.
func TestTheAccessInputIsRefusedWhenUnknownOrNotCommitted(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct {
		unit, file, want string
	}{
		"unknown unit": {"other-unit", "", "knows no access input of the bootstrap unit other-unit"},
		"no file":      {unitFix, "", "is not in the repository"},
		"not YAML":     {unitFix, "{", "is not one ConfigMap"},
		"no JSON":      {unitFix, "kind: ConfigMap\ndata:\n  inputs.auto.tfvars.json: 'x'\n", "has no JSON object inputs.auto.tfvars.json"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, "huawei", "supplied")
			if c.file != "" {
				w.repo.Put(repoFix, rootFix+"provisioner-access-inputs.yaml", []byte(c.file))
			}
			g, err := RegionGit(w.repo, "t42.omani.works", selfFix, "openova/sovereign-regions")
			must(t, err)
			if _, err := AccessLeft(ctx, g, []string{c.unit}); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("AccessLeft: %v, want %q", err, c.want)
			}
			if _, err := EmptyAccess(ctx, g, []string{c.unit}); err == nil || !strings.Contains(err.Error(), c.want) || len(w.repo.Commits()) != 0 {
				t.Errorf("EmptyAccess: %v with %d commits, want %q", err, len(w.repo.Commits()), c.want)
			}
		})
	}
	if _, err := RegionGit(nil, "t42.omani.works", selfFix, "openova"); err == nil {
		t.Error("RegionGit took a repository that is not owner/name")
	}
}

// racer is a second writer: before each commit it writes the unit's inputs
// with one more address, between EmptyAccess's read and its commit.
type racer struct {
	*fake.Writer
	file []byte
}

func (r racer) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	r.Put(repoFix, rootFix+"provisioner-access-inputs.yaml", r.file)
	return r.Writer.Commit(ctx, c)
}

// TestTheHandOverNeverEmptiesWhatAnotherWriterChanged: EmptyAccess commits
// only over the inputs it read, so an address another writer added in between
// is refused, not overwritten.
func TestTheHandOverNeverEmptiesWhatAnotherWriterChanged(t *testing.T) {
	w := unitWorld(t)
	_, err := w.run()
	must(t, err)
	theirs := []byte("kind: ConfigMap\ndata:\n  inputs.auto.tfvars.json: '{\"provisioner_cidrs\":[\"192.0.2.7/32\"]}'\n")
	g, err := RegionGit(racer{w.repo, theirs}, "t42.omani.works", selfFix, "openova/sovereign-regions")
	must(t, err)
	if ev, err := EmptyAccess(context.Background(), g, []string{unitFix}); err == nil {
		t.Fatalf("EmptyAccess committed over another writer: %q", ev)
	}
	if got := w.gitFile("provisioner-access-inputs.yaml"); !bytes.Equal(got, theirs) {
		t.Errorf("the other writer's inputs became %s", got)
	}
}

// TestANullAddressListIsNotEmpty: a null list is an address list never set,
// not an empty one: AccessLeft names it and EmptyAccess commits [].
func TestANullAddressListIsNotEmpty(t *testing.T) {
	w := newWorld(t, "huawei", "supplied")
	w.repo.Put(repoFix, rootFix+"provisioner-access-inputs.yaml", []byte("kind: ConfigMap\ndata:\n  inputs.auto.tfvars.json: '{\"provisioner_cidrs\":null}'\n"))
	g, err := RegionGit(w.repo, "t42.omani.works", selfFix, "openova/sovereign-regions")
	must(t, err)
	ctx := context.Background()
	if left, err := AccessLeft(ctx, g, []string{unitFix}); err != nil || len(left) != 1 {
		t.Fatalf("AccessLeft of a null list = %q, %v", left, err)
	}
	if _, err := EmptyAccess(ctx, g, []string{unitFix}); err != nil || len(w.repo.Commits()) != 1 {
		t.Fatalf("EmptyAccess of a null list: %v with %d commits", err, len(w.repo.Commits()))
	}
	if got := w.unitVars()["provisioner_cidrs"]; !reflect.DeepEqual(got, []interface{}{}) {
		t.Errorf("the null list became %v, not []", got)
	}
}

// TestTheRecordOfTheUnits is what BootstrapUnits accepts of the status.
func TestTheRecordOfTheUnits(t *testing.T) {
	for raw, want := range map[string][]string{`["provisioner-access"]`: {"provisioner-access"}, `[]`: {}, ``: nil, `null`: nil,
		`["sovereign-base"]`: nil, `["Provisioner_Access"]`: nil, `{"a":1}`: nil} {
		got, err := BootstrapUnits(map[string]string{KeyBootstrapUnits: raw})
		if (err == nil) != (want != nil) || !reflect.DeepEqual(got, want) {
			t.Errorf("BootstrapUnits(%q) = %v, %v; want %v", raw, got, err, want)
		}
	}
}
