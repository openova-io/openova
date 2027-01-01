package pivot

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ownerwait"
)

// The bootstrap run of the fixture's second cloud: its folder in the custody
// bundle, its key, and the key its owner puts in that one's place.
const (
	awsFolder  = deployment + "~r1/"
	awsLineage = "9c3e1d00-aws-lineage"
	awsKeyName = "tofu-state/sovereign-base-r1/terraform.tfstate"
	awsUnitKey = "tofu-state/sovereign-base-r1-edge/terraform.tfstate"
)

var (
	awsKeyFix = map[string]string{"aws_access_key": "AWSBOOTAK0008FIXTURE", "aws_secret_key": "aws-boot-sk/Fixture+Value=0008"}
	awsOwnFix = map[string]string{"aws_access_key": "AWSOWNAK00009FIXTURE", "aws_secret_key": "aws-own-sk/Fixture+Value=0009"}
)

func awsTfvars() []byte {
	b, _ := json.Marshal(map[string]interface{}{"aws_access_key": awsKeyFix["aws_access_key"], "aws_secret_key": awsKeyFix["aws_secret_key"],
		"dynadot_key": dynadotFix, "region": "cloud-region-2",
		"regions": []map[string]string{{"code": peerID, "cloud_region": "cloud-region-2"}}})
	return b
}

// awsProfile is the profile.yaml of the repository's aws pack.
func awsProfile(t *testing.T) string {
	b, err := os.ReadFile(filepath.Join(repoRoot, "infra", "providers", "aws", "profile.yaml"))
	must(t, err)
	return string(b)
}

// twoClouds is the mixed world whose aws pack has the bootstrap unit edge.
func twoClouds(t *testing.T) *world {
	w := newWorld(t, "huawei", "supplied")
	w.setOwnKey(ownKeyFix)
	mixedWorld(w, "")
	w.packs["aws"]["pack.yaml"] = "spec:\n  bootstrapUnits: [edge]\n"
	w.packs["aws"]["day2/edge/main.tf"] = "# the unit\n"
	w.addCustody(map[string][]byte{awsFolder + "tofu-state/edge/terraform.tfstate": stateDoc(awsLineage+"-edge", 2, 1),
		awsFolder + "tofu-state/edge/" + varsName: awsTfvars()})
	return w
}

// The pivot takes over the state of every cloud: each is in the Sovereign's own
// bucket and planned there, in its own pack, with its own key, and the Sovereign
// keeps that key and the variables.
func TestThePivotTakesOverEveryCloud(t *testing.T) {
	w := twoClouds(t)
	ev, err := w.run()
	must(t, err)
	for key, want := range map[string][]byte{awsKeyName: stateDoc(awsLineage, 5, 2), awsUnitKey: stateDoc(awsLineage+"-edge", 2, 1), stateKey: stateDoc(lineageFix, 9, 3)} {
		if string(w.at(key)) != string(want) {
			t.Errorf("the bucket's %s holds %s", key, w.at(key))
		}
	}
	pl := w.plans[awsKeyName]
	if pl.n != 1 || !strings.HasSuffix(pl.dir, "/infra/providers/aws") || !strings.Contains(string(pl.vars), awsKeyFix["aws_access_key"]) ||
		strings.Contains(string(pl.vars), ownKeyFix["access_key"]) {
		t.Errorf("the plan of the second cloud: %d times in %s with %s", pl.n, pl.dir, pl.vars)
	}
	if first := w.plans[stateKey]; first.n != 1 || !strings.HasSuffix(first.dir, "/infra/providers/huawei") {
		t.Errorf("the plan of the first cloud: %d times in %s", first.n, first.dir)
	}
	rec := w.kv[OwnKeyPath("aws")]
	if creds, _ := rec["credentials"].(map[string]interface{}); creds["aws_secret_key"] != awsKeyFix["aws_secret_key"] || rec[fieldOrigin] != originCreation {
		t.Errorf("the Sovereign holds no key of its second cloud, or not as the one of its creation")
	}
	if _, marked := rec[fieldShared]; marked || !Shared(rec, "aws", awsKeyFix) || w.kv[SharedListPath("aws")] != nil {
		t.Errorf("the key of the second cloud has a mark, is on a list or counts as the Sovereign's alone")
	}
	for _, name := range []string{"sovereign-base-r1", "sovereign-base-r1-edge"} {
		if got, _ := w.kv[GroupInputsPath(name)]["variables"].(string); !reflect.DeepEqual(asJSON(t, got), asJSON(t, string(awsTfvars()))) {
			t.Errorf("the Sovereign does not keep the variables of %s", name)
		}
	}
	want, err := CloudGroups([]string{selfFix, peerID}, map[string]string{selfFix: "huawei", peerID: "aws"}, selfFix, "huawei")
	must(t, err)
	states, err := TakenOver(w.status(), want)
	if err != nil || len(states) != 2 || states[0].Serial != 5 || states[0].Lineage != awsLineage || states[1].Unit != "edge" {
		t.Errorf("the status says of the second cloud: %+v %v", states, err)
	}
	if !strings.Contains(ev[1], awsKeyName) || !strings.Contains(ev[2], "cloud group r1 (aws) passed") {
		t.Errorf("the evidence does not name the second cloud: %q", ev)
	}
	st, _ := json.Marshal(w.status())
	w.noSecret(string(st)+strings.Join(ev, "\n"), "the status or the evidence")

	// A later run finds all of it and does nothing again.
	ev, err = w.run()
	must(t, err)
	if w.plans[awsKeyName].n != 1 || w.unitPush[awsKeyName] != 1 || !strings.Contains(ev[2], "done before; ") || !strings.Contains(ev[2], "cloud group r1 (aws)") {
		t.Errorf("a later run: %d plans, %d pushes, evidence %q", w.plans[awsKeyName].n, w.unitPush[awsKeyName], ev)
	}
}

