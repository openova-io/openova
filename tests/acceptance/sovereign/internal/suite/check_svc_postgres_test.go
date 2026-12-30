package suite

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// pgFake is the Organization of the check: the Applications the install route
// writes and the HelmReleases of each consumer, read by a fake kubectl.
type pgFake struct {
	apps    []obj
	hrs     map[string][]obj
	calls   []string
	backing map[string][]map[string]any
	removed int
	// path is the binding path the install route gives a consumer.
	path func(app string) string
	// jobs are the function-test Jobs by Application; jobsRead changes them
	// before each read.
	jobs     map[string]obj
	jobsRead func(f *pgFake)
	// after changes the Organization once an install is done.
	after func(f *pgFake, app string)
}

// pgOwnPath is one binding path per consumer; pgOnePath is the path of the
// namespace and the alias alone, which both consumers share.
func pgOwnPath(app string) string {
	return "mounted/data/gate-svc-g04/shared/binding-" + app + "-database/e1"
}
func pgOnePath(string) string { return "mounted/data/gate-svc-g04/shared/binding-database/e1" }

func newPGFake() *pgFake {
	return &pgFake{hrs: map[string][]obj{}, jobs: map[string]obj{}, backing: map[string][]map[string]any{}, path: pgOwnPath}
}

func (f *pgFake) app(name string) obj {
	for _, a := range f.apps {
		if a["metadata"].(obj)["name"] == name {
			return a
		}
	}
	return nil
}

func pgApp(name, blueprint string, params obj) obj {
	return obj{"metadata": obj{"name": name, "namespace": svcPGOrg}, "spec": obj{"blueprintRef": obj{"name": blueprint}, "parameters": params}}
}

func pgHR(app, phase string) obj {
	return proofsHR(svcPGOrg, app, "bp-capability-probe", map[string]string{app + "-function-test": phase})
}

func pgJob(app, condition string) obj {
	return proofsJobOf(svcPGOrg, app+"-function-test", condition)
}

// install does what the install route and Flux do: the consumer with its
// binding, a Context on the provider (created on the first install), and a
// HelmRelease whose function test passed.
func (f *pgFake) install(_ context.Context, _ *CheckContext, org, bp, name string, values map[string]any, backing []map[string]any) error {
	f.calls = append(f.calls, "install "+org+" "+bp+" "+name)
	f.backing[name] = backing
	if values != nil {
		return errors.New("values are not nil")
	}
	path := f.path(name)
	f.apps = append(f.apps, pgApp(name, bp, obj{"bindings": obj{"database": obj{"capability": "postgres", "contract": "v1", "path": path, "mountPath": "/bindings/database"}}}))
	if f.app(svcPGProvider) == nil {
		f.apps = append(f.apps, pgApp(svcPGProvider, "bp-postgres", obj{"databases": []any{}}))
	}
	params := f.app(svcPGProvider)["spec"].(obj)["parameters"].(obj)
	params["databases"] = append(params["databases"].([]any), obj{"name": name, "capability": "postgres", "contract": "v1", "alias": "database", "binding": obj{"path": path}})
	f.hrs[name] = []obj{pgHR(name, "Succeeded")}
	f.jobs[name] = pgJob(name, "Complete")
	if f.after != nil {
		f.after(f, name)
	}
	return nil
}

func (f *pgFake) kubectl(_ kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
	line := strings.Join(args, " ")
	switch {
	case strings.Contains(line, "get "+svcPGApps):
		return json.Marshal(obj{"items": f.apps})
	case strings.Contains(line, "get helmreleases.helm.toolkit.fluxcd.io -l "+secAppAppLabel+"="):
		app := line[strings.LastIndex(line, "=")+1 : strings.LastIndex(line, " -o json")]
		return json.Marshal(obj{"items": f.hrs[app]})
	case line == "-A get jobs.batch -l "+functionTestLabel+"=true -o json":
		if f.jobsRead != nil {
			f.jobsRead(f)
		}
		return json.Marshal(obj{"items": slices.Collect(maps.Values(f.jobs))})
	}
	return nil, errors.New("unexpected kubectl " + line)
}

func pgCheck(f *pgFake) svcPGCheck {
	return svcPGCheck{kubectl: f.kubectl, install: f.install,
		ensure: func(_ context.Context, _ *CheckContext, slug string) error {
			f.calls = append(f.calls, "ensure "+slug)
			return nil
		},
		remove: func(_ context.Context, _ *CheckContext, slug string) error {
			f.calls = append(f.calls, "remove "+slug)
			f.removed++
			return nil
		},
		waits: svcPGWaits{proof: 50 * time.Millisecond, every: time.Millisecond}}
}

func pgSteps(r *runner) []string {
	out := []string{}
	for _, s := range r.run.Steps {
		out = append(out, string(s.Status))
	}
	return out
}

