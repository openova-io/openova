package suite

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// swapFixture is what the fake knows of one swap case: the case, the literal
// kubectl line that lists the composites of the managed implementation, and the
// composite that implementation creates for a Context at a binding path.
type swapFixture struct {
	cs       svcSwapCase
	leftLine string
	leftover func(path string) obj
}

// swapG02 is the object storage swap: an ObjectBucket labelled with the
// Context's namespace and alias.
var swapG02 = swapFixture{cs: svcSwapG02,
	leftLine: "get objectbuckets.compose.openova.io -A -l catalyst.openova.io/context-namespace=gate-svc-g02,catalyst.openova.io/context-alias=objects -o json",
	leftover: func(string) obj {
		return obj{"metadata": obj{"namespace": "catalyst-infra", "name": "ob-svc-g02-0a1b2c3d"}}
	}}

// swapFake is the Organization of the check: its intent repository (the
// Applications, each at a version), the key provider of the binding at each
// path in OpenBao, the HelmReleases of each Application and the composites
// of the managed implementation. A commit does what Flux and the providers do:
// a provider creates the binding of a Context it receives where no version is
// (check-and-set at version 0), and deletes every version of the binding of a
// Context it loses.
type swapFake struct {
	swapFixture
	apps       []obj
	versions   map[string]int
	bao        map[string]string
	hrs        map[string][]obj
	composites []obj
	calls      []string
	writes     []string
	removed    int
	commits    int
	reads      int
	revision   int
	refuseAt   int
	// after changes the Organization once the install (commits 0) or a commit
	// is done; onRead before each read of the key providers; write, when set,
	// answers the second write instead of OpenBao's check-and-set.
	after  func(f *swapFake)
	onRead func(f *swapFake)
	write  func(f *swapFake, path string) (string, error)
}

func newSwapFake() *swapFake { return newSwapFakeOf(swapG02) }

func newSwapFakeOf(fx swapFixture) *swapFake {
	return &swapFake{swapFixture: fx, versions: map[string]int{}, bao: map[string]string{}, hrs: map[string][]obj{}}
}

func swapPath(epoch int) string { return swapPathOf(svcSwapG02, epoch) }

func swapPathOf(cs svcSwapCase, epoch int) string {
	return fmt.Sprintf("mounted/data/%s/shared/binding-%s/e%d", cs.org, cs.alias, epoch)
}

// swapHolders are the provider Applications of the journey: the install
// route's <consumer>-<alias>, then one per move, named for its epoch.
var swapHolders = swapHoldersOf(svcSwapG02)

func swapHoldersOf(cs svcSwapCase) []string {
	return []string{cs.app + "-" + cs.alias, cs.app + "-" + cs.alias + "-e2", cs.app + "-" + cs.alias + "-e3"}
}

func (f *swapFake) app(name string) obj {
	for _, a := range f.apps {
		if a["metadata"].(obj)["name"] == name {
			return a
		}
	}
	return nil
}

func swapApp(name, blueprint string, params obj) obj {
	return swapAppOf(svcSwapG02, name, blueprint, params)
}

func swapAppOf(cs svcSwapCase, name, blueprint string, params obj) obj {
	return obj{"apiVersion": "apps.openova.io/v1alpha1", "kind": "Application",
		"metadata": obj{"name": name, "namespace": cs.org, "labels": obj{"catalyst.openova.io/blueprint": blueprint, "catalyst.openova.io/app": name, "gate": cs.app}},
		"spec":     obj{"blueprintRef": obj{"name": blueprint, "version": "1.0.0"}, "parameters": params}}
}

func swapContext(path string) obj { return swapContextOf(svcSwapG02, path) }

func swapContextOf(cs svcSwapCase, path string) obj {
	return obj{"name": cs.app, "capability": cs.capability, "contract": "v1", "alias": cs.alias,
		"consumer": obj{"blueprint": cs.consumer, "application": cs.app, "namespace": cs.org, "mode": "shared"},
		"binding":  obj{"path": path}}
}

// swapProviderHR is the HelmRelease of a provider, Ready at its generation.
func swapProviderHR(org, name string, generation int) obj {
	return obj{"metadata": obj{"namespace": org, "name": name, "generation": generation},
		"status": obj{"observedGeneration": generation, "conditions": kubeConditions("Ready", "True")}}
}

// swapConsumerHR is the consumer's HelmRelease at a revision whose function
// test has the phase given.
func swapConsumerHR(revision int, phase string) obj {
	return swapConsumerHROf(svcSwapG02, revision, phase)
}