func asJSON(t *testing.T, s string) (v interface{}) {
	t.Helper()
	must(t, json.Unmarshal([]byte(s), &v))
	return v
}

// A cloud that is not taken over stops the pivot with the name of its group,
// and its step is not done.
func TestACloudThatIsNotTakenOverStopsThePivot(t *testing.T) {
	for _, c := range []struct {
		name string
		prep func(*world)
		step string
		want string
	}{
		{"no state in the bundle", func(w *world) { w.addCustody(map[string][]byte{awsFolder + "terraform.tfstate": nil}) }, stepPush, "holds no file " + awsFolder + "terraform.tfstate"},
		{"no state of a unit", func(w *world) {
			w.addCustody(map[string][]byte{awsFolder + "tofu-state/edge/terraform.tfstate": nil})
		}, stepPush, "holds no file"},
		{"a state that is none", func(w *world) {
			w.addCustody(map[string][]byte{awsFolder + "terraform.tfstate": []byte("{}")})
		}, stepPush, awsFolder},
		{"another state in the bucket", func(w *world) { w.buckets = map[string][]byte{awsKeyName: stateDoc("other", 1, 1)} }, stepPush, "another state is there"},
		{"no pack of the provider", func(w *world) { delete(w.packs["aws"], "main.tf") }, stepPush, "cloud group r1 (aws)"},
		{"a cloud the kit does not name", func(w *world) {
			w.addCustody(map[string][]byte{deployment + "~r2/terraform.tfstate": stateDoc("third", 1, 1)})
		}, stepPush, "~r2 of a further cloud"},
		{"a plan that destroys", func(w *world) {
			w.shows = map[string]string{awsKeyName: `{"errored":false,"resource_changes":[{"address":"aws_vpc.main","change":{"actions":["delete"]}}]}`}
		}, stepPlan, "cloud group r1 (aws): refused, nothing applied"},
		{"a plan that fails", func(w *world) { w.failAt = "plan:" + awsKeyName }, stepPlan, "cloud group r1 (aws): refused, nothing applied"},
		{"no variables", func(w *world) { w.addCustody(map[string][]byte{awsFolder + varsName: nil}) }, stepPlan, "cloud group r1 (aws)"},
		{"no variables of a unit", func(w *world) {
			w.addCustody(map[string][]byte{awsFolder + "tofu-state/edge/" + varsName: nil})
		}, stepPlan, "the bootstrap unit edge"},
		{"a key in no place", func(w *world) {
			keylessArchive(w)
			delete(w.up[peerID].data[bringUpSecret], "aws-secret-access-key")
		}, stepPlan, "cloud group r1 (aws): no place holds a whole cloud key of the aws pack"},
		{"no Secret of the key in the region", func(w *world) {
			keylessArchive(w)
			delete(w.up[peerID].data, bringUpSecret)
		}, stepPlan, "cloud group r1 (aws): its variables hold no whole cloud key: region " + peerID},
		{"half a key at the Sovereign's path", func(w *world) {
			w.kv[OwnKeyPath("aws")] = map[string]interface{}{"credentials": map[string]interface{}{"aws_access_key": "x"}}
		}, stepPlan, "cloud group r1 (aws)"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := twoClouds(t)
			c.prep(w)
			before := w.kv[OwnKeyPath("aws")]
			_, err := w.run()
			if err == nil || !strings.HasPrefix(err.Error(), c.step+": ") || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error %v, want one of %s with %q", err, c.step, c.want)
			}
			w.noSecret(err.Error(), "the error")
			if w.status()[subKey(c.step)] == "done" {
				t.Errorf("the step %s is done", c.step)
			}
			if !reflect.DeepEqual(w.kv[OwnKeyPath("aws")], before) || w.kv[GroupInputsPath("sovereign-base-r1")] != nil {
				t.Errorf("a refused run wrote a key or variables of the second cloud")
			}
			if strings.HasPrefix(c.name, "no state") && len(w.pushes) != 0 {
				t.Errorf("a state was pushed although one of the bundle is missing")
			}
		})
	}
}

