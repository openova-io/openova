package pivot

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/cloudvalues"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

// TestPlanGateCases is the plan gate's table: no changes and changes in
// place pass; a destroy or a replace is refused with each resource named; a
// plan that could not be made or read is not known, and refused. A plan that
// only creates is not decided by the design, and the gate refuses it.
func TestPlanGateCases(t *testing.T) {
	plan := func(actions ...string) []byte {
		var rc []map[string]interface{}
		for i, a := range actions {
			rc = append(rc, map[string]interface{}{"address": "terraform_data.r" + string(rune('0'+i)), "change": map[string]interface{}{"actions": strings.Split(a, ",")}})
		}
		b, _ := json.Marshal(map[string]interface{}{"errored": false, "resource_changes": rc})
		return b
	}
	cases := []struct {
		name    string
		exit    int
		show    []byte
		showErr error
		pass    bool
		why     []string
	}{
		{"no changes", 0, nil, nil, true, nil},
		{"in place only", 2, plan("update", "no-op", "read", "update"), nil, true, nil},
		{"outputs only", 2, plan(), nil, true, nil},
		{"destroy", 2, plan("update", "delete"), nil, false, []string{"terraform_data.r1 would be destroyed"}},
		{"replace, destroy first", 2, plan("delete,create"), nil, false, []string{"terraform_data.r0 would be replaced"}},
		{"replace, create first", 2, plan("no-op", "create,delete"), nil, false, []string{"terraform_data.r1 would be replaced"}},
		{"destroy and replace, each named", 2, plan("delete", "delete,create"), nil, false, []string{"terraform_data.r0 would be destroyed", "terraform_data.r1 would be replaced"}},
		{"not known: plan failed", 1, nil, nil, false, []string{"the plan is not known: tofu plan exited 1"}},
		{"not known: plan did not run", -1, nil, nil, false, []string{"the plan is not known"}},
		{"not known: show failed", 2, nil, errors.New("tofu show exited 1"), false, []string{"the plan is not known: tofu show exited 1"}},
		{"not known: show answered no JSON", 2, []byte("Error: decrypt"), nil, false, []string{"the plan is not known: tofu show -json answered no plan"}},
		{"not known: errored", 2, []byte(`{"errored":true,"resource_changes":[]}`), nil, false, []string{"made without an error"}},
		{"not known: errored missing", 2, []byte(`{"resource_changes":[]}`), nil, false, []string{"made without an error"}},
		{"undecided, refused: create only", 2, plan("create"), nil, false, []string{"terraform_data.r0 would be created"}},
		{"refused: forget", 2, plan("forget"), nil, false, []string{"terraform_data.r0 would leave the state"}},
		{"refused: an action the gate does not know", 2, plan("update", "move"), nil, false, []string{`terraform_data.r1 has the action "move"`}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v := classify(c.exit, c.show, c.showErr)
			if v.pass != c.pass {
				t.Fatalf("pass = %v, want %v (why: %s)", v.pass, c.pass, v.why)
			}
			for _, w := range c.why {
				if !strings.Contains(v.why, w) {
					t.Errorf("the refusal %q does not say %q", v.why, w)
				}
			}
			if c.pass && v.why != "" {
				t.Errorf("a passing plan has the refusal %q", v.why)
			}
		})
	}
}

