package pivot

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
)

const inputsFile = "sovereign-base-inputs.yaml"

// handedOver makes w a Sovereign that a release before SOV-677 handed over and
// an upgrade reached: every sub-step is done, the region consumes its own
// registry, and the committed base inputs, applied, say origin. A comment and
// a second value origin of another key must outlive the correction. It returns
// the file.
func handedOver(w *world, plain string) []byte {
	w.t.Helper()
	w.cms["flux-system/sovereign-variables"][consumeKey] = "local"
	doc, err := configMapDoc(inputsName, inputsKey, plain, "01JZZZZZZZZZZZZZZZZZZZZZZZ")
	must(w.t, err)
	doc = append([]byte("# the owner's own line, origin\n"), doc...)
	w.repo.Put(repoFix, rootFix+inputsFile, doc)
	w.applyInputs()
	return doc
}

// applyInputs is Flux: the ConfigMap is what the repository says.
func (w *world) applyInputs() {
	w.t.Helper()
	var cm struct{ Data map[string]string }
	must(w.t, yaml.Unmarshal(w.gitFile(inputsFile), &cm))
	w.cms[baseNamespace+"/"+inputsName] = cm.Data
}

// oldInputs are the plain inputs an earlier release committed.
func oldInputs(consume string) string {
	return jsonOf(map[string]interface{}{"region": "cloud-region-1", "cloud_api_domain": "cloud.example.test", "cloud_api_insecure_tls": "true",
		"node_count": 12345678901234567, "note": `it's "origin"`, "regions": []map[string]string{{"code": selfFix, "cloud_region": "cloud-region-1"}},
		"variables": map[string]string{consumeKey: consume, "LOCAL_REGISTRY_HOST": "registry.example.test", "OTHER": "origin"}})
}

// upgraded is one run of the CronJob cloud-key-replacement, whose image the
// upgrade moved.
func upgraded(w *world) ([]string, error) {
	d := deps{cluster: w, tofu: tofuFake{w}, git: w.git, peer: w.peerLogin, leases: &leaseFake{t: w.t},
		login: func(context.Context) (store, string, error) { return w, baoTokenFix, nil }, bringUp: w.upRegions(&w.upLog),
		identityBin: "provider-identity", lookPath: w.lookPath, now: func() time.Time { return ckStart }}
	return rotate(context.Background(), w.cfg, d, rotateOpts{first: true, requestID: "cloud-key-replacement-1", pod: "pod-1"})
}

// TestUpgradeCorrectsTheConsumedRegistryOnce (SOV-696): after an upgrade the
// one input is corrected by one commit and every other byte is the same; the
// next runs, before and after Flux applied it, change nothing.
func TestUpgradeCorrectsTheConsumedRegistryOnce(t *testing.T) {
	t.Parallel()
	w, _, _ := newRotWorld(t, "minted")
	was := handedOver(w, oldInputs("origin"))
	ev, err := upgraded(w)
	must(t, err)
	want := bytes.Replace(was, []byte(`"SOVEREIGN_CONSUME":"origin"`), []byte(`"SOVEREIGN_CONSUME":"local"`), 1)
	if bytes.Equal(want, was) {
		t.Fatal("the fixture does not hold the earlier value")
	}
	if got := w.gitFile(inputsFile); !bytes.Equal(got, want) {
		t.Fatalf("the committed inputs are\n%s\nwant\n%s", got, want)
	}
	cs := w.repo.Commits()
	if len(cs) != 1 || len(cs[0].Paths) != 1 || cs[0].Paths[0] != rootFix+inputsFile {
		t.Fatalf("commits %+v, want one of the one file", cs)
	}
	if len(ev) != 2 || ev[0] != "set SOVEREIGN_CONSUME to local in "+rootFix+inputsFile+" in "+cs[0].SHA {
		t.Errorf("evidence %q", ev)
	}
	for _, apply := range []func(){func() {}, w.applyInputs} {
		apply()
		ev, err := upgraded(w)
		must(t, err)
		if len(w.repo.Commits()) != 1 || len(ev) != 1 || !bytes.Equal(w.gitFile(inputsFile), want) {
			t.Fatalf("a second run: %d commits, evidence %q", len(w.repo.Commits()), ev)
		}
	}
}