func swapConsumerHROf(cs svcSwapCase, revision int, phase string) obj {
	return proofsWith(proofsHR(cs.org, cs.app, cs.consumer, map[string]string{cs.app + "-function-test": phase}), func(o obj) {
		proofsStatus(o)["history"].([]any)[0].(obj)["version"] = revision
	})
}

// held is the Contexts an Application holds, under the key of the case.
func (f *swapFake) held(name string) []any {
	b, _ := f.app(name)["spec"].(obj)["parameters"].(obj)[f.cs.contexts].([]any)
	return b
}

func (f *swapFake) setHeld(name string, b ...any) {
	f.app(name)["spec"].(obj)["parameters"].(obj)[f.cs.contexts] = b
}

// upgrade is one upgrade of the HelmRelease of an Application, applied and Ready.
func (f *swapFake) upgrade(name string) {
	gen := 1
	if hrs := f.hrs[name]; len(hrs) > 0 {
		gen = hrs[0]["metadata"].(obj)["generation"].(int) + 1
	}
	f.hrs[name] = []obj{swapProviderHR(f.cs.org, name, gen)}
}

func (f *swapFake) consumerBinding() obj {
	return f.app(f.cs.app)["spec"].(obj)["parameters"].(obj)["bindings"].(obj)[f.cs.alias].(obj)
}

func (f *swapFake) install(_ context.Context, _ *CheckContext, org, bp, name string, values map[string]any, backing []map[string]any) error {
	cs := f.cs
	impl, _ := backing[0]["implementation"].(string)
	f.calls = append(f.calls, "install "+org+" "+bp+" "+name+" "+impl)
	if values != nil || !reflect.DeepEqual(backing, []map[string]any{{"capability": cs.capability, "alias": cs.alias, "implementation": cs.inCluster, "mode": "create"}}) {
		return fmt.Errorf("values %v and backing %v", values, backing)
	}
	f.revision = 1
	e1 := swapPathOf(cs, 1)
	f.apps = append(f.apps, swapAppOf(cs, name, bp, obj{"bindings": obj{cs.alias: obj{"capability": cs.capability, "contract": "v1", "path": e1, "mountPath": "/bindings/" + cs.alias}}}),
		swapAppOf(cs, swapHoldersOf(cs)[0], impl, obj{cs.contexts: []any{swapContextOf(cs, e1)}}))
	f.bao[e1] = impl
	f.upgrade(swapHoldersOf(cs)[0])
	f.hrs[name] = []obj{swapConsumerHROf(cs, f.revision, "Succeeded")}
	if f.after != nil {
		f.after(f)
	}
	return nil
}

func (f *swapFake) sha(name string) string { return fmt.Sprintf("%s@%d", name, f.versions[name]) }

func swapName(path string) string {
	return strings.TrimSuffix(strings.TrimPrefix(path, "intent/applications/"), ".yaml")
}

func swapCopy(v any) obj {
	b, _ := json.Marshal(v)
	out := obj{}
	_ = json.Unmarshal(b, &out)
	return out
}

func (f *swapFake) read(_ context.Context, _ kube.Region, path string) (map[string]any, string, error) {
	a := f.app(swapName(path))
	if a == nil {
		return nil, "", errors.New("HTTP 404 " + path)
	}
	return swapCopy(a), f.sha(swapName(path)), nil
}

// swapPaths are the binding paths of the Contexts an Application holds.
func swapPaths(a obj, key string) map[string]bool {
	paths := map[string]bool{}
	for _, e := range kube.Object(a).Objects("spec", "parameters", key) {
		paths[e.Str("binding", "path")] = true
	}
	return paths
}