// TestRunRefusesThenPassesAndAppliesNothing is a whole run in mode supplied.
// A plan that replaces and destroys stops it with the resources named and the
// gate unmarked; the next run passes a change in place. The fake fails the
// test on any verb of OpenTofu that changes the cloud.
func TestRunRefusesThenPassesAndAppliesNothing(t *testing.T) {
	w := newWorld(t, "huawei", "supplied")
	w.setOwnKey(ownKeyFix)
	w.planExit = 2
	w.planShow = `{"errored":false,"resource_changes":[{"address":"huaweicloud_compute_instance.cp[0]","change":{"actions":["delete","create"]}},{"address":"huaweicloud_vpc_eip.gw","change":{"actions":["delete"]}}]}`
	_, err := w.run()
	for _, s := range []string{"plan-gate: refused, nothing applied (add=1 change=0 destroy=2", "huaweicloud_compute_instance.cp[0] would be replaced", "huaweicloud_vpc_eip.gw would be destroyed"} {
		if err == nil || !strings.Contains(err.Error(), s) {
			t.Errorf("the refusal %v does not say %q", err, s)
		}
	}
	if errors.Is(err, ops.ErrTransient) || w.status()["pivot.plan-gate"] != "" || w.status()[keyPlanSummary] != "" || w.logins != 3 {
		t.Errorf("a refused plan is a wait, left the status %v, or the run logged in %d times, not once per sub-step", w.status(), w.logins)
	}
	w.planShow = `{"errored":false,"resource_changes":[{"address":"huaweicloud_vpc.main","change":{"actions":["update"]}}]}`
	ev, err := w.run()
	must(t, err)
	st := w.status()
	for k, v := range map[string]string{"pivot.credential-install": "done", "pivot.state-push": "done", "pivot.plan-gate": "done",
		keyStateSerial: "9", keyStateLineage: lineageFix, keyStateResources: "3", keyPlanRevision: "v1.4.0", keyPlanSerial: "9",
		keyPlanSummary: "add=0 change=1 destroy=0 revision=v1.4.0 serial=9", keyPlanGateAt: "2026-12-06T09:00:00Z"} {
		if st[k] != v {
			t.Errorf("status %s = %q, want %q", k, st[k], v)
		}
	}
	if len(w.pushes) != 1 || !bytes.Equal(w.pushes[0], stateDoc(lineageFix, 9, 3)) {
		t.Errorf("want one push of the custody state, got %d", len(w.pushes))
	}
	if !bytes.Contains(w.planVars, []byte(ownKeyFix["secret_key"])) || bytes.Contains(w.planVars, []byte(bootKey["secret_key"])) ||
		!bytes.Contains(w.planVars, []byte(dynadotFix)) {
		t.Errorf("the plan's variables hold the own key, no bootstrap key and the other values as they were: %s", w.planVars)
	}
	if !strings.HasSuffix(w.planDir, filepath.Join("plan", "infra", "providers", "huawei")) {
		t.Errorf("the plan ran in %s, not in the pack's folder of the fetched tree", w.planDir)
	}
	if want := " -from-module=git::" + defaultRepoURL + "?ref=v1.4.0]"; !strings.Contains(fmt.Sprint(w.tofuArgs), want) {
		t.Errorf("tofu ran %v, which fetches not the whole tree %q", w.tofuArgs, want)
	}
	if len(ev) != 5 || !strings.HasPrefix(ev[2], "plan-gate: passed: add=0 change=1 destroy=0") ||
		!strings.HasPrefix(ev[3], "base-inputs: wrote the secret inputs; cloud values in 2 regions: 4 written, 0 in place") ||
		!strings.HasPrefix(ev[4], "base-commit: committed infrastructure-facts.yaml, sovereign-base-inputs.yaml, workspace-sovereign-base.yaml in ") {
		t.Errorf("evidence %q", ev)
	}
	for i, env := range w.envs {
		if e := strings.Join(env, " "); !strings.Contains(e, "TMPDIR="+w.cfg.workdir+string(os.PathSeparator)) {
			t.Errorf("program %d has the environment %q, without a TMPDIR in the work folder", i, e)
		}
	}
	if left, err := os.ReadDir(w.cfg.workdir); err != nil || len(left) != 0 {
		t.Errorf("the run left %d entries in the work folder (%v)", len(left), err)
	}
}