// TestUpgradeLeavesOtherInputsAlone: no commit before the switch or before the
// hand-over is complete, nor for inputs that say local or have no such key.
func TestUpgradeLeavesOtherInputsAlone(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		plain string
		set   func(w *world)
	}{
		"before the switch":      {oldInputs("origin"), func(w *world) { w.cms["flux-system/sovereign-variables"][consumeKey] = "origin" }},
		"the cutover runs":       {oldInputs("origin"), func(w *world) { w.status()["cutoverComplete"] = "false" }},
		"custody at the parent":  {oldInputs("origin"), func(w *world) { w.status()["custodyHolder"] = "parent" }},
		"already local":          {oldInputs("local"), func(*world) {}},
		"no variables document":  {`{"region":"cloud-region-1"}`, func(*world) {}},
		"no base inputs applied": {oldInputs("origin"), func(w *world) { delete(w.cms, baseNamespace+"/"+inputsName) }},
	} {
		w, _, _ := newRotWorld(t, "minted")
		was := handedOver(w, c.plain)
		c.set(w)
		ev, err := upgraded(w)
		if err != nil || len(w.repo.Commits()) != 0 || len(ev) != 1 || !bytes.Equal(w.gitFile(inputsFile), was) {
			t.Errorf("%s: %d commits, evidence %q, %v", name, len(w.repo.Commits()), ev, err)
		}
	}
}

// TestCorrectionBesideTheKeyReplacement: the replacement of the cloud key goes
// on when the correction fails, the run reports the failure as one a retry can
// change, and the next run corrects the input.
func TestCorrectionBesideTheKeyReplacement(t *testing.T) {
	t.Parallel()
	c := newCkWorld(t)
	handedOver(c.world, oldInputs("origin"))
	// The replacement plans with the providers of the region's own registry.
	c.flip(mirrorFix, kitCLIConfig(t, mirrorFix))
	answers, silent := c.repo, fake.New()
	silent.Close() // as a Git server that does not answer
	c.repo = silent
	if c.slot(); c.code != ops.ExitTransient || !strings.Contains(c.err.Error(), "read "+rootFix+inputsFile) {
		t.Fatalf("exit %d, %v", c.code, c.err)
	}
	if c.state() != ckReplacing || c.inUse() != newAK {
		t.Errorf("the replacement of the key stands at %q, in use %s: %v", c.state(), c.inUse(), c.err)
	}
	c.repo = answers
	if c.slot(); c.code != 0 || len(c.repo.Commits()) != 1 {
		t.Errorf("the next run: exit %d, %d commits, %v", c.code, len(c.repo.Commits()), c.err)
	}
}

// TestWithConsumeLocal: the forms a file can have. A file whose one value
// cannot be changed alone is refused.
func TestWithConsumeLocal(t *testing.T) {
	t.Parallel()
	const head = "apiVersion: v1\nkind: ConfigMap\ndata:\n  inputs.auto.tfvars.json: "
	quoted, _ := json.Marshal(oldInputs("origin"))
	for name, doc := range map[string]string{
		"double-quoted": head + string(quoted) + "\n",
		"block":         head + "|\n    {\n      \"variables\": {\n        \"SOVEREIGN_CONSUME\" : \"origin\"\n      }\n    }\n",
		"named twice":   "# \"SOVEREIGN_CONSUME\":\"origin\"\n" + head + "'{\"variables\":{\"SOVEREIGN_CONSUME\":\"origin\"}}'\n",
	} {
		got, err := withConsumeLocal([]byte(doc))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		i := strings.LastIndex(doc, "SOVEREIGN_CONSUME")
		if want := doc[:i] + strings.Replace(doc[i:], "origin", "local", 1); string(got) != want {
			t.Errorf("%s became\n%s\nwant\n%s", name, got, want)
		}
	}
	for name, doc := range map[string]string{
		"an escaped name": head + `'{"variables":{"SOVEREIGN\u005fCONSUME":"origin"}}'` + "\n",
		"no document":     head + "''\n",
		"no YAML":         "a: b: c\n",
	} {
		if got, err := withConsumeLocal([]byte(doc)); err == nil || got != nil {
			t.Errorf("%s: %s, %v, want an error", name, got, err)
		}
	}
}