func (f *swapFake) commit(_ context.Context, _ kube.Region, _ string, files ...svcSwapFile) (string, error) {
	ops := []string{}
	for _, fl := range files {
		ops = append(ops, fl.op+" "+fl.path)
		before := f.app(swapName(fl.path))
		if (fl.op != "create" || before != nil) && (fl.op != "update" || before == nil || fl.sha != f.sha(swapName(fl.path))) {
			return "", fmt.Errorf("HTTP 422 %s %s", fl.op, fl.path)
		}
	}
	f.calls = append(f.calls, "commit "+strings.Join(ops, ", "))
	if f.refuseAt == f.commits+1 {
		return "", errors.New("HTTP 409 the branch main moved")
	}
	f.commits++
	for _, fl := range files {
		name := swapName(fl.path)
		before, after := f.app(name), swapCopy(fl.content)
		f.versions[name]++
		if before == nil {
			f.apps = append(f.apps, after)
		} else {
			for i := range f.apps {
				if f.apps[i]["metadata"].(obj)["name"] == name {
					f.apps[i] = after
				}
			}
		}
		if name == f.cs.app {
			if kube.Object(after).Str("spec", "parameters", "bindings", f.cs.alias, "path") != kube.Object(before).Str("spec", "parameters", "bindings", f.cs.alias, "path") {
				f.revision++
				f.hrs[f.cs.app] = []obj{swapConsumerHROf(f.cs, f.revision, "Succeeded")}
			}
			continue
		}
		impl := kube.Object(after).Str("spec", "blueprintRef", "name")
		had, has := swapPaths(before, f.cs.contexts), swapPaths(after, f.cs.contexts)
		for p := range has {
			if !had[p] {
				if f.bao[p] == "" {
					f.bao[p] = impl
				}
				if impl == f.cs.managed {
					f.composites = []obj{f.leftover(p)}
				}
			}
		}
		for p := range had {
			if !has[p] {
				delete(f.bao, p)
				if impl == f.cs.managed {
					f.composites = nil
				}
			}
		}
		f.upgrade(name)
	}
	if f.after != nil {
		f.after(f)
	}
	return fmt.Sprintf("c%d", f.commits), nil
}

func (f *swapFake) providers(_ context.Context, _ kube.Region, paths ...string) (map[string]string, error) {
	f.reads++
	if f.onRead != nil {
		f.onRead(f)
	}
	out := map[string]string{}
	for _, p := range paths {
		out[p] = f.bao[p]
	}
	return out, nil
}

// overwrite is OpenBao's check-and-set at version 0: refused where a version
// is, written where none is.
func (f *swapFake) overwrite(_ context.Context, _ kube.Region, path string) (string, error) {
	f.writes = append(f.writes, path)
	if f.write != nil {
		return f.write(f, path)
	}
	if f.bao[path] != "" {
		return "refused", nil
	}
	f.bao[path] = f.cs.id
	return "written", nil
}

// swapAccepts is an OpenBao that writes over a version.
func swapAccepts(f *swapFake, path string) (string, error) {
	f.bao[path] = f.cs.id
	return "written", nil
}

func (f *swapFake) kubectl(_ kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
	line := strings.Join(args, " ")
	switch {
	case line == "-n "+f.cs.org+" get applications.apps.openova.io -o json":
		return json.Marshal(obj{"items": f.apps})
	case strings.HasPrefix(line, "-n "+f.cs.org+" get helmreleases.helm.toolkit.fluxcd.io -l catalyst.openova.io/app=") && strings.HasSuffix(line, " -o json"):
		app := line[strings.LastIndex(line, "=")+1 : strings.LastIndex(line, " -o json")]
		return json.Marshal(obj{"items": f.hrs[app]})
	case line == f.leftLine:
		return json.Marshal(obj{"items": f.composites})
	case line == "get blueprints.catalyst.openova.io "+f.cs.managed+" -o jsonpath={.spec.version}":
		return []byte("0.2.0"), nil
	case line == "get blueprints.catalyst.openova.io "+f.cs.inCluster+" -o jsonpath={.spec.version}":
		return []byte("1.4.0"), nil
	}
	return nil, errors.New("unexpected kubectl " + line)
}

func swapCheck(f *swapFake) svcSwapCheck {
	return svcSwapCheck{cs: f.cs, kubectl: f.kubectl, install: f.install, git: f, bao: f,
		ensure: func(_ context.Context, _ *CheckContext, slug string) error {
			f.calls = append(f.calls, "ensure "+slug)
			return nil
		},
		remove: func(_ context.Context, _ *CheckContext, slug string) error {
			f.calls = append(f.calls, "remove "+slug)
			f.removed++
			return nil
		},
		waits: svcSwapWaits{moved: 50 * time.Millisecond, proof: 50 * time.Millisecond, every: time.Millisecond}}
}