// TestBaseKeepsSecretsInTheStore is what base-inputs and base-commit write:
// every secret value in the store only, the plain ones in Git, the cloud
// values once per reader per region, and nothing over a value in place.
func TestBaseKeepsSecretsInTheStore(t *testing.T) {
	first := newWorld(t, "huawei", "supplied")
	first.setOwnKey(ownKeyFix)
	_, err := first.run()
	must(t, err)
	secret, _ := first.kv[baseSecretPath][cloudvalues.Key].(string)
	for _, s := range []string{dynadotFix, seedFix, ownKeyFix["secret_key"]} {
		if !strings.Contains(secret, s) {
			t.Errorf("the secret inputs at %s lack a secret value: %s", baseSecretPath, secret)
		}
	}
	if strings.Contains(secret, bootKey["secret_key"]) {
		t.Error("the secret inputs hold the bootstrap key, not the own key")
	}
	scope := gitwrite.RegionPlatform("t42.omani.works", []string{"root"}, []string{selfFix})
	for _, f := range baseFiles {
		b, _, err := first.repo.Read(context.Background(), scope, repoFix, rootFix+f)
		must(t, err)
		for _, s := range []string{dynadotFix, seedFix, ownKeyFix["secret_key"], ownKeyFix["access_key"], bootKey["secret_key"]} {
			if strings.Contains(string(b), s) {
				t.Errorf("Git file %s holds a secret value", f)
			}
		}
		if f == "sovereign-base-inputs.yaml" && !strings.Contains(string(b), selfFix) {
			t.Errorf("Git file %s lacks the plain inputs: %s", f, b)
		}
		if f != "workspace-sovereign-base.yaml" && !strings.Contains(string(b), substituteKey+": disabled") {
			t.Errorf("Git file %s lacks the annotation %s: disabled: %s", f, substituteKey, b)
		}
	}
	kz, _, err := first.repo.Read(context.Background(), scope, repoFix, rootFix+"kustomization.yaml")
	must(t, err)
	for _, f := range append([]string{"namespace.yaml"}, baseFiles...) {
		if !strings.Contains(string(kz), "- "+f+"\n") {
			t.Errorf("the committed kustomization.yaml does not list %s:\n%s", f, kz)
		}
	}
	// Each reader path holds the own key's value, in both regions, and no more.
	want := map[string]string{
		cloudvalues.ReaderPath("cluster-autoscaler/cloud-credential"): ownKeyFix["access_key"],
		cloudvalues.ReaderPath("machine-ops/cloud-credential"):        ownKeyFix["secret_key"],
	}
	if len(first.peer) != len(want) {
		t.Errorf("the peer region holds %d values, want %d: %v", len(first.peer), len(want), first.peer)
	}
	for path, v := range want {
		for name, kv := range map[string]map[string]map[string]interface{}{"own": first.kv, "peer": first.peer} {
			if got, _ := kv[path][cloudvalues.Key].(string); got != v {
				t.Errorf("the %s region's %s does not hold the own key's value", name, path)
			}
		}
	}

	// The same values already in place in both regions are not written again.
	again := newWorld(t, "huawei", "supplied")
	again.setOwnKey(ownKeyFix)
	placed := map[string][2]uintptr{}
	for path, v := range want {
		again.peer[path] = map[string]interface{}{cloudvalues.Key: v}
		again.kv[path] = map[string]interface{}{cloudvalues.Key: v}
		placed[path] = [2]uintptr{reflect.ValueOf(again.kv[path]).Pointer(), reflect.ValueOf(again.peer[path]).Pointer()}
	}
	ev, err := again.run()
	must(t, err)
	if len(ev) != 5 || !strings.Contains(ev[3], "cloud values in 2 regions: 0 written, 4 in place") {
		t.Errorf("evidence %q", ev)
	}
	// Each value in place is the very map put there: the run wrote none over it.
	for path, p := range placed {
		if reflect.ValueOf(again.kv[path]).Pointer() != p[0] || reflect.ValueOf(again.peer[path]).Pointer() != p[1] {
			t.Errorf("the run wrote %s again over the value in place", path)
		}
	}

	// A pack without a map writes the secret inputs and no cloud value.
	local := newWorld(t, "local", "minted")
	ev, err = local.run()
	must(t, err)
	if len(ev) != 5 || !strings.Contains(ev[3], "the pack has no map of cloud values") || len(local.peer) != 0 || local.kv[baseSecretPath] == nil {
		t.Errorf("a pack without a map: evidence %q, %d peer values", ev, len(local.peer))
	}

	// A plain variable that holds a secret value is refused before any write.
	leaky := newWorld(t, "huawei", "supplied")
	leaky.setOwnKey(ownKeyFix)
	vars, _ := json.Marshal(map[string]interface{}{"huawei_access_key": bootKey["access_key"], "huawei_secret_key": bootKey["secret_key"],
		"huawei_project_id": bootKey["project_id"], "dynadot_key": dynadotFix, "admin_seed": seedFix, "regions": []string{selfFix, dynadotFix}})
	files, _ := json.Marshal(map[string]string{"terraform.tfstate": base64.StdEncoding.EncodeToString(stateDoc(lineageFix, 9, 3)),
		"tofu.auto.tfvars.json": base64.StdEncoding.EncodeToString(vars)})
	leaky.kv[custodyPath]["files"] = string(files)
	_, err = leaky.run()
	if err == nil || !strings.Contains(err.Error(), "a plain variable of the bootstrap run holds the value of a secret one") {
		t.Fatalf("want the refusal of a plain variable holding a secret, got %v", err)
	}
	if leaky.kv[baseSecretPath] != nil || len(leaky.peer) != 0 || len(leaky.repo.Commits()) != 0 {
		t.Error("the refused run wrote the secret inputs, a cloud value or a commit")
	}
}

