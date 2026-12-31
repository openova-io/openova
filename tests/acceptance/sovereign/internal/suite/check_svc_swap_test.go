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

// swapFake is the Sovereign behind the install route in its shared mode, for
// one svcSwapCase: the install writes the record of the Organization's
// repository, the section of every region's document, the consumer's
// Application and HelmRelease, the binding the shared implementation writes
// and the catalogue's answer, as a correct route does; after then changes that
// state to the defect under test.
type swapFake struct {
	cs      svcSwapCase
	calls   []string
	removed int
	record  obj
	// sections holds the Contexts of each region's document under nsKey; a
	// region with no entry has no document.
	sections map[string][]obj
	nsKey    string
	yaml     bool
	apps     []obj
	hrs      []obj
	jobs     []obj // the function-test Jobs
	bao      map[string]string
	writes   []string
	write    func(f *swapFake, path string) (string, error)
	bindings []svcSwapBinding
	catErr   error
	after    func(f *swapFake)
	// orgGone: every region's document holds no section of the Organization.
	orgGone bool
	// keepContext and keepSection are removals that leave the consumer's
	// Context, and the Organization's section, in the documents.
	keepContext, keepSection bool
	uninstallErr             error
}

func newSwapFake(cs svcSwapCase) *swapFake {
	return &swapFake{cs: cs, nsKey: cs.org, sections: map[string][]obj{}, bao: map[string]string{}}
}

func swapPath(epoch int) string { return swapPathOf(svcSwapG02, epoch) }

func swapPathOf(cs svcSwapCase, epoch int) string {
	return fmt.Sprintf("mounted/data/%s/shared/binding-%s/e%d", cs.org, cs.alias, epoch)
}

// swapContextOf is the Context the shared implementation serves for the
// consumer of cs at path.
func swapContextOf(cs svcSwapCase, path string) obj {
	return obj{"name": cs.app, "capability": cs.capability, "contract": "v1", "alias": cs.alias,
		"consumer": obj{"blueprint": cs.consumer, "application": cs.app, "namespace": cs.org, "mode": "shared"},
		"binding":  obj{"path": path}}
}

func swapCopy(v any) obj {
	raw, _ := json.Marshal(v)
	out := obj{}
	_ = json.Unmarshal(raw, &out)
	return out
}

// binding is the consumer's recorded binding of the alias.
func (f *swapFake) binding() obj {
	b, _ := kube.Object(f.record).Get("spec", "parameters", "bindings", f.cs.alias).(map[string]any)
	return b
}

func (f *swapFake) install(_ context.Context, _ *CheckContext, org, bp, name string, _ map[string]any, backing []map[string]any) error {
	f.calls = append(f.calls, "install "+org+" "+bp+" "+name)
	if !reflect.DeepEqual(backing, f.cs.backing()) {
		return fmt.Errorf("the backing %v", backing)
	}
	e1 := swapPathOf(f.cs, 1)
	f.record = obj{"kind": "Application", "metadata": obj{"name": name, "namespace": org, "annotations": obj{svcSwapOrgID: "id-of-" + org}},
		"spec": obj{"parameters": obj{"bindings": obj{f.cs.alias: obj{"capability": f.cs.capability, "contract": "v1",
			"mountPath": "/bindings/" + f.cs.alias, "implementation": f.cs.shared, "path": e1, "context": swapContextOf(f.cs, e1)}}}}}
	for _, r := range []string{"region-a", "region-b"} {
		placed := swapContextOf(f.cs, e1)
		placed["consumer"].(obj)["organizationId"] = "id-of-" + org
		f.sections[r] = []obj{placed}
	}
	f.apps = []obj{{"metadata": obj{"name": name}, "spec": obj{"blueprintRef": obj{"name": bp}}}}
	f.hrs = []obj{proofsHR(org, name, bp, map[string]string{name + "-function-test": "Succeeded"})}
	f.jobs = []obj{proofsJobOf(org, name+"-function-test", "Complete")}
	f.bao[e1] = f.cs.shared
	f.bindings = []svcSwapBinding{{Application: name, Alias: f.cs.alias, Implementation: f.cs.shared, Path: e1, SectionInPlace: true}}
	if f.after != nil {
		f.after(f)
	}
	return nil
}