// The key the owner wrote for the second cloud is the one it is planned with,
// and the run writes nothing over it; another one written later is planned too.
func TestTheOwnersKeyOfTheSecondCloudIsKept(t *testing.T) {
	w := twoClouds(t)
	raw := map[string]interface{}{}
	for k, v := range awsOwnFix {
		raw[k] = v
	}
	mine := map[string]interface{}{"credentials": raw, "note": "the owner's"}
	w.kv[OwnKeyPath("aws")] = maps.Clone(mine)
	_, err := w.run()
	must(t, err)
	if !reflect.DeepEqual(w.kv[OwnKeyPath("aws")], mine) {
		t.Errorf("the run wrote over the owner's key")
	}
	for _, name := range []string{"sovereign-base-r1", "sovereign-base-r1-edge"} {
		kept, _ := w.kv[GroupInputsPath(name)]["variables"].(string)
		for f, v := range awsOwnFix {
			if got, _ := asJSON(t, kept).(map[string]interface{}); got[f] != v {
				t.Errorf("the variables of %s hold another %s than the owner's", name, f)
			}
		}
	}
	vars := string(w.plans[awsKeyName].vars)
	if !strings.Contains(vars, awsOwnFix["aws_access_key"]) || strings.Contains(vars, awsKeyFix["aws_access_key"]) {
		t.Errorf("the plan did not run with the owner's key")
	}
	back := map[string]interface{}{}
	for k, v := range awsKeyFix {
		back[k] = v
	}
	w.kv[OwnKeyPath("aws")] = map[string]interface{}{"credentials": back}
	_, err = w.run()
	must(t, err)
	if w.plans[awsKeyName].n != 2 || !strings.Contains(string(w.plans[awsKeyName].vars), awsKeyFix["aws_access_key"]) {
		t.Errorf("another key at the path was not planned: %d plans", w.plans[awsKeyName].n)
	}
}

// setAwsKey writes creds to the own path of the second cloud, as the route does.
func setAwsKey(w *world, creds map[string]string) {
	w.kv[OwnKeyPath("aws")] = map[string]interface{}{"credentials": jsonMap(creds), "mode": "supplied"}
}

func awsKeyIs(t *testing.T, w *world, want map[string]string) {
	t.Helper()
	held, _ := w.kv[OwnKeyPath("aws")]["credentials"].(map[string]interface{})
	if held["aws_access_key"] != want["aws_access_key"] || held["aws_secret_key"] != want["aws_secret_key"] {
		t.Error("the second cloud has another key at its path")
	}
}