// TestSvcSwapJourney: one consumer on in-cluster, moved to managed and back
// by two commits each; every step passes, each move puts the new holder at the
// next epoch, a second write is tried once on each path and refused, only the
// last binding is left and the Organization goes.
func TestSvcSwapJourney(t *testing.T) {
	f := newSwapFake()
	r := runCheck(t, "svc-swap", swapCheck(f), &CheckContext{})
	if got, want := pgSteps(r), []string{Pass, Pass, Pass, Pass, Pass, Pass, Pass, Pass, Pass}; !reflect.DeepEqual(got, want) {
		t.Fatalf("steps %v, want %v; failed %q", got, want, failedSteps(r))
	}
	file := func(name string) string { return "intent/applications/" + name + ".yaml" }
	wantCalls := []string{"ensure gate-svc-g02", "install gate-svc-g02 bp-capability-probe svc-g02 bp-object-bucket",
		"commit create " + file(swapHolders[1]) + ", update " + file(svcSwapApp), "commit update " + file(swapHolders[0]),
		"commit create " + file(swapHolders[2]) + ", update " + file(svcSwapApp), "commit update " + file(swapHolders[1]),
		"remove gate-svc-g02"}
	if !reflect.DeepEqual(f.calls, wantCalls) {
		t.Errorf("calls %q, want %q", f.calls, wantCalls)
	}
	if want := map[string]string{swapPath(3): svcSwapInCluster}; !reflect.DeepEqual(f.bao, want) {
		t.Errorf("bindings %v, want %v", f.bao, want)
	}
	if want := []string{swapPath(1), swapPath(2), swapPath(3)}; !reflect.DeepEqual(f.writes, want) {
		t.Errorf("second writes on %v, want %v", f.writes, want)
	}
	managed := kube.Object(f.app(swapHolders[1]))
	if ref, labels := managed.Get("spec", "blueprintRef"), managed.Get("metadata", "labels"); !reflect.DeepEqual(ref, map[string]any{"name": svcSwapManaged, "version": "0.2.0"}) ||
		!reflect.DeepEqual(labels, map[string]any{"catalyst.openova.io/blueprint": svcSwapManaged, "catalyst.openova.io/app": swapHolders[1], "gate": svcSwapApp}) {
		t.Errorf("the managed holder has blueprintRef %v and labels %v", ref, labels)
	}
	if left := len(f.held(swapHolders[0])) + len(f.held(swapHolders[1])); left != 0 || len(f.held(swapHolders[2])) != 1 {
		t.Errorf("Contexts left on the old holders %d, on the last %v", left, f.held(swapHolders[2]))
	}
}