func (f *swapFake) read(_ context.Context, _ kube.Region, path string) (map[string]any, string, error) {
	if path != f.cs.record() || f.record == nil {
		return nil, "", errors.New("no file " + path)
	}
	return swapCopy(f.record), "s1", nil
}

func (f *swapFake) providers(_ context.Context, _ kube.Region, paths ...string) (map[string]string, error) {
	out := map[string]string{}
	for _, p := range paths {
		out[p] = f.bao[p]
	}
	return out, nil
}

// overwrite is a write with check-and-set at version 0: refused when the path
// holds a version.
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

func (f *swapFake) kubectl(region kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
	switch line := strings.Join(args, " "); line {
	case "-n flux-system get configmap " + f.cs.section() + " -o json":
		list, ok := f.sections[region.ID]
		if !ok {
			return nil, errors.New(`Error from server (NotFound): configmaps "` + f.cs.section() + `" not found`)
		}
		values, _ := json.Marshal(obj{"organizationContexts": obj{f.cs.org: obj{f.nsKey: list}}})
		if f.orgGone {
			values, _ = json.Marshal(obj{"organizationContexts": obj{"acme": obj{"acme": []obj{}}, f.cs.org: obj{}}})
		} else if f.yaml {
			values = []byte("organizationContexts:\n  " + f.cs.org + ":\n    " + f.nsKey + ": []\n")
		}
		return json.Marshal(obj{"data": obj{"values.yaml": string(values)}})
	case "-n " + f.cs.org + " get " + svcSwapReleases + " -l " + secAppAppLabel + "=" + f.cs.app + " -o json":
		return json.Marshal(obj{"items": f.hrs})
	case "-A get jobs.batch -l " + functionTestLabel + "=true -o json":
		return json.Marshal(obj{"items": f.jobs})
	case "-n " + f.cs.org + " get " + svcSwapApps + " -o json":
		return json.Marshal(obj{"items": f.apps})
	default:
		return nil, errors.New("unexpected kubectl " + line)
	}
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
			f.orgGone = !f.keepSection
			return nil
		},
		uninstall: func(_ context.Context, _ *CheckContext, org, name string) error {
			f.calls = append(f.calls, "uninstall "+org+" "+name)
			if f.uninstallErr != nil {
				return f.uninstallErr
			}
			for r := range f.sections {
				if !f.keepContext {
					f.sections[r] = []obj{}
				}
			}
			return nil
		},
		catalogue: func(_ context.Context, _ *CheckContext, capability, org string) ([]svcSwapBinding, error) {
			if capability != f.cs.capability || org != f.cs.org {
				return nil, fmt.Errorf("the catalogue of %s for %s", capability, org)
			}
			return f.bindings, f.catErr
		},
		waits: svcSwapWaits{served: 50 * time.Millisecond, proof: 50 * time.Millisecond, every: time.Millisecond}}
}

var swapCases = []svcSwapCase{svcSwapG02, svcSwapG05}

// TestSvcSwapJourney: one consumer in the Organization's namespace reuses the
// shared instance; every step passes, the second write is tried once on the
// recorded path and refused, and the Organization goes.
func TestSvcSwapJourney(t *testing.T) {
	for _, cs := range swapCases {
		t.Run(cs.id, func(t *testing.T) {
			f := newSwapFake(cs)
			r := runCheck(t, "svc-swap", swapCheck(f), &CheckContext{})
			if got, want := pgSteps(r), []string{Pass, Pass, Pass, Pass, Pass, Pass, Pass}; !reflect.DeepEqual(got, want) {
				t.Fatalf("steps %v, want %v; failed %q", got, want, failedSteps(r))
			}
			if want := []string{"ensure " + cs.org, "install " + cs.org + " " + cs.consumer + " " + cs.app,
				"uninstall " + cs.org + " " + cs.app, "remove " + cs.org}; !reflect.DeepEqual(f.calls, want) {
				t.Errorf("calls %q, want %q", f.calls, want)
			}
			e1 := swapPathOf(cs, 1)
			if !reflect.DeepEqual(f.writes, []string{e1}) || !reflect.DeepEqual(f.bao, map[string]string{e1: cs.shared}) {
				t.Errorf("second writes on %v, bindings %v; want one refused write on %s", f.writes, f.bao, e1)
			}
		})
	}
}