// TestPushCases is what state-push does with each state the bucket may hold.
func TestPushCases(t *testing.T) {
	cases := []struct {
		name    string
		bucket  []byte
		pushes  int
		force   bool
		refused string
	}{
		{"empty bucket: pushed", nil, 1, false, ""},
		{"same lineage, lower serial: pushed", stateDoc(lineageFix, 4, 1), 1, false, ""},
		{"same lineage, same serial: kept", stateDoc(lineageFix, 9, 3), 0, false, ""},
		{"same lineage, higher serial: kept", stateDoc(lineageFix, 12, 4), 0, false, ""},
		{"another lineage without a resource: pushed over", stateDoc("another-lineage", 1, 0), 1, true, ""},
		{"another lineage with resources: refused", stateDoc("another-lineage", 30, 2), 0, false, "holds lineage another-lineage with 2 resources"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t, "huawei", "supplied")
			w.setOwnKey(ownKeyFix)
			w.bucket = c.bucket
			_, err := w.run()
			if c.refused != "" {
				if err == nil || !strings.Contains(err.Error(), c.refused) || !strings.HasPrefix(err.Error(), "state-push: ") {
					t.Fatalf("want the refusal %q, got %v", c.refused, err)
				}
				if !bytes.Equal(w.bucket, c.bucket) || w.status()["pivot.state-push"] != "" {
					t.Error("a refused push changed the bucket or marked the step")
				}
				return
			}
			must(t, err)
			if len(w.pushes) != c.pushes {
				t.Fatalf("%d pushes, want %d", len(w.pushes), c.pushes)
			}
			// Only tofu state push takes -force.
			if forced := strings.Contains(fmt.Sprint(w.tofuArgs), " -force "); forced != c.force {
				t.Errorf("-force = %v, want %v", forced, c.force)
			}
			remote, _ := parseState(w.bucket)
			if st := w.status(); st[keyStateLineage] != remote.Lineage || st[keyStateSerial] != strconv.FormatUint(remote.Serial, 10) {
				t.Errorf("the status says %s at %s and the bucket holds %s at %d", st[keyStateLineage], st[keyStateSerial], remote.Lineage, remote.Serial)
			}
		})
	}
}

// TestSuppliedModeWaits: until the owner writes a key of the owner's own
// account, the step fails as transient with CredentialRequired and does
// nothing else; the bootstrap key written there does not count.
func TestSuppliedModeWaits(t *testing.T) {
	for name, set := range map[string]map[string]string{"no key": nil, "the bootstrap key": bootKey,
		"a key without the secret": {"access_key": ownKeyFix["access_key"], "project_id": ownKeyFix["project_id"]}} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, "huawei", "supplied")
			if set != nil {
				w.setOwnKey(set)
			}
			_, err := w.run()
			if err == nil || !errors.Is(err, ops.ErrTransient) || !strings.Contains(err.Error(), "CredentialRequired: ") ||
				!strings.Contains(err.Error(), "access_key, project_id, secret_key") {
				t.Fatalf("want a transient CredentialRequired naming the keys, got %v", err)
			}
			if len(w.tofuArgs) != 0 || len(w.rotates) != 0 || w.status()["pivot.credential-install"] != "" {
				t.Errorf("a waiting run ran tofu %v, rotated %d times or marked the step", w.tofuArgs, len(w.rotates))
			}
			w.setOwnKey(ownKeyFix)
			_, err = w.run()
			must(t, err)
		})
	}
}

// TestMintedModeStoresTheKey: provider-identity rotate makes the own key from
// the bootstrap key, under one request id per deployment, and the run stores
// it with its identity; a second run keeps it.
func TestMintedModeStoresTheKey(t *testing.T) {
	w := newWorld(t, "local", "minted")
	_, err := w.run()
	must(t, err)
	var in map[string]interface{}
	if len(w.rotates) != 1 || json.Unmarshal(w.rotates[0], &in) != nil ||
		in["requestId"] != "ownership-pivot-"+deployment || in["deploymentId"] != deployment || in["sovereignFqdn"] != "t42.omani.works" {
		t.Fatalf("%d rotates, the first with the input %v", len(w.rotates), in)
	}
	rec := w.kv["catalyst/cloud/local/sovereign"]
	creds, _ := rec["credentials"].(map[string]interface{})
	if rec["mode"] != "minted" || rec["keyId"] != "key-1" || rec["identity"] != "sovereign-"+deployment || creds["secret_key"] != ownKeyFix["secret_key"] {
		t.Errorf("the stored key %v", rec)
	}
	if _, err := w.run(); err != nil || len(w.rotates) != 1 {
		t.Errorf("the second run rotated again (%d) or failed: %v", len(w.rotates), err)
	}
}