// TestSvcSwapFailures: each defect fails the step that measures it, no later
// step runs but the removal, and a removal that is not measured never passes.
func TestSvcSwapFailures(t *testing.T) {
	at := func(commits int, change func(f *swapFake)) func(f *swapFake) {
		return func(f *swapFake) {
			if f.commits == commits {
				change(f)
			}
		}
	}
	installed := []string{Pass, Fail, Pass}
	moved := []string{Pass, Pass, Fail, Pass}
	switched := []string{Pass, Pass, Pass, Fail, Pass}
	released := []string{Pass, Pass, Pass, Pass, Fail, Pass}
	back := []string{Pass, Pass, Pass, Pass, Pass, Pass, Fail, Pass}
	backReleased := []string{Pass, Pass, Pass, Pass, Pass, Pass, Pass, Fail, Pass}
	old, holder := swapHolders[0], swapHolders[1]
	e1, e2 := swapPath(1), swapPath(2)
	cases := []struct {
		name     string
		after    func(f *swapFake)
		refuseAt int
		steps    []string
		want     string
	}{
		// One writer per binding path: the binding is the one its provider
		// wrote, and a second write on a path that holds one is refused.
		{name: "another writer's binding at install", after: at(0, func(f *swapFake) { f.bao[e1] = svcSwapManaged }),
			steps: installed, want: `the binding at ` + e1 + ` was written by "bp-object-bucket-managed"; want bp-object-bucket`},
		{name: "a binding without a key provider at install", after: at(0, func(f *swapFake) { f.bao[e1] = svcSwapNoProvider }),
			steps: installed, want: `the binding at ` + e1 + ` was written by "(no key provider)"`},
		{name: "the second write at install is accepted", after: at(0, func(f *swapFake) { f.write = swapAccepts }),
			steps: installed, want: "a second write on " + e1 + ", which holds the binding of bp-object-bucket, was written; one binding path has one writer"},
		{name: "the second write is not measured", after: at(0, func(f *swapFake) {
			f.write = func(*swapFake, string) (string, error) {
				return "", errors.New("the role producer-binding may not write")
			}
		}), steps: installed, want: "timed out after 50ms; last observed: the second write on " + e1 + " is not measured: the role producer-binding may not write"},
		{name: "the refused write replaced the binding", after: at(0, func(f *swapFake) {
			f.write = func(f *swapFake, path string) (string, error) { f.bao[path] = "x"; return "refused", nil }
		}), steps: installed, want: `after the refused write the binding at ` + e1 + ` was written by "x"; want bp-object-bucket`},
		{name: "the new provider never writes its binding", after: at(1, func(f *swapFake) { delete(f.bao, e2) }),
			steps: switched, want: "timed out after 50ms; last observed: no binding at " + e2 + " yet"},
		{name: "another writer's binding at the new path", after: at(1, func(f *swapFake) { f.bao[e2] = "someone/else" }),
			steps: switched, want: `the binding at ` + e2 + ` was written by "someone/else"; want none or bp-object-bucket-managed`},
		{name: "the second write at the new path is accepted", after: at(1, func(f *swapFake) { f.write = swapAccepts }),
			steps: switched, want: "a second write on " + e2 + ", which holds the binding of bp-object-bucket-managed, was written"},
		{name: "the old provider's destroy overwrites the new binding", after: at(2, func(f *swapFake) { f.bao[e2] = svcSwapInCluster }),
			steps: released, want: `the binding at ` + e2 + ` was written by "bp-object-bucket"; want none or bp-object-bucket-managed`},
		{name: "the new binding is gone and the old one kept", after: at(2, func(f *swapFake) { f.bao[e1] = svcSwapInCluster; delete(f.bao, e2) }),
			steps: released, want: `the removal from bp-object-bucket erased or replaced the binding of bp-object-bucket-managed at ` + e2 + `: its key provider is now ""`},
		// The old path is gone after the old provider left.
		{name: "the old provider leaves its own binding", after: at(2, func(f *swapFake) { f.bao[e1] = svcSwapInCluster }),
			steps: released, want: "timed out after 50ms; last observed: the old path " + e1 + " is not gone: it still holds a version, key provider bp-object-bucket"},
		{name: "the old path keeps a deleted version", after: at(2, func(f *swapFake) { f.bao[e1] = svcSwapNoProvider }),
			steps: released, want: "the old path " + e1 + " is not gone: it still holds a version, key provider (no key provider)"},
		// A move never leaves the consumer without a binding.
		{name: "the old provider's destroy deletes both bindings", after: at(2, func(f *swapFake) { delete(f.bao, e2) }),
			steps: released, want: "neither the binding of bp-object-bucket at " + e1 + " nor the one of bp-object-bucket-managed at " + e2 + " is there: svc-g02 has no binding"},
		{name: "the old binding goes before the new one is written", after: at(1, func(f *swapFake) { delete(f.bao, e1); delete(f.bao, e2) }),
			steps: switched, want: "neither the binding of bp-object-bucket at " + e1},
		{name: "no binding while the function test runs", after: at(1, func(f *swapFake) {
			n := f.reads
			f.onRead = func(f *swapFake) {
				// read n+1 is the switch, n+2 the read after the second
				// write, n+3 the first sample of the function test.
				if f.reads == n+3 {
					delete(f.bao, e1)
					delete(f.bao, e2)
				}
			}
		}), steps: switched, want: "neither the binding of bp-object-bucket at " + e1},
		{name: "the commit is refused", refuseAt: 1, steps: moved, want: "HTTP 409 the branch main moved"},
		// The move itself.
		{name: "the old holder keeps the Context", after: at(2, func(f *swapFake) { f.setHeld(old, swapContext(e1)) }),
			steps: released, want: "[" + old + "] of bp-object-bucket still hold a Context of svc-g02"},
		{name: "the new implementation holds no Context", after: at(1, func(f *swapFake) { f.setHeld(holder) }),
			steps: switched, want: "timed out after 50ms; last observed: no Application of bp-object-bucket-managed holds a Context of svc-g02"},
		{name: "two holders of the new implementation", after: at(1, func(f *swapFake) {
			f.apps = append(f.apps, swapApp("other", svcSwapManaged, obj{"buckets": []any{swapContext(e2)}}))
		}), steps: switched, want: "2 Applications of bp-object-bucket-managed hold a Context of svc-g02: [" + holder + " other]; want one"},
		{name: "the Context at another path", after: at(1, func(f *swapFake) { f.setHeld(holder, swapContext(swapPath(9))) }),
			steps: switched, want: `path "` + swapPath(9) + `"; want object-storage, v1 and ` + e2},
		{name: "the Context of another contract", after: at(1, func(f *swapFake) { f.held(holder)[0].(obj)["contract"] = "v2" }),
			steps: switched, want: `contract "v2"`},
		{name: "the old holder is not Ready", after: at(2, func(f *swapFake) { f.hrs[old][0]["status"].(obj)["conditions"] = kubeConditions("Ready", "False") }),
			steps: released, want: old + " is not Ready"},
		{name: "the old holder has not applied its generation", after: at(2, func(f *swapFake) { f.hrs[old][0]["status"].(obj)["observedGeneration"] = 1 }),
			steps: released, want: old + " has applied generation 1 of 2"},
		{name: "the old holder is being deleted", after: at(2, func(f *swapFake) { f.hrs[old][0]["metadata"].(obj)["deletionTimestamp"] = "2026-12-10T00:00:00Z" }),
			steps: released, want: old + " is being deleted"},
		{name: "the old holder has no HelmRelease", after: at(2, func(f *swapFake) { delete(f.hrs, old) }),
			steps: released, want: "no HelmRelease labelled catalyst.openova.io/app=" + old + ": the removal of the Context is not measured"},
		{name: "an ObjectBucket is left after the move back", after: at(4, func(f *swapFake) {
			f.composites = []obj{{"metadata": obj{"namespace": "catalyst-infra", "name": "ob-svc-g02-0a1b2c3d"}}}
		}), steps: backReleased, want: "the ObjectBucket catalyst-infra/ob-svc-g02-0a1b2c3d of the Context is still there"},
		{name: "the function test is not run again", after: at(1, func(f *swapFake) { f.hrs[svcSwapApp] = []obj{swapConsumerHR(1, "Succeeded")} }),
			steps: switched, want: "svc-g02 is at revision 1, not newer than 1 before the move"},
		{name: "the function test fails after the move back", after: at(3, func(f *swapFake) { f.hrs[svcSwapApp] = []obj{swapConsumerHR(f.revision, "Failed")} }),
			steps: back, want: "the function test of svc-g02 is fail"},
		{name: "the binding of another contract", after: at(0, func(f *swapFake) { f.consumerBinding()["contract"] = "v2" }),
			steps: installed, want: "want capability object-storage, contract v1, mountPath /bindings/objects and a path"},
		{name: "the binding path of another alias", after: at(0, func(f *swapFake) {
			f.consumerBinding()["path"] = "mounted/data/gate-svc-g02/shared/binding-logs/e1"
		}), steps: installed, want: "binding-logs/e1"},
		{name: "no consumer", after: at(0, func(f *swapFake) { f.apps = f.apps[1:] }),
			steps: installed, want: "no Application svc-g02 in namespace gate-svc-g02"},
		{name: "no HelmRelease of the consumer", after: at(0, func(f *swapFake) { delete(f.hrs, svcSwapApp) }),
			steps: installed, want: "no HelmRelease labelled catalyst.openova.io/app=svc-g02 in namespace gate-svc-g02"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newSwapFake()
			f.after, f.refuseAt = tc.after, tc.refuseAt
			r := runCheck(t, "svc-swap", swapCheck(f), &CheckContext{})
			failed := strings.Join(failedSteps(r), "\n")
			if got := pgSteps(r); !reflect.DeepEqual(got, tc.steps) || !strings.Contains(failed, tc.want) || f.removed != 1 {
				t.Errorf("steps %v (want %v), removed %d times, failed %q (want %q)", got, tc.steps, f.removed, failed, tc.want)
			}
		})
	}
}