// TestSvcSwapRemovals: a delete route that leaves the consumer's Context, or
// the Organization's section, in a region's document fails the step of that
// removal; an Organization removed with its consumer still bound is measured
// too (the catalogue fails, so the consumer is not deleted first).
func TestSvcSwapRemovals(t *testing.T) {
	cases := []struct {
		name  string
		set   func(f *swapFake)
		steps []string
		calls int
		want  string
	}{
		{name: "the Context stays after the consumer's removal", set: func(f *swapFake) { f.keepContext = true },
			steps: []string{Pass, Pass, Pass, Pass, Pass, Fail, Pass}, calls: 4, want: "still holds the Context of"},
		{name: "the consumer's delete is refused", set: func(f *swapFake) { f.uninstallErr = errors.New("HTTP 503: shared-section-not-written") },
			steps: []string{Pass, Pass, Pass, Pass, Pass, Fail, Pass}, calls: 4, want: "shared-section-not-written"},
		{name: "the section stays after the Organization's removal", set: func(f *swapFake) { f.keepSection = true },
			steps: []string{Pass, Pass, Pass, Pass, Pass, Pass, Fail}, calls: 4, want: "still holds a section of the Organization"},
		{name: "the Organization goes with its consumer bound", set: func(f *swapFake) { f.catErr = errors.New("HTTP 403") },
			steps: []string{Pass, Pass, Pass, Pass, Fail, Pass}, calls: 3, want: "HTTP 403"},
		{name: "the Organization goes with its consumer bound and its section stays", set: func(f *swapFake) {
			f.catErr, f.keepSection = errors.New("HTTP 403"), true
		}, steps: []string{Pass, Pass, Pass, Pass, Fail, Fail}, calls: 3, want: "still holds a section of the Organization"},
	}
	for _, cs := range swapCases {
		for _, tc := range cases {
			t.Run(cs.id+"/"+tc.name, func(t *testing.T) {
				f := newSwapFake(cs)
				tc.set(f)
				r := runCheck(t, "svc-swap", swapCheck(f), &CheckContext{})
				failed := strings.Join(failedSteps(r), "\n")
				if got := pgSteps(r); !reflect.DeepEqual(got, tc.steps) || !strings.Contains(failed, tc.want) || len(f.calls) != tc.calls || f.removed != 1 {
					t.Errorf("steps %v (want %v), calls %q, removed %d, failed %q (want %q)", got, tc.steps, f.calls, f.removed, failed, tc.want)
				}
			})
		}
	}
}