// A key the second cloud refuses does not stop the pivot while the key it was
// created with works: that one takes its place, and the refused one is kept.
func TestADeadKeyOfTheSecondCloudGivesWayToTheFirstOne(t *testing.T) {
	w := twoClouds(t)
	setAwsKey(w, awsOwnFix)
	w.refuse = map[string]bool{awsOwnFix["aws_access_key"]: true}
	ev, err := w.run()
	must(t, err)
	awsKeyIs(t, w, awsKeyFix)
	rec := w.kv[OwnKeyPath("aws")]
	if rec[fieldOrigin] != originCreation || !Shared(rec, "aws", awsKeyFix) {
		t.Errorf("the key's record: origin %v", rec[fieldOrigin])
	}
	aside, _ := w.kv[setAsidePath("aws")]["value"].(map[string]interface{})
	if creds, _ := aside["credentials"].(map[string]interface{}); creds["aws_secret_key"] != awsOwnFix["aws_secret_key"] || w.kv[setAsidePath("huawei")] != nil {
		t.Error("the refused key is not kept")
	}
	if vars := string(w.plans[awsKeyName].vars); !strings.Contains(vars, awsKeyFix["aws_access_key"]) || strings.Contains(vars, awsOwnFix["aws_access_key"]) {
		t.Error("the plan did not run with the key the cloud accepts")
	}
	var notice struct{ Reason, Provider, Detail string }
	must(t, json.Unmarshal([]byte(w.status()[KeyCloudKeyNotice]), &notice))
	if notice.Reason != CloudKeyRefused || notice.Provider != "aws" || !strings.Contains(notice.Detail, "the cloud aws refuses") {
		t.Errorf("notice %+v", notice)
	}
	if w.status()[ownerwait.KeyRequest] != "" || !strings.Contains(strings.Join(ev, "\n"), "took its place") {
		t.Errorf("request %q, evidence %q", w.status()[ownerwait.KeyRequest], ev)
	}
	st, _ := json.Marshal(w.status())
	w.noSecret(string(st)+strings.Join(ev, "\n"), "the status or the evidence")
}

// Only when the second cloud refuses every key does the step fail. The request
// it leaves names that cloud and its fields, nothing is written, and the key the
// route then stores is the one the next run takes.
func TestARefusedSecondCloudAsksForItsOwnKey(t *testing.T) {
	for _, held := range []bool{false, true} {
		w := twoClouds(t)
		w.refuse = map[string]bool{awsKeyFix["aws_access_key"]: true, awsOwnFix["aws_access_key"]: true}
		if held {
			setAwsKey(w, awsOwnFix)
		}
		_, err := w.run()
		if err == nil || !strings.HasPrefix(err.Error(), stepPlan+": cloud group r1 (aws): ") || !strings.Contains(err.Error(), "the cloud aws refuses the key the cloud was created with") {
			t.Fatalf("run: %v", err)
		}
		w.noSecret(err.Error(), "the error")
		if got := w.status()[ownerwait.KeyRequest]; got != `{"fields":["aws_access_key","aws_secret_key"],"provider":"aws"}` {
			t.Errorf("the request for a key: %q", got)
		}
		if held {
			awsKeyIs(t, w, awsOwnFix)
		} else if w.kv[OwnKeyPath("aws")] != nil {
			t.Error("a refused key was stored")
		}
		if w.kv[setAsidePath("aws")] != nil || w.plans[awsKeyName].n != 0 || w.kv[GroupInputsPath("sovereign-base-r1")] != nil {
			t.Error("a run without a key planned or wrote")
		}
		third := map[string]string{"aws_access_key": "AWSTHIRD0007FIXTURE", "aws_secret_key": "aws-third-sk"}
		setAwsKey(w, third)
		_, err = w.run()
		must(t, err)
		awsKeyIs(t, w, third)
		if w.status()[ownerwait.KeyRequest] != "" || w.plans[awsKeyName].n != 1 {
			t.Errorf("request %q after a key that works, %d plans", w.status()[ownerwait.KeyRequest], w.plans[awsKeyName].n)
		}
	}
}

// A cloud that does not answer has refused nothing: no request, no fallback.
func TestASecondCloudThatDoesNotAnswerIsAskedAgain(t *testing.T) {
	for _, written := range []bool{true, false} {
		w := twoClouds(t)
		if written {
			setAwsKey(w, awsOwnFix)
		}
		w.silent = "aws"
		_, err := w.run()
		if !errors.Is(err, ops.ErrTransient) || w.status()[ownerwait.KeyRequest] != "" || w.kv[setAsidePath("aws")] != nil {
			t.Errorf("a key written by the owner %v: %v, request %q", written, err, w.status()[ownerwait.KeyRequest])
		}
	}
}