// TestSvcSwapInstallFails: an install or an Organization that fails stops the
// chain and the removal still runs; a run without a region is refused.
func TestSvcSwapInstallFails(t *testing.T) {
	f := newSwapFake()
	c := swapCheck(f)
	c.install = func(context.Context, *CheckContext, string, string, string, map[string]any, []map[string]any) error {
		return errors.New("the Application svc-g02 is not Ready")
	}
	r := runCheck(t, "svc-swap", c, &CheckContext{})
	if got := pgSteps(r); !reflect.DeepEqual(got, []string{Fail, Pass}) || f.removed != 1 || !strings.Contains(strings.Join(failedSteps(r), ""), "not Ready") {
		t.Errorf("install fails: steps %v, removed %d, failed %q", got, f.removed, failedSteps(r))
	}
	f = newSwapFake()
	c = swapCheck(f)
	c.ensure = func(context.Context, *CheckContext, string) error { return errors.New("no Organization") }
	r = runCheck(t, "svc-swap", c, &CheckContext{})
	if got := pgSteps(r); !reflect.DeepEqual(got, []string{Fail, Pass}) || len(f.apps) != 0 || f.removed != 1 {
		t.Errorf("ensure fails: steps %v, apps %d, removed %d", got, len(f.apps), f.removed)
	}
	if err := (svcSwapCheck{}).Run(context.Background(), &CheckContext{}, nil); err == nil || !strings.Contains(err.Error(), "no region") {
		t.Errorf("no region: %v", err)
	}
}