// TestSvcSwapFailures: each defect of the route, the section, the binding or
// the catalogue fails the step that measures it, no later step runs but the
// removal, on both checks.
func TestSvcSwapFailures(t *testing.T) {
	recorded := []string{Pass, Fail, Pass}
	sectioned := []string{Pass, Pass, Fail, Pass}
	served := []string{Pass, Pass, Pass, Fail, Pass}
	listed := []string{Pass, Pass, Pass, Pass, Fail, Pass}
	bindingSet := func(key string, v func(cs svcSwapCase) any) func(f *swapFake) {
		return func(f *swapFake) { f.binding()[key] = v(f.cs) }
	}
	contextSet := func(change func(c obj, cs svcSwapCase)) func(f *swapFake) {
		return func(f *swapFake) { change(f.binding()["context"].(obj), f.cs) }
	}
	accept := func(f *swapFake, path string) (string, error) {
		f.bao[path] = f.cs.id
		return "written", nil
	}
	cases := []struct {
		name  string
		after func(f *swapFake)
		steps []string
		want  func(cs svcSwapCase) string
	}{
		{name: "no record in the Organization's repository", after: func(f *swapFake) { f.record = nil }, steps: recorded,
			want: func(cs svcSwapCase) string { return "timed out after 50ms; last observed: no file " + cs.record() }},
		{name: "the record binds no alias", after: func(f *swapFake) {
			delete(kube.Object(f.record).Get("spec", "parameters", "bindings").(obj), f.cs.alias)
		},
			steps: recorded, want: func(cs svcSwapCase) string { return "binds no alias " + cs.alias }},
		{name: "the binding names an implementation of its own", after: bindingSet("implementation", func(cs svcSwapCase) any { return cs.shared + "-managed" }),
			steps: recorded, want: func(cs svcSwapCase) string { return `implementation "` + cs.shared + `-managed"` }},
		{name: "the binding path is of another Organization", after: bindingSet("path", func(cs svcSwapCase) any { return "mounted/data/acme/shared/binding-" + cs.alias + "/e1" }),
			steps: recorded, want: func(cs svcSwapCase) string { return `path "mounted/data/acme/` }},
		{name: "the binding path is at epoch 0", after: bindingSet("path", func(cs svcSwapCase) any { return swapPathOf(cs, 0) }),
			steps: recorded, want: func(cs svcSwapCase) string { return `path "` + swapPathOf(cs, 0) + `"` }},
		{name: "the binding of another contract", after: bindingSet("contract", func(svcSwapCase) any { return "v2" }),
			steps: recorded, want: func(svcSwapCase) string { return `contract "v2"` }},
		{name: "the Context is not in the shared mode", after: contextSet(func(c obj, _ svcSwapCase) { c["consumer"].(obj)["mode"] = "dedicated" }),
			steps: recorded, want: func(svcSwapCase) string { return "the Context recorded for" }},
		{name: "the Context names another namespace", after: contextSet(func(c obj, cs svcSwapCase) { c["consumer"].(obj)["namespace"] = cs.org + "-prod" }),
			steps: recorded, want: func(cs svcSwapCase) string { return "in namespace " + cs.org }},
		{name: "the Context names another path", after: contextSet(func(c obj, cs svcSwapCase) { c["binding"] = obj{"path": swapPathOf(cs, 2)} }),
			steps: recorded, want: func(cs svcSwapCase) string { return "the binding path " + swapPathOf(cs, 1) }},
		{name: "no document in the second region", after: func(f *swapFake) { delete(f.sections, "region-b") },
			steps: sectioned, want: func(cs svcSwapCase) string {
				return "region region-b: timed out after 50ms; last observed: region region-b"
			}},
		{name: "the section holds another path", after: func(f *swapFake) { f.sections["region-a"][0]["binding"] = obj{"path": swapPathOf(f.cs, 2)} },
			steps: sectioned, want: func(cs svcSwapCase) string { return "region region-a: timed out" }},
		{name: "the section does not name the Organization's identity", after: func(f *swapFake) {
			delete(f.sections["region-a"][0]["consumer"].(obj), "organizationId")
		},
			steps: sectioned, want: func(cs svcSwapCase) string { return "region region-a: timed out" }},
		{name: "the section holds the Context twice", after: func(f *swapFake) {
			f.sections["region-b"] = append(f.sections["region-b"], swapContextOf(f.cs, swapPathOf(f.cs, 1)))
		},
			steps: sectioned, want: func(svcSwapCase) string { return "holds 2 Contexts" }},
		{name: "the section is under another namespace", after: func(f *swapFake) { f.nsKey = f.cs.org + "-prod" },
			steps: sectioned, want: func(cs svcSwapCase) string { return "holds no Context of " + cs.app }},
		{name: "the document is YAML", after: func(f *swapFake) { f.yaml = true },
			steps: sectioned, want: func(cs svcSwapCase) string { return "the values of " + cs.section() + " are not JSON" }},
		{name: "no binding at the path", after: func(f *swapFake) { delete(f.bao, swapPathOf(f.cs, 1)) },
			steps: served, want: func(cs svcSwapCase) string { return "last observed: no binding at " + swapPathOf(cs, 1) }},
		{name: "another writer wrote the binding", after: func(f *swapFake) { f.bao[swapPathOf(f.cs, 1)] = svcSwapNoProvider },
			steps: served, want: func(cs svcSwapCase) string { return `was written by "(no key provider)"; want ` + cs.shared }},
		{name: "the second write is accepted", after: func(f *swapFake) { f.write = accept },
			steps: served, want: func(svcSwapCase) string { return "was written; one binding path has one writer" }},
		{name: "the binding changes at the refused write", after: func(f *swapFake) {
			f.write = func(f *swapFake, path string) (string, error) { f.bao[path] = "bp-other"; return "refused", nil }
		}, steps: served, want: func(svcSwapCase) string { return `after the refused write the binding at` }},
		{name: "the consumer depends on the instance", after: func(f *swapFake) {
			f.hrs[0] = proofsWith(f.hrs[0], func(o obj) { o["spec"].(obj)["dependsOn"] = []any{obj{"name": f.cs.instance}} })
		}, steps: served, want: func(svcSwapCase) string { return "a consumer of a shared instance has no dependsOn" }},
		{name: "the function test fails", after: func(f *swapFake) {
			f.jobs = []obj{proofsJobOf(f.cs.org, f.cs.app+"-function-test", "Failed")}
		}, steps: served, want: func(cs svcSwapCase) string { return "the function test of " + cs.app + " is fail" }},
		{name: "the function test still fails after Flux gave up", after: func(f *swapFake) {
			f.hrs = []obj{proofsHR(f.cs.org, f.cs.app, f.cs.consumer, map[string]string{f.cs.app + "-function-test": "Failed"})}
			f.jobs = []obj{proofsJobOf(f.cs.org, f.cs.app+"-function-test", "")}
		}, steps: served, want: func(cs svcSwapCase) string { return cs.app + "-function-test is not complete" }},
		{name: "no HelmRelease of the consumer", after: func(f *swapFake) { f.hrs = nil },
			steps: served, want: func(cs svcSwapCase) string { return "no HelmRelease labelled catalyst.openova.io/app=" + cs.app }},
		{name: "an Application of the shared implementation", after: func(f *swapFake) {
			f.apps = append(f.apps, obj{"metadata": obj{"name": f.cs.instance}, "spec": obj{"blueprintRef": obj{"name": f.cs.shared}}})
		}, steps: served, want: func(svcSwapCase) string { return "a shared implementation has no Application of its own" }},
		{name: "no Application of the consumer", after: func(f *swapFake) { f.apps = nil },
			steps: served, want: func(cs svcSwapCase) string { return "no Application " + cs.app + " of " + cs.consumer }},
		{name: "the catalogue shows no binding", after: func(f *swapFake) { f.bindings = nil },
			steps: listed, want: func(cs svcSwapCase) string { return "shows no binding " + cs.alias + " of " + cs.app }},
		{name: "the catalogue shows the section not in place", after: func(f *swapFake) { f.bindings[0].SectionInPlace = false },
			steps: listed, want: func(svcSwapCase) string { return "with sectionInPlace false" }},
		{name: "the catalogue shows another implementation", after: func(f *swapFake) { f.bindings[0].Implementation = f.cs.shared + "-managed" },
			steps: listed, want: func(cs svcSwapCase) string { return `by "` + cs.shared + `-managed"` }},
		{name: "the catalogue shows another path", after: func(f *swapFake) { f.bindings[0].Path = swapPathOf(f.cs, 2) },
			steps: listed, want: func(cs svcSwapCase) string { return `at "` + swapPathOf(cs, 2) + `"` }},
		{name: "the catalogue cannot be read", after: func(f *swapFake) { f.catErr = errors.New("HTTP 403") },
			steps: listed, want: func(svcSwapCase) string { return "last observed: the catalogue's read route: HTTP 403" }},
	}
	for _, cs := range swapCases {
		for _, tc := range cases {
			t.Run(cs.id+"/"+tc.name, func(t *testing.T) {
				f := newSwapFake(cs)
				f.after = tc.after
				r := runCheck(t, "svc-swap", swapCheck(f), &CheckContext{})
				failed := strings.Join(failedSteps(r), "\n")
				if got := pgSteps(r); !reflect.DeepEqual(got, tc.steps) || !strings.Contains(failed, tc.want(cs)) || f.removed != 1 {
					t.Errorf("steps %v (want %v), removed %d times, failed %q (want %q)", got, tc.steps, f.removed, failed, tc.want(cs))
				}
			})
		}
	}
}