// The plan passed, and the key of the second cloud died since: with a request
// open the cloud is asked again, and the step runs again with one that works.
func TestAKeyOfTheSecondCloudThatDiesAfterThePlanIsReplaced(t *testing.T) {
	w := twoClouds(t)
	setAwsKey(w, awsOwnFix)
	_, err := w.run()
	must(t, err)
	w.refuse = map[string]bool{awsOwnFix["aws_access_key"]: true}
	probes := len(w.probes)
	_, err = w.run()
	must(t, err)
	if len(w.probes) != probes {
		t.Errorf("%d probes after a plan without a request", len(w.probes)-probes)
	}
	w.status()[ownerwait.KeyRequest] = `{"provider":"aws","fields":["aws_access_key"]}`
	_, err = w.run()
	must(t, err)
	awsKeyIs(t, w, awsKeyFix)
	if w.plans[awsKeyName].n != 2 || w.status()[ownerwait.KeyRequest] != "" {
		t.Errorf("%d plans, request %q", w.plans[awsKeyName].n, w.status()[ownerwait.KeyRequest])
	}
}

// A state of the bootstrap run's lineage and serial with other resources is not
// that state: the step stops, whether the bucket held it before the first push
// or it came there since. One OpenTofu wrote at a higher serial is the newer one.
func TestAnEmptiedStateAtTheSameSerialIsNoticed(t *testing.T) {
	emptied := stateDoc(awsLineage+"-edge", 2, 0)
	w := twoClouds(t)
	w.buckets, w.unitPush = map[string][]byte{awsUnitKey: emptied}, map[string]int{}
	_, err := w.run()
	if err == nil || !strings.HasPrefix(err.Error(), stepPush+": ") || !strings.Contains(err.Error(), awsUnitKey+" holds lineage "+awsLineage+"-edge at serial 2 with 0 resources") {
		t.Errorf("before the first push: %v", err)
	}
	if string(w.buckets[awsUnitKey]) != string(emptied) || w.status()[subKey(stepPush)] == "done" {
		t.Error("the state was pushed over, or the step is done")
	}

	w = twoClouds(t)
	_, err = w.run()
	must(t, err)
	w.buckets[awsUnitKey] = emptied
	if _, err = w.run(); err == nil || !strings.Contains(err.Error(), awsUnitKey) {
		t.Errorf("after the push: %v", err)
	}
	// A state that lost its content after the Sovereign itself had moved it on.
	w = twoClouds(t)
	w.buckets, w.unitPush = map[string][]byte{awsUnitKey: stateDoc(awsLineage+"-edge", 4, 1)}, map[string]int{}
	_, err = w.run()
	must(t, err)
	w.buckets[awsUnitKey] = stateDoc(awsLineage+"-edge", 4, 0)
	if _, err = w.run(); err == nil || !strings.Contains(err.Error(), awsUnitKey) {
		t.Errorf("at the recorded higher serial: %v", err)
	}
	w.buckets[awsUnitKey] = stateDoc(awsLineage+"-edge", 5, 0)
	_, err = w.run()
	must(t, err)
}

// The sum speaks of the resources and their attributes, not of how the document
// is written.
func TestTheSumOfAState(t *testing.T) {
	sum := func(resources string) string {
		s, err := parseState([]byte(`{"version":4,"serial":1,"lineage":"l","resources":[` + resources + `]}`))
		must(t, err)
		out, err := s.sum()
		must(t, err)
		return out
	}
	const a, b = `{"mode":"managed","type":"t","name":"a","instances":[{"attributes":{"id":"1","n":12345678901234567890}}]}`, `{"mode":"managed","type":"t","name":"b","instances":[]}`
	same := `{"instances":[{"schema_version":1,"sensitive_attributes":[],"attributes":{"n":12345678901234567890, "id":"1"}}],"type":"t","name":"a","mode":"managed"}`
	if sum(a+","+b) != sum(b+","+same) {
		t.Error("the order or a field beside the attributes changes the sum")
	}
	for name, other := range map[string]string{
		"nothing": "", "one less": a, "an attribute": strings.Replace(a, `"1"`, `"2"`, 1) + "," + b, "a large number": strings.Replace(a, "7890}", "7891}", 1) + "," + b,
		"an instance": strings.Replace(a, `[{"attributes":{"id":"1","n":12345678901234567890}}]`, "[]", 1) + "," + b, "a module": `{"module":"module.m",` + a[1:] + "," + b,
	} {
		if sum(other) == sum(a+","+b) {
			t.Errorf("%s: the same sum", name)
		}
	}
}