// TestSvcSwapLines: a failed login is an error with no line; a failed revoke
// is an error with the lines before it.
func TestSvcSwapLines(t *testing.T) {
	if lines, err := svcSwapLines([]byte("login permission denied\n"), "workload"); lines != nil || err == nil ||
		err.Error() != "the role workload cannot log in to OpenBao: permission denied" {
		t.Errorf("a failed login: %q %v", lines, err)
	}
	lines, err := svcSwapLines([]byte("ok a\nabsent\nrevoke Code: 403\n"), "workload")
	if !reflect.DeepEqual(lines, []string{"ok a", "absent"}) || err == nil || err.Error() != "the token of the role workload was not revoked: Code: 403" {
		t.Errorf("a failed revoke: %q %v", lines, err)
	}
	if lines, err := svcSwapLines([]byte("ok a\nabsent\n"), "workload"); !reflect.DeepEqual(lines, []string{"ok a", "absent"}) || err != nil {
		t.Errorf("an answer: %q %v", lines, err)
	}
}

// TestSvcSwapProviders: the answer of the read, one line per path.
func TestSvcSwapProviders(t *testing.T) {
	paths := []string{swapPath(1), swapPath(2), swapPath(3)}
	got, err := svcSwapProviders(svcSwapOrg, []string{"ok bp-object-bucket", "absent", "nokey"}, paths)
	if want := map[string]string{paths[0]: svcSwapInCluster, paths[1]: "", paths[2]: svcSwapNoProvider}; err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("providers %v %v, want %v", got, err, want)
	}
	for _, tc := range []struct {
		lines []string
		want  string
	}{
		{[]string{"ok a"}, "OpenBao answered 1 lines for 2 paths"},
		{[]string{"denied", "absent"}, "the workload role of gate-svc-g02 may not read " + paths[0]},
		{[]string{"absent", "error Code: 500"}, "the key provider of " + paths[1] + ": error Code: 500"},
		{[]string{"ok ", "absent"}, "the key provider of " + paths[0] + ": ok "},
		{[]string{"ok a", "ok c", "absent"}, "OpenBao answered 3 lines for 2 paths"},
	} {
		if _, err := svcSwapProviders(svcSwapOrg, tc.lines, paths[:2]); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: %v, want %q", tc.lines, err, tc.want)
		}
	}
}

// TestSvcSwapWritten: the answer of the second write. A write OpenBao accepted
// is "written" even when the revoke after it failed; a refusal is measured
// only with the token revoked.
func TestSvcSwapWritten(t *testing.T) {
	revoke := errors.New("the token of the role producer-binding was not revoked: Code: 403")
	for _, tc := range []struct {
		lines       []string
		err         error
		answer, bad string
	}{
		{lines: []string{"written"}, answer: "written"},
		{lines: []string{"written"}, err: revoke, answer: "written"},
		{lines: []string{"refused"}, answer: "refused"},
		{lines: []string{"refused"}, err: revoke, bad: "was not revoked"},
		{lines: []string{"denied"}, bad: "the role producer-binding may not write " + swapPath(1)},
		{lines: []string{"error Code: 500"}, bad: "the write on " + swapPath(1) + ": error Code: 500"},
		{lines: []string{"refused", "refused"}, bad: "OpenBao answered 2 lines for the write on " + swapPath(1)},
		{err: errors.New("the role producer-binding cannot log in to OpenBao: denied"), bad: "cannot log in"},
	} {
		answer, err := svcSwapWritten(tc.lines, tc.err, swapPath(1))
		if answer != tc.answer || (tc.bad == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.bad)) {
			t.Errorf("%q %v: %q %v, want %q %q", tc.lines, tc.err, answer, err, tc.answer, tc.bad)
		}
	}
}