// TestRefusals are the runs that stop on a value they cannot use: of the kit,
// the custody bundle or provider-identity. None is a wait, none runs
// OpenTofu, pushes or changes the own key, and a kit refusal precedes login.
func TestRefusals(t *testing.T) {
	kit := func(key, value string) func(*world) {
		return func(w *world) { w.cms["flux-system/sovereign-variables"][key] = value }
	}
	bundle := func(key, value string) func(*world) { return func(w *world) { w.kv[custodyPath][key] = value } }
	answer := func(s string) func(*world) { return func(w *world) { w.identity = s } }
	fail := func(point string) func(*world) { return func(w *world) { w.failAt = point } }
	boot, _ := json.Marshal(map[string]interface{}{"credentials": bootKey})
	cases := []struct {
		name, mode string
		prep       func(*world)
		want       string
	}{
		{"kit: no bucket", "supplied", kit("OBJECT_STORAGE_BUCKET", ""), "has no value OBJECT_STORAGE_BUCKET"},
		{"kit: a quote", "supplied", kit("OBJECT_STORAGE_ENDPOINT", `https://x"}`), "holds a character a run does not write"},
		{"kit: a template", "supplied", kit("OBJECT_STORAGE_REGION", `${file("/etc/passwd")}`), "holds a character a run does not write"},
		{"kit: an unsafe address", "supplied", kit("GITOPS_REPO_URL", "http://x/ y"), "holds a character a run does not write"},
		{"kit: an unknown mode", "supplied", kit("CLOUD_CREDENTIAL_MODE", "borrowed"), "it is minted or supplied"},
		{"kit: not a pack", "supplied", kit("PROVIDER", "../huawei"), "is not the name of a provider pack"},
		{"kit: no status ConfigMap", "supplied", func(w *world) { delete(w.cms, "catalyst/self-sovereign-cutover-status") }, "the cutover creates it before its first step"},
		{"bundle: another deployment", "supplied", bundle("deploymentId", "dep-other"), `is of deployment "dep-other"`},
		{"bundle: no state", "supplied", bundle("files", `{}`), "holds no file terraform.tfstate"},
		{"bundle: files not JSON", "supplied", bundle("files", `x`), "is not a JSON object of files"},
		{"bundle: not base64", "supplied", bundle("files", `{"terraform.tfstate":"%%"}`), "is not base64"},
		{"bundle: none", "supplied", func(w *world) { delete(w.kv, custodyPath) }, "the parent stores it at the hand-over"},
		{"minted: over a value it did not write", "minted", func(w *world) { w.kv[w.ownPath()] = map[string]interface{}{"note": "x"} }, "does not write a minted key over a value it did not write"},
		{"minted: the pack cannot mint", "minted", fail("rotate-unsupported"), "cannot mint an identity; set CLOUD_CREDENTIAL_MODE to supplied"},
		{"minted: rotate failed", "minted", fail("rotate"), "provider-identity rotate exited 1"},
		{"minted: rotate answered the bootstrap key", "minted", answer(string(boot)), "answered the bootstrap key"},
		{"minted: rotate answered a part of a key", "minted", answer(`{"credentials":{"access_key":"OWNAK3H8P1R6TFIXTURE"}}`), "answered a key without the credential"},
		{"minted: rotate answered no JSON", "minted", answer("Error"), "answered no JSON object"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t, "local", c.mode)
			if c.mode == "supplied" {
				w.setOwnKey(ownKeyFix)
			}
			own := w.ownPath()
			c.prep(w)
			prev, had := w.kv[own]
			_, err := w.run()
			if err == nil || !strings.Contains(err.Error(), c.want) || errors.Is(err, ops.ErrTransient) {
				t.Fatalf("want the refusal %q, not a wait; got %v", c.want, err)
			}
			if cur, has := w.kv[own]; has != had || !reflect.DeepEqual(cur, prev) || len(w.tofuArgs) != 0 || len(w.pushes) != 0 {
				t.Errorf("the refused run left the own key %v, ran tofu %v or pushed %d times", cur, w.tofuArgs, len(w.pushes))
			}
			if strings.HasPrefix(c.name, "kit: ") && w.logins != 0 {
				t.Error("the run logged in with a kit it refuses")
			}
		})
	}
}