// TestSvcPGJourney: a consumer creates the instance, a second reuses it, each
// on its own path with a passing function test, and the Organization goes.
func TestSvcPGJourney(t *testing.T) {
	f := newPGFake()
	r := runCheck(t, "svc-pg", pgCheck(f), &CheckContext{})
	if got, want := pgSteps(r), []string{Pass, Pass, Pass, Pass, Pass}; !reflect.DeepEqual(got, want) {
		t.Fatalf("steps %v, want %v; failed %q", got, want, failedSteps(r))
	}
	wantCalls := []string{"ensure gate-svc-g04", "install gate-svc-g04 bp-capability-probe svc-g04-new", "install gate-svc-g04 bp-capability-probe svc-g04-reuse", "remove gate-svc-g04"}
	if !reflect.DeepEqual(f.calls, wantCalls) {
		t.Errorf("calls %q, want %q", f.calls, wantCalls)
	}
	wantBacking := map[string][]map[string]any{
		"svc-g04-new":   {{"capability": "postgres", "alias": "database", "mode": "create"}},
		"svc-g04-reuse": {{"capability": "postgres", "alias": "database", "mode": "reuse", "instance": "svc-g04-new-database"}},
	}
	if !reflect.DeepEqual(f.backing, wantBacking) {
		t.Errorf("backing %v, want %v", f.backing, wantBacking)
	}
}

// TestSvcPGFailures: each defect fails the step that measures it, no later
// step runs but the removal, and empty data never passes.
func TestSvcPGFailures(t *testing.T) {
	ctxOf := func(f *pgFake, name string) obj {
		for _, c := range f.app(svcPGProvider)["spec"].(obj)["parameters"].(obj)["databases"].([]any) {
			if c.(obj)["name"] == name {
				return c.(obj)
			}
		}
		return nil
	}
	cases := []struct {
		name  string
		after func(f *pgFake, app string)
		path  func(string) string
		steps []string
		want  string
	}{
		{name: "both consumers on one path", path: pgOnePath, steps: []string{Pass, Pass, Pass, Fail, Pass}, want: "svc-g04-new and svc-g04-reuse are bound to one path mounted/data/gate-svc-g04/shared/binding-database/e1"},
		{name: "function test failed", after: func(f *pgFake, app string) { f.jobs[app] = pgJob(app, "Failed") }, steps: []string{Pass, Fail, Pass}, want: "the function test of svc-g04-new is fail"},
		{name: "function test of the reuse failed", after: func(f *pgFake, app string) {
			if app == svcPGReuse {
				f.jobs[app] = pgJob(app, "Failed")
			}
		}, steps: []string{Pass, Pass, Pass, Fail, Pass}, want: "the function test of svc-g04-reuse is fail"},
		{name: "no HelmRelease", after: func(f *pgFake, app string) { delete(f.hrs, app) }, steps: []string{Pass, Fail, Pass}, want: "no HelmRelease labelled catalyst.openova.io/app=svc-g04-new"},
		{name: "function test still fails after Flux gave up", after: func(f *pgFake, app string) {
			f.hrs[app], f.jobs[app] = []obj{pgHR(app, "Failed")}, pgJob(app, "")
		}, steps: []string{Pass, Fail, Pass}, want: "svc-g04-new-function-test is not complete (active 1, failed 0, succeeded 0)"},
		{name: "function test never settles", after: func(f *pgFake, app string) {
			f.hrs[app][0]["status"].(obj)["observedGeneration"] = 1
		}, steps: []string{Pass, Fail, Pass}, want: "timed out after 50ms; last observed: svc-g04-new: status.observedGeneration 1"},
		{name: "no function test", after: func(f *pgFake, app string) {
			f.hrs[app][0]["spec"].(obj)["test"] = obj{"enable": false}
		}, steps: []string{Pass, Fail, Pass}, want: "the function test of svc-g04-new is none: spec.test.enable is not true"},
		{name: "a second bp-postgres instance", after: func(f *pgFake, app string) {
			f.apps = append(f.apps, pgApp("other", "bp-postgres", obj{}))
		}, steps: []string{Pass, Fail, Pass}, want: "the bp-postgres instances of gate-svc-g04 are [svc-g04-new-database other]; want only svc-g04-new-database"},
		{name: "no instance", after: func(f *pgFake, app string) { f.apps = f.apps[:1] }, steps: []string{Pass, Fail, Pass}, want: "the bp-postgres instances of gate-svc-g04 are []"},
		{name: "no Context of the consumer", after: func(f *pgFake, app string) {
			f.app(svcPGProvider)["spec"].(obj)["parameters"].(obj)["databases"] = []any{}
		}, steps: []string{Pass, Fail, Pass}, want: "svc-g04-new-database holds no Context named svc-g04-new"},
		{name: "Context at another path", after: func(f *pgFake, app string) {
			ctxOf(f, app)["binding"] = obj{"path": "mounted/data/gate-svc-g04/shared/binding-x/e1"}
		}, steps: []string{Pass, Fail, Pass}, want: `path "mounted/data/gate-svc-g04/shared/binding-x/e1"; want postgres, v1 and`},
		{name: "Context of another contract", after: func(f *pgFake, app string) { ctxOf(f, app)["contract"] = "v2" }, steps: []string{Pass, Fail, Pass}, want: `contract "v2"`},
		{name: "binding of another contract", after: func(f *pgFake, app string) {
			f.app(app)["spec"].(obj)["parameters"].(obj)["bindings"].(obj)["database"].(obj)["contract"] = "v2"
		}, steps: []string{Pass, Fail, Pass}, want: "want capability postgres, contract v1, mountPath /bindings/database and a path"},
		{name: "no binding", after: func(f *pgFake, app string) { f.app(app)["spec"].(obj)["parameters"] = obj{} }, steps: []string{Pass, Fail, Pass}, want: "the binding database of svc-g04-new is map[]"},
		{name: "no consumer", after: func(f *pgFake, app string) { f.apps = f.apps[1:] }, steps: []string{Pass, Fail, Pass}, want: "no Application svc-g04-new in namespace gate-svc-g04"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newPGFake()
			f.after = tc.after
			if tc.path != nil {
				f.path = tc.path
			}
			r := runCheck(t, "svc-pg", pgCheck(f), &CheckContext{})
			failed := strings.Join(failedSteps(r), "\n")
			if got := pgSteps(r); !reflect.DeepEqual(got, tc.steps) || !strings.Contains(failed, tc.want) || f.removed != 1 {
				t.Errorf("steps %v (want %v), removed %d times, failed %q (want %q)", got, tc.steps, f.removed, failed, tc.want)
			}
		})
	}
}