// TestSvcSwapReaders: the Git host reads a file through catalyst-api and
// decodes its YAML, commits the files as JSON and refuses an answer that is
// not 201; OpenBao is read with a token of the Organization and the workload
// role, and written with a token of the producer and its role, at version 0;
// neither script ignores a failed revoke.
func TestSvcSwapReaders(t *testing.T) {
	var body, read, write string
	status := "201"
	kubectl := func(_ kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
		in := ""
		if stdin != nil {
			b, _ := io.ReadAll(stdin)
			in = string(b)
		}
		line := strings.Join(args, " ")
		switch {
		case line == "-n catalyst-system exec deploy/catalyst-api -- sh -c "+svcSwapReadIn(svcSwapOrg)+" sh intent/applications/svc-g02.yaml":
			content := base64.StdEncoding.EncodeToString([]byte("kind: Application\nmetadata: {name: svc-g02}\n"))
			return []byte(`{"content":"` + content[:8] + `\n` + content[8:] + `","sha":"s1"}` + "\n200"), nil
		case line == "create --dry-run=client -o json -f -" && in == "kind: Application\nmetadata: {name: svc-g02}\n":
			return []byte(`{"kind":"Application","metadata":{"name":"svc-g02"}}`), nil
		case line == "-n catalyst-system exec -i deploy/catalyst-api -- sh -c "+svcSwapWriteIn(svcSwapOrg):
			body = in
			return []byte(`{"commit":{"sha":"c1"}}` + "\n" + status), nil
		case line == "-n openbao get pods -l "+secScopeBaoPods+" --field-selector=status.phase=Running -o jsonpath={.items[*].metadata.name}":
			return []byte("openbao-0 openbao-1"), nil
		case line == "-n gate-svc-g02 create token default --duration=10m --audience=openbao":
			return []byte("a.b.c\n"), nil
		case line == "-n seaweedfs create token object-bucket --duration=10m --audience=openbao":
			return []byte("d.e.f\n"), nil
		case line == "-n openbao exec -i openbao-0 -c openbao -- sh -s" && strings.Contains(in, "role='producer-binding'"):
			write = in
			return []byte("refused\n"), nil
		case line == "-n openbao exec -i openbao-0 -c openbao -- sh -s":
			read = in
			return []byte("ok bp-object-bucket\nabsent\n"), nil
		}
		return nil, errors.New("unexpected kubectl " + line)
	}
	g := svcSwapGitHost{kubectl: kubectl, cs: svcSwapG02}
	doc, sha, err := g.read(context.Background(), kube.Region{}, "intent/applications/svc-g02.yaml")
	if err != nil || sha != "s1" || kube.Object(doc).Name() != "svc-g02" {
		t.Fatalf("read: %v %q %v", doc, sha, err)
	}
	commit, err := g.commit(context.Background(), kube.Region{}, "m", svcSwapFile{op: "update", path: "intent/applications/svc-g02.yaml", sha: sha, content: doc},
		svcSwapFile{op: "delete", path: "intent/applications/x.yaml", sha: "s2"})
	var req struct {
		Branch string `json:"branch"`
		Files  []struct {
			Operation, Path, Content, SHA string
		} `json:"files"`
	}
	if err != nil || commit != "c1" || json.Unmarshal([]byte(body), &req) != nil || req.Branch != "main" || len(req.Files) != 2 || req.Files[1].Content != "" || req.Files[0].SHA != "s1" {
		t.Fatalf("commit: %q %v, body %s", commit, err, body)
	}
	if content, _ := base64.StdEncoding.DecodeString(req.Files[0].Content); !strings.Contains(string(content), `"name": "svc-g02"`) {
		t.Errorf("committed content %s", content)
	}
	status = "409"
	if _, err := g.commit(context.Background(), kube.Region{}, "m"); err == nil || !strings.Contains(err.Error(), "HTTP 409") {
		t.Errorf("a refused commit: %v", err)
	}
	// The bindings are read and written by the registered check's own OpenBao
	// client, with only its kubectl replaced.
	registered, _ := registry["SVC-G02"].(svcSwapCheck)
	bao, ok := registered.bao.(svcSwapBao)
	if !ok || bao.kubectl == nil {
		t.Fatalf("the registered SVC-G02 has no OpenBao client: %#v", registered.bao)
	}
	bao.kubectl = kubectl
	providers, err := bao.providers(context.Background(), kube.Region{}, swapPath(1), swapPath(2))
	if want := map[string]string{swapPath(1): svcSwapInCluster, swapPath(2): ""}; err != nil || !reflect.DeepEqual(providers, want) {
		t.Errorf("providers %v %v, want %v", providers, err, want)
	}
	for _, want := range []string{"jwt='a.b.c'", "role='workload'", "-field=provider", "'gate-svc-g02/shared/binding-objects/e2'"} {
		if !strings.Contains(read, want) {
			t.Errorf("the read script has no %q: %q", want, read)
		}
	}
	if strings.Contains(read, "mounted/data/") || strings.Contains(read, "|| true") {
		t.Errorf("the read script %q", read)
	}
	if answer, err := bao.overwrite(context.Background(), kube.Region{}, swapPath(1)); answer != "refused" || err != nil {
		t.Errorf("the second write: %q %v", answer, err)
	}
	for _, want := range []string{"jwt='d.e.f'", "role='producer-binding'", "-cas=0", "provider=SVC-G02", "'gate-svc-g02/shared/binding-objects/e1'"} {
		if !strings.Contains(write, want) {
			t.Errorf("the write script has no %q: %q", want, write)
		}
	}
	if strings.Contains(write, "|| true") {
		t.Errorf("the write script %q", write)
	}
}