// TestResumeAfterAFailureAtEachPoint stops a run at each point it can fail,
// runs it again, and runs it a third time: the second converges, the third
// does nothing, and the bucket never receives a second, different state.
func TestResumeAfterAFailureAtEachPoint(t *testing.T) {
	points := []string{"login", "rotate", "put-own-key", "patch:credential-install", "pull", "push", "push-written",
		"pull-after-push", "patch:state-push", "init-module", "plan", "show", "patch:plan-gate", "git", "patch:base-inputs", "patch:base-commit"}
	for _, point := range points {
		t.Run(point, func(t *testing.T) {
			w := newWorld(t, "local", "minted")
			w.planExit = 2
			w.failAt = point
			if _, err := w.run(); err == nil || w.failAt != "" {
				t.Fatalf("the run passed (%v) or never reached the failure at %s", err, point)
			}
			_, err := w.run()
			must(t, err)
			if st := w.status(); st["pivot.credential-install"]+st["pivot.state-push"]+st["pivot.plan-gate"] != "donedonedone" {
				t.Errorf("the second run left the status %v", st)
			}
			args, rotates := len(w.tofuArgs), len(w.rotates)
			ev, err := w.run()
			must(t, err)
			for _, a := range w.tofuArgs[args:] {
				if a[0] != "init" && strings.Join(a[:min(2, len(a))], " ") != "state pull" {
					t.Errorf("the third run ran tofu %v", a)
				}
			}
			for _, e := range ev {
				if !strings.Contains(e, ": done before; ") {
					t.Errorf("the third run did %q", e)
				}
			}
			// The KV holds the custody bundle, one own key and the secret
			// inputs; a pack without a map of cloud values writes no more.
			if st := w.status(); st["pivot.base-inputs"]+st["pivot.base-commit"] != "donedone" || len(w.peer) != 0 || len(w.repo.Commits()) != 1 {
				t.Errorf("the base steps left the status %v, %d peer values, %d commits", st, len(w.peer), len(w.repo.Commits()))
			}
			if len(w.rotates) != rotates || len(w.rotates) > 2 || len(w.pushes) != 1 || len(w.kv) != 3 {
				t.Errorf("%d rotates (%d before the third run), %d pushes, %d KV values", len(w.rotates), rotates, len(w.pushes), len(w.kv))
			}
		})
	}
}

// TestADoneMarkThatNoLongerHoldsIsCleared: a sub-step marked done whose
// check fails loses its mark before it runs again. state-push runs again
// when the bucket holds no state, a lower serial or another lineage, and
// checks what the bucket holds after its push; the plan gate runs again
// when the pushed serial or the running revision is not the one it planned.
func TestADoneMarkThatNoLongerHoldsIsCleared(t *testing.T) {
	w := newWorld(t, "huawei", "supplied")
	w.setOwnKey(ownKeyFix)
	step := func(want string, fails bool) {
		t.Helper()
		ev, err := w.run()
		got := strings.Join(ev, "\n")
		if err != nil {
			got += "\n" + err.Error()
		}
		if (err != nil) != fails || !strings.Contains(got, want) {
			t.Fatalf("want %q (a failure: %v), got %v: %q", want, fails, err, ev)
		}
	}
	// OpenTofu wrote serial 12 over the bootstrap state's 9: it is kept.
	w.bucket = stateDoc(lineageFix, 12, 3)
	step("not lower than the bootstrap state's 9; nothing pushed", false)
	// The bucket was emptied, and the push of serial 9 fails once.
	w.bucket, w.failAt = nil, "push"
	step("state-push: done before, but "+stateKey+" holds no state; it runs again", true)
	if st := w.status(); st["pivot.state-push"] != "" || st["pivot.credential-install"] != "done" {
		t.Errorf("after a failed push over an emptied bucket the status is %v", st)
	}
	step(`plan-gate: done before, but it was made on serial "12" of the state and the pushed serial is "9"; it runs again`, false)
	w.cms["flux-system/sovereign-release"]["GITOPS_REVISION"] = "v1.5.0"
	step(`plan-gate: done before, but it was made at revision "v1.4.0" and the running revision is v1.5.0; it runs again`, false)
	// The bucket went back to serial 4, and a push answers success but
	// writes nothing.
	w.bucket, w.failAt = stateDoc(lineageFix, 4, 1), "push-lost"
	step("after the push "+stateKey+" does not hold lineage "+lineageFix+" at serial 9 or higher", true)
	step("state-push: pushed over serial 4 of the same lineage", false)
	w.bucket = stateDoc("another-lineage", 30, 2)
	step("holds lineage another-lineage with 2 resources", true)
	if st := w.status(); len(w.pushes) != 2 || !bytes.Equal(w.pushes[0], w.pushes[1]) || st[keyPlanRevision] != "v1.5.0" || st[keyPlanSerial] != "9" {
		t.Errorf("%d pushes, status %v", len(w.pushes), st)
	}
}