// TestSvcPGInstallFails: an install that fails stops the chain; the removal
// still runs, and a reuse that never gets Ready on a shared path says so.
func TestSvcPGInstallFails(t *testing.T) {
	for _, tc := range []struct {
		name, fail string
		path       func(string) string
		steps      []string
		want       string
	}{
		{name: "create", fail: svcPGNew, path: pgOwnPath, steps: []string{Fail, Pass}, want: "not Ready"},
		{name: "reuse on its own path", fail: svcPGReuse, path: pgOwnPath, steps: []string{Pass, Pass, Fail, Pass}, want: "not Ready"},
		{name: "reuse on a shared path", fail: svcPGReuse, path: pgOnePath, steps: []string{Pass, Pass, Fail, Pass}, want: "not Ready; svc-g04-new and svc-g04-reuse are bound to one path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPGFake()
			f.path = tc.path
			c := pgCheck(f)
			c.install = func(ctx context.Context, cc *CheckContext, org, bp, name string, values map[string]any, backing []map[string]any) error {
				err := f.install(ctx, cc, org, bp, name, values, backing)
				if name == tc.fail {
					return errors.New("the Application " + name + " is not Ready")
				}
				return err
			}
			r := runCheck(t, "svc-pg", c, &CheckContext{})
			failed := strings.Join(failedSteps(r), "\n")
			if got := pgSteps(r); !reflect.DeepEqual(got, tc.steps) || !strings.Contains(failed, tc.want) || f.removed != 1 {
				t.Errorf("steps %v (want %v), removed %d times, failed %q (want %q)", got, tc.steps, f.removed, failed, tc.want)
			}
			if tc.path(svcPGNew) != tc.path(svcPGReuse) && strings.Contains(failed, "bound to one path") {
				t.Errorf("own paths reported as shared: %q", failed)
			}
		})
	}
	f := newPGFake()
	c := pgCheck(f)
	c.ensure = func(context.Context, *CheckContext, string) error { return errors.New("no Organization") }
	r := runCheck(t, "svc-pg", c, &CheckContext{})
	if got := pgSteps(r); !reflect.DeepEqual(got, []string{Fail, Pass}) || len(f.backing) != 0 || f.removed != 1 {
		t.Errorf("ensure fails: steps %v, installs %d, removed %d", got, len(f.backing), f.removed)
	}
	if err := (svcPGCheck{}).Run(context.Background(), &CheckContext{}, nil); err == nil || !strings.Contains(err.Error(), "no region") {
		t.Errorf("no region: %v", err)
	}
}

// TestSvcPGLatePass: Flux gave up on both function tests and recorded Failed;
// their Jobs passed later, so the check is green.
func TestSvcPGLatePass(t *testing.T) {
	f, reads := newPGFake(), 0
	f.after = func(f *pgFake, app string) {
		f.hrs[app], f.jobs[app] = []obj{pgHR(app, "Failed")}, pgJob(app, "")
	}
	f.jobsRead = func(f *pgFake) {
		if reads++; reads%3 != 0 {
			return
		}
		for app := range f.jobs {
			f.jobs[app] = pgJob(app, "Complete")
		}
	}
	if failed := failedSteps(runCheck(t, "svc-pg", pgCheck(f), &CheckContext{})); len(failed) != 0 {
		t.Fatalf("failed %q", failed)
	}
}