// TestSvcSwapLatePass: a function test that Flux recorded as failed and whose Job passed since then
// is green on both checks.
func TestSvcSwapLatePass(t *testing.T) {
	for _, cs := range swapCases {
		t.Run(cs.id, func(t *testing.T) {
			f := newSwapFake(cs)
			f.after = func(f *swapFake) {
				f.hrs = []obj{proofsHR(cs.org, cs.app, cs.consumer, map[string]string{cs.app + "-function-test": "Failed"})}
				f.jobs = []obj{proofsJobOf(cs.org, cs.app+"-function-test", "Complete")}
			}
			r := runCheck(t, "svc-swap", swapCheck(f), &CheckContext{})
			if steps, failed := pgSteps(r), failedSteps(r); len(steps) != 7 || len(failed) != 0 {
				t.Errorf("steps %v, failed %q", steps, failed)
			}
		})
	}
}

// TestSvcSwapInstallFails: an install or an Organization that fails stops the
// chain and the removal still runs; a run without a region is refused.
func TestSvcSwapInstallFails(t *testing.T) {
	f := newSwapFake(svcSwapG02)
	c := swapCheck(f)
	c.install = func(context.Context, *CheckContext, string, string, string, map[string]any, []map[string]any) error {
		return errors.New("the Application svc-g02 is not Ready")
	}
	r := runCheck(t, "svc-swap", c, &CheckContext{})
	if got := pgSteps(r); !reflect.DeepEqual(got, []string{Fail, Pass}) || f.removed != 1 || !strings.Contains(strings.Join(failedSteps(r), ""), "not Ready") {
		t.Errorf("install fails: steps %v, removed %d, failed %q", got, f.removed, failedSteps(r))
	}
	// The failure says how far the binding came: region-a's document holds the
	// Context and its shared release has not deployed it, region-b has neither.
	f = newSwapFake(svcSwapG02)
	f.sections["region-a"] = []obj{swapContextOf(f.cs, swapPath(1))}
	f.sections["region-b"] = []obj{}
	c = swapCheck(f)
	c.install = func(context.Context, *CheckContext, string, string, string, map[string]any, []map[string]any) error {
		return errors.New("the Application svc-g02 is not Ready")
	}
	fake := c.kubectl
	c.kubectl = func(region kube.Region, ctx context.Context, in io.Reader, args ...string) ([]byte, error) {
		if strings.Join(args, " ") == "-n flux-system get "+svcSwapReleases+" bp-object-bucket -o json" && region.ID == "region-a" {
			return json.Marshal(obj{"status": obj{"conditions": []obj{{"type": "Ready", "status": "True", "reason": "UpgradeSucceeded"}},
				"history": []obj{{"version": 3, "lastDeployed": "2026-01-02T03:04:05Z"}}}})
		}
		return fake(region, ctx, in, args...)
	}
	said := strings.Join(failedSteps(runCheck(t, "svc-swap", c, &CheckContext{})), "")
	for _, want := range []string{"is not Ready; the way of its binding: region region-a: its Context is in bp-object-bucket-organization-contexts",
		"the release bp-object-bucket is Ready=True UpgradeSucceeded, revision 3 deployed 2026-01-02T03:04:05Z",
		"region region-b: its Context is not in bp-object-bucket-organization-contexts, the release bp-object-bucket is not read"} {
		if !strings.Contains(said, want) {
			t.Errorf("the failure is %q; want %q in it", said, want)
		}
	}
	f = newSwapFake(svcSwapG02)
	c = swapCheck(f)
	c.ensure = func(context.Context, *CheckContext, string) error { return errors.New("no Organization") }
	r = runCheck(t, "svc-swap", c, &CheckContext{})
	if got := pgSteps(r); !reflect.DeepEqual(got, []string{Fail, Pass}) || len(f.apps) != 0 || f.removed != 1 {
		t.Errorf("ensure fails: steps %v, apps %d, removed %d", got, len(f.apps), f.removed)
	}
	if err := (svcSwapCheck{}).Run(context.Background(), &CheckContext{}, nil); err == nil || !strings.Contains(err.Error(), "no region") {
		t.Errorf("no region: %v", err)
	}
	if _, err := svcSwapCatalogue(context.Background(), &CheckContext{}, "object-storage", svcSwapOrg); err == nil || !strings.Contains(err.Error(), "no console session") {
		t.Errorf("the catalogue without a session: %v", err)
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
	if want := map[string]string{paths[0]: svcSwapShared, paths[1]: "", paths[2]: svcSwapNoProvider}; err != nil || !reflect.DeepEqual(got, want) {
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

// TestSvcSwapReaders: the Git host reads a file of the Organization's
// repository through catalyst-api and decodes its YAML; OpenBao is read with a
// token of the Organization and the workload role, and written with a token of
// the producer and its role, at version 0; neither script ignores a failed
// revoke.
func TestSvcSwapReaders(t *testing.T) {
	var read, write string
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
		case line == "-n catalyst-system exec deploy/catalyst-api -- sh -c "+svcSwapReadIn(svcSwapOrg)+" sh intent/applications/gone.yaml":
			return []byte(`{"message":"Not Found"}` + "\n404"), nil
		case line == "create --dry-run=client -o json -f -" && in == "kind: Application\nmetadata: {name: svc-g02}\n":
			return []byte(`{"kind":"Application","metadata":{"name":"svc-g02"}}`), nil
		case line == "-n openbao get pods -l "+secScopeBaoPods+" --field-selector=status.phase=Running -o jsonpath={.items[*].metadata.name}":
			return []byte("openbao-0 openbao-1"), nil
		case line == "-n gate-svc-g02 create token default --duration=10m --audience=openbao":
			return []byte("a.b.c\n"), nil
		case line == "-n seaweedfs create token object-bucket --duration=10m --audience=openbao":
			return []byte("d.e.f\n"), nil
		case line == "-n openbao exec -i openbao-0 -c openbao -- sh -s" && strings.Contains(in, "role='producer-binding'"):
			wantBaoTLS(t, in)
			write = in
			return []byte("refused\n"), nil
		case line == "-n openbao exec -i openbao-0 -c openbao -- sh -s":
			wantBaoTLS(t, in)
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
	if !strings.Contains(svcSwapReadIn(svcSwapOrg), "/repos/gate-svc-g02/"+intentRepoName+"/contents/$1?ref=main") {
		t.Errorf("the read is not of the Organization's repository: %s", svcSwapReadIn(svcSwapOrg))
	}
	if _, _, err := g.read(context.Background(), kube.Region{}, "intent/applications/gone.yaml"); err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Errorf("a missing file: %v", err)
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
	if want := map[string]string{swapPath(1): svcSwapShared, swapPath(2): ""}; err != nil || !reflect.DeepEqual(providers, want) {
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