// TestWorkFolderMustBeInMemory: the run refuses a work folder on a disk
// before it logs in or reads the custody bundle.
func TestWorkFolderMustBeInMemory(t *testing.T) {
	disk, err := os.Getwd()
	must(t, err)
	if mem, err := inMemory(disk); err != nil || mem {
		t.Skipf("the test folder %s is in memory (%v): no disk folder to refuse", disk, err)
	}
	w := newWorld(t, "huawei", "supplied")
	w.setOwnKey(ownKeyFix)
	w.cfg.anyDisk, w.cfg.workdir = false, disk
	_, err = w.run()
	if err == nil || !strings.Contains(err.Error(), "is not in memory (tmpfs): the bootstrap state would be written to a disk in clear") {
		t.Fatalf("want the refusal of a disk folder, got %v", err)
	}
	if w.logins != 0 || len(w.tofuArgs) != 0 {
		t.Errorf("the refused run logged in %d times and ran tofu %v", w.logins, w.tofuArgs)
	}
	if mem, _ := inMemory("/dev/shm"); mem {
		w.cfg.workdir = "/dev/shm"
		_, err := w.run()
		must(t, err)
	}
}

// TestSubstitute: the own key takes the bootstrap key's place by value; a
// bootstrap value left inside a longer value refuses the plan.
func TestSubstitute(t *testing.T) {
	out, err := substitute(custodyTfvars(), bootKey, ownKeyFix)
	must(t, err)
	var got map[string]interface{}
	must(t, json.Unmarshal(out, &got))
	if got["huawei_access_key"] != ownKeyFix["access_key"] || got["huawei_secret_key"] != ownKeyFix["secret_key"] ||
		got["huawei_project_id"] != bootKey["project_id"] || got["dynadot_key"] != dynadotFix {
		t.Errorf("substituted %v", got)
	}
	for name, doc := range map[string]string{
		"inside a longer value": `{"url":"https://x/?sk=boot-sk/Fixture+Value=0001"}`,
		"inside a list":         `{"cfg":["a","k=boot-sk/Fixture+Value=0001"]}`,
	} {
		if _, err := substitute([]byte(doc), bootKey, ownKeyFix); err == nil || !strings.Contains(err.Error(), "inside a longer value") {
			t.Errorf("%s: want a refusal, got %v", name, err)
		}
	}
	twin := map[string]string{"a": "same-value", "b": "same-value"}
	if _, err := substitute([]byte(`{"x":"same-value"}`), twin, map[string]string{"a": "one", "b": "two"}); err == nil {
		t.Error("two bootstrap credentials of one value and two own values were substituted")
	}
	if _, err := substitute([]byte(`[1]`), bootKey, ownKeyFix); err == nil {
		t.Error("a variables file that is not an object was read")
	}
}

// TestFlags: the defaults are the Job's paths, and an argument after the
// flags is refused.
func TestFlags(t *testing.T) {
	cfg := config{}
	fs, tofu, identity := flags(&cfg, &bytes.Buffer{})
	must(t, fs.Parse(nil))
	want := config{statusName: "self-sovereign-cutover-status", workdir: "/work", baoAddr: "https://openbao.openbao.svc.cluster.local:8202",
		caFile: "/etc/openbao-listener-ca/ca.crt", peerCAFile: "/etc/openbao-listener-peer-ca/ca.crt", baoRole: "sovereign-ops", jwtFile: "/var/run/secrets/openbao/token", bucketCreds: "/var/run/secrets/openova/object-storage",
		bootstrapCreds: "/var/run/secrets/openova/bootstrap-credential", gitURL: "http://gitea-http.gitea.svc.cluster.local:3000",
		repo: "openova/sovereign-regions", gitTokenSecret: "catalyst-system/catalyst-gitea-token/token", kubeconfigDir: "/secondary-kubeconfigs"}
	if cfg != want || *tofu != "tofu" || *identity != "provider-identity" {
		t.Errorf("defaults %+v %s %s, want %+v", cfg, *tofu, *identity, want)
	}
	// Each flag sets its field.
	cfg = config{}
	fs, _, _ = flags(&cfg, &bytes.Buffer{})
	must(t, fs.Parse([]string{"--bucket-credentials-secret", "flux-system/object-storage", "--bootstrap-credentials-secret", "flux-system/cloud-credentials",
		"--git-url", "http://gitea.test", "--repo", "o/r", "--git-token-secret", "a/b/c"}))
	if cfg.bucketSecret != "flux-system/object-storage" || cfg.bootstrapSecret != "flux-system/cloud-credentials" || cfg.gitURL != "http://gitea.test" ||
		cfg.repo != "o/r" || cfg.gitTokenSecret != "a/b/c" {
		t.Errorf("flags %+v", cfg)
	}
	if _, err := Main(context.Background(), []string{"extra"}, &bytes.Buffer{}); err == nil || err.Error() != usage {
		t.Errorf("an extra argument: %v", err)
	}
}