// A pivot an older release finished took over the first cloud alone: its steps
// do not hold and run again.
func TestAnOlderPivotTakesOverTheSecondCloudNow(t *testing.T) {
	w := twoClouds(t)
	_, err := w.run()
	must(t, err)
	for k := range w.status() {
		if strings.HasPrefix(k, "pivot.cloud") {
			delete(w.status(), k)
		}
	}
	w.buckets, w.unitPush = nil, nil
	w.status()[ownerwait.KeyPivotOwed] = "true"
	ev, err := w.run()
	must(t, err)
	if w.status()[ownerwait.KeyPivotOwed] != "" {
		t.Error("the pivot is still owed after it ran")
	}
	if w.buckets[awsKeyName] == nil || w.plans[awsKeyName].n != 2 || !strings.Contains(strings.Join(ev, "\n"), "has not taken over the state of cloud group r1 (aws); it runs again") {
		t.Errorf("the second cloud was not taken over: %q", ev)
	}
}

// A later run looks at the second cloud's state in the bucket again: one that is
// gone is pushed again, though the status says the step is done.
func TestALostStateOfTheSecondCloudIsPushedAgain(t *testing.T) {
	for _, key := range []string{awsKeyName, awsUnitKey} {
		w := twoClouds(t)
		_, err := w.run()
		must(t, err)
		delete(w.buckets, key)
		ev, err := w.run()
		must(t, err)
		if w.buckets[key] == nil || !strings.Contains(strings.Join(ev, "\n"), key+" holds no state; it runs again") {
			t.Errorf("%s was not pushed again: %q", key, ev)
		}
	}
}

func TestCloudGroups(t *testing.T) {
	ids := []string{"a", "b", "c", "d"}
	for _, c := range []struct {
		providers map[string]string
		want      string
		err       string
	}{
		{nil, "", ""},
		{map[string]string{"a": "x", "b": "x", "c": "x", "d": "x"}, "", ""},
		{map[string]string{"a": "x", "b": "x", "c": "y", "d": "y"}, "r2=y", ""},
		{map[string]string{"b": "y", "c": "x", "d": "y"}, "r1=y", ""},
		{map[string]string{"a": "x", "b": "x", "d": "y"}, "", "names no provider of region c"},
	} {
		got, err := CloudGroups(ids, c.providers, "a", "x")
		var out []string
		for _, g := range got {
			out = append(out, g.Name+"="+g.Provider)
		}
		if strings.Join(out, ",") != c.want || (err == nil) != (c.err == "") || (err != nil && !strings.Contains(err.Error(), c.err)) {
			t.Errorf("%v: %v %v, want %q %q", c.providers, out, err, c.want, c.err)
		}
	}
}

// What the release step asks of the status, one fact taken away at a time.
func TestTakenOverNeedsEveryFact(t *testing.T) {
	w := twoClouds(t)
	_, err := w.run()
	must(t, err)
	want := []CloudGroup{{Name: "r1", Provider: "aws"}}
	for _, key := range []string{KeyCloudGroups, "pivot.state-push", "pivot.plan-gate", "pivot.cloud.r1.stateSerial", "pivot.cloud.r1.stateLineage",
		"pivot.cloud.r1.unit.edge.stateSerial", "pivot.cloud.r1.planSerial"} {
		st := maps.Clone(w.status())
		delete(st, key)
		if _, err := TakenOver(st, want); err == nil || !strings.Contains(err.Error(), "cloud group r1 (aws)") {
			t.Errorf("without %s: %v", key, err)
		}
	}
	if _, err := TakenOver(w.status(), nil); err == nil {
		t.Error("a group the kit does not name is taken")
	}
	if s, err := TakenOver(map[string]string{}, nil); err != nil || s != nil {
		t.Errorf("a Sovereign on one cloud: %v %v", s, err)
	}
}