// TestStatePushTakesTheSecondCloudsState: the custody bundle of a Sovereign of
// two clouds holds the second provider group below <deployment>~r1. state-push
// moves its states to keys of their own, records their serials and lineages,
// and says what is not taken over of a group without stopping.
func TestStatePushTakesTheSecondCloudsState(t *testing.T) {
	const (
		dir     = deployment + "~r1"
		lineage = "9c8b7a6d-0000-4000-8000-000000000a55"
		key     = "tofu-state/sovereign-base-r1/terraform.tfstate"
		unitAt  = "tofu-state/sovereign-base-r1-network/terraform.tfstate"
	)
	w := newWorld(t, "huawei", "supplied")
	w.setOwnKey(ownKeyFix)
	mixedWorld(w, "")
	state, unit := stateDoc(lineage, 6, 4), stateDoc("unit-lineage-of-the-second-cloud", 2, 1)
	w.addCustody(map[string][]byte{
		dir + "/terraform.tfstate":                    state,
		dir + "/terraform.tfstate.backup":             stateDoc(lineage, 5, 4),
		dir + "/tofu.auto.tfvars.json":                []byte(`{"region":"second"}`),
		dir + "/tofu-state/network/terraform.tfstate": unit,
		deployment + "~r2/tofu.auto.tfvars.json":      []byte(`{}`),
		"dep-other~r1/terraform.tfstate":              stateDoc("of-another-deployment", 1, 1),
	})
	ev, err := w.run()
	must(t, err)
	if !bytes.Equal(w.buckets[key], state) || !bytes.Equal(w.buckets[unitAt], unit) || len(w.buckets) != 2 {
		t.Fatalf("the bucket holds the keys %v, not the two states of the second cloud", reflect.ValueOf(w.buckets).MapKeys())
	}
	if len(w.pushes) != 1 || !bytes.Equal(w.bucket, stateDoc(lineageFix, 9, 3)) {
		t.Errorf("the base state was pushed %d times or is not the first group's", len(w.pushes))
	}
	st := w.status()
	for k, v := range map[string]string{
		"pivot.group.r1.stateSerial": "6", "pivot.group.r1.stateLineage": lineage, "pivot.group.r1.stateResources": "4",
		"pivot.group.r1.unit.network.stateSerial": "2", keyStateSerial: "9", keyStateLineage: lineageFix,
		"pivot.groupStates":  `["` + dir + `/terraform.tfstate","` + dir + `/tofu-state/network/terraform.tfstate"]`,
		"pivot.notTakenOver": `["` + dir + `: its state is in the bucket, and no base Workspace of its region reads it","` + deployment + `~r2: the custody bundle holds no terraform.tfstate of it"]`,
	} {
		if st[k] != v {
			t.Errorf("status %s = %q, want %q", k, st[k], v)
		}
	}
	if len(ev) != 5 || !strings.Contains(ev[1], "pushed to the empty "+key) || !strings.Contains(ev[1], "not taken over: "+dir+": ") ||
		!strings.Contains(ev[1], "not taken over: "+deployment+"~r2: ") {
		t.Errorf("evidence %q", ev)
	}

	// A later run finds both in the bucket, and one that lost the second
	// cloud's state, or an older record without the groups, pushes again.
	ev, err = w.run()
	must(t, err)
	if !strings.Contains(ev[1], ": done before; ") || !strings.Contains(ev[1], key+" holds lineage "+lineage+" at serial 6") || w.unitPush[key] != 1 {
		t.Errorf("a second run: %q, %d pushes", ev[1], w.unitPush[key])
	}
	delete(w.buckets, key)
	_, err = w.run()
	must(t, err)
	if !bytes.Equal(w.buckets[key], state) || w.unitPush[key] != 2 {
		t.Errorf("the lost state is not back at %s", key)
	}
	delete(st, "pivot.groupStates")
	ev, err = w.run()
	must(t, err)
	if strings.Contains(ev[1], ": done before; ") || w.status()["pivot.groupStates"] == "" || w.unitPush[key] != 2 {
		t.Errorf("a status without the record of the groups: %q", ev[1])
	}
}

// TestStatePushOfOneCloudRecordsNoGroup: a deployment of one provider moves
// its base state alone.
func TestStatePushOfOneCloudRecordsNoGroup(t *testing.T) {
	w := newWorld(t, "huawei", "supplied")
	w.setOwnKey(ownKeyFix)
	ev, err := w.run()
	must(t, err)
	if st := w.status(); st["pivot.groupStates"] != "[]" || st["pivot.notTakenOver"] != "[]" || len(w.buckets) != 0 || strings.Contains(ev[1], "not taken over") {
		t.Errorf("status %v, %d further states, evidence %q", st, len(w.buckets), ev[1])
	}
}
