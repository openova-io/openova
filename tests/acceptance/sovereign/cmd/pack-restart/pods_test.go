package main

import (
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// t0 is the clock at the start of every test; the half second proves that a
// reading is compared to the restart to the second.
var t0 = time.Date(2026, 12, 17, 10, 0, 0, 500_000_000, time.UTC)

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func obj(js string) kube.Object {
	var o kube.Object
	if err := json.Unmarshal([]byte(js), &o); err != nil {
		panic(err)
	}
	return o
}

// podSpec describes a pod of a fixture.
type podSpec struct {
	ns, name, uid, node, kind, owner, phase, since string
	notReady, deleting, crash                      bool
	restarts                                       int
}

func (s podSpec) object() kube.Object {
	o := kube.Object{
		"metadata": map[string]any{"namespace": s.ns, "name": s.name, "uid": s.uid},
		"spec":     map[string]any{"nodeName": s.node},
	}
	meta := o["metadata"].(map[string]any)
	if s.kind != "" {
		meta["ownerReferences"] = []any{map[string]any{"kind": s.kind, "name": s.owner, "controller": true}}
	}
	if s.deleting {
		meta["deletionTimestamp"] = stamp(t0)
	}
	ready, phase := "True", s.phase
	if s.notReady {
		ready = "False"
	}
	if phase == "" {
		phase = "Running"
	}
	state := map[string]any{"running": map[string]any{}}
	if s.crash {
		state = map[string]any{"waiting": map[string]any{"reason": "CrashLoopBackOff"}}
	}
	o["status"] = map[string]any{
		"phase":             phase,
		"conditions":        []any{map[string]any{"type": "Ready", "status": ready, "lastTransitionTime": s.since}},
		"containerStatuses": []any{map[string]any{"name": "main", "restartCount": s.restarts, "state": state}},
	}
	return toObject(o)
}

// toObject round-trips o through JSON, as kubectl's output would be read.
func toObject(o kube.Object) kube.Object {
	b, err := json.Marshal(o)
	if err != nil {
		panic(err)
	}
	return obj(string(b))
}

func snap(specs ...podSpec) snapshot {
	s := snapshot{}
	for _, p := range specs {
		s.Pods = append(s.Pods, podOf(p.object()))
	}
	return s
}

func TestMaxRestartsIsTheBoundOfFNDG04(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "../../internal/suite/check_releases.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	ast.Inspect(f, func(n ast.Node) bool {
		vs, ok := n.(*ast.ValueSpec)
		if !ok || len(vs.Names) != 1 || vs.Names[0].Name != "maxRestarts" || len(vs.Values) != 1 {
			return true
		}
		lit, ok := vs.Values[0].(*ast.BasicLit)
		if !ok {
			t.Fatalf("maxRestarts of FND-G04 is not a literal")
		}
		v, err := strconv.Atoi(lit.Value)
		if err != nil || v != maxRestarts {
			t.Fatalf("FND-G04 bounds restarts at %s, pack-restart at %d", lit.Value, maxRestarts)
		}
		found = true
		return false
	})
	if !found {
		t.Fatal("no maxRestarts in internal/suite/check_releases.go")
	}
}

func TestOwnerOf(t *testing.T) {
	for _, tc := range []struct{ js, kind, owner string }{
		{`{"metadata":{"namespace":"n","name":"p"}}`, "Pod", "n/Pod/p"},
		{`{"metadata":{"namespace":"n","name":"p","ownerReferences":[{"kind":"Node","name":"x"},{"kind":"DaemonSet","name":"d","controller":true}]}}`, "DaemonSet", "n/DaemonSet/d"},
		{`{"metadata":{"namespace":"n","name":"p","ownerReferences":[{"kind":"StatefulSet","name":"s"}]}}`, "StatefulSet", "n/StatefulSet/s"},
		{`{"metadata":{"namespace":"n","name":"p","labels":{"pod-template-hash":"abc"},"ownerReferences":[{"kind":"ReplicaSet","name":"api-abc","controller":true}]}}`, "Deployment", "n/Deployment/api"},
		{`{"metadata":{"namespace":"n","name":"p","labels":{"pod-template-hash":"abc"},"ownerReferences":[{"kind":"ReplicaSet","name":"api-xyz","controller":true}]}}`, "ReplicaSet", "n/ReplicaSet/api-xyz"},
	} {
		if kind, owner := ownerOf(obj(tc.js)); kind != tc.kind || owner != tc.owner {
			t.Errorf("%s: got %s %s, want %s %s", tc.js, kind, owner, tc.kind, tc.owner)
		}
	}
}

func TestPodOf(t *testing.T) {
	o := obj(`{"metadata":{"namespace":"n","name":"p","uid":"u","deletionTimestamp":"x"},"spec":{"nodeName":"w"},
	"status":{"phase":"Running","conditions":[{"type":"Ready","status":"True","lastTransitionTime":"2026-12-17T10:00:00Z"}],
	"initContainerStatuses":[{"name":"init","restartCount":1}],
	"containerStatuses":[{"name":"main","restartCount":4,"state":{"waiting":{"reason":"CrashLoopBackOff"}}}]}}`)
	want := pod{Owner: "n/Pod/p", Kind: "Pod", Name: "n/p", UID: "u", Node: "w", Phase: "Running", Ready: true,
		ReadySince: "2026-12-17T10:00:00Z", Deleting: true,
		Containers: []container{{Name: "init", Restarts: 1}, {Name: "main", Restarts: 4, CrashLooping: true}}}
	if got := podOf(o); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
	if got := podOf(obj(`{"metadata":{"name":"p"},"status":{"conditions":[{"type":"Ready","status":"False"}]}}`)); got.Ready {
		t.Fatal("a pod whose Ready is False is ready")
	}
}

func TestReadyAfter(t *testing.T) {
	for _, tc := range []struct {
		name  string
		p     pod
		node  string
		ready bool
	}{
		{"not ready", pod{Node: "w", ReadySince: stamp(t0)}, "w", false},
		{"ready before the restart on another node", pod{Node: "x", Ready: true, ReadySince: stamp(t0.Add(-time.Hour))}, "w", true},
		{"ready on the node before the restart", pod{Node: "w", Ready: true, ReadySince: stamp(t0.Add(-time.Second))}, "w", false},
		{"ready on the node in the second of the restart", pod{Node: "w", Ready: true, ReadySince: stamp(t0)}, "w", true},
		{"ready on the node with no time", pod{Node: "w", Ready: true}, "w", false},
		{"no node restarted", pod{Node: "w", Ready: true}, "", true},
	} {
		if got := readyAfter(tc.p, tc.node, t0); got != tc.ready {
			t.Errorf("%s: ready %v, want %v", tc.name, got, tc.ready)
		}
	}
}

func TestRunning(t *testing.T) {
	s := snap(
		podSpec{ns: "n", name: "a1", node: "x", kind: "ReplicaSet", owner: "a"},
		podSpec{ns: "n", name: "a2", node: "x", kind: "ReplicaSet", owner: "a"},
		podSpec{ns: "n", name: "j", node: "x", kind: "Job", owner: "j"},
		podSpec{ns: "n", name: "bare", node: "x"},
		podSpec{ns: "n", name: "pending", node: "x", kind: "StatefulSet", owner: "s", phase: "Pending"},
		podSpec{ns: "n", name: "unready", node: "x", kind: "StatefulSet", owner: "s", notReady: true},
		podSpec{ns: "n", name: "going", node: "x", kind: "StatefulSet", owner: "s", deleting: true},
		podSpec{ns: "n", name: "ds-stale", node: "w", kind: "DaemonSet", owner: "d", since: stamp(t0.Add(-time.Minute))},
		podSpec{ns: "n", name: "ds-new", node: "w", kind: "DaemonSet", owner: "e", since: stamp(t0)},
	)
	want := map[string]int{"n/ReplicaSet/a": 2, "n/DaemonSet/e": 1}
	if got := running(s, "w", t0); !reflect.DeepEqual(got, want) {
		t.Fatalf("after the restart of w: got %v, want %v", got, want)
	}
	want["n/DaemonSet/d"] = 1
	if got := running(s, "", time.Time{}); !reflect.DeepEqual(got, want) {
		t.Fatalf("before the restart: got %v, want %v", got, want)
	}
}

const nodeOK = `{"status":{"conditions":[{"type":"Ready","status":"True","lastHeartbeatTime":"%s"}]}}`

func hrList(items ...string) string { return `{"items":[` + strings.Join(items, ",") + `]}` }

const hrReady = `{"metadata":{"namespace":"f","name":"r"},"status":{"conditions":[{"type":"Ready","status":"True"}]}}`

// region answers the reads of notBack and readPods from fixed texts.
type region struct {
	node, hrs, orgs, pods string
	fail                  map[string]error
}

func (r region) reply(line string, _ command) (string, error) {
	for k, err := range r.fail {
		if strings.Contains(line, k) {
			return "", err
		}
	}
	switch {
	case strings.Contains(line, " get node "):
		return r.node, nil
	case strings.Contains(line, " get "+hrResource+" "):
		return r.hrs, nil
	case strings.Contains(line, " get namespaces "):
		return r.orgs, nil
	case strings.Contains(line, " get pods "):
		return r.pods, nil
	}
	return "", errors.New("unexpected " + line)
}

func listOf(specs ...podSpec) string {
	items := make([]any, 0, len(specs))
	for _, s := range specs {
		items = append(items, s.object())
	}
	b, _ := json.Marshal(map[string]any{"items": items})
	return string(b)
}

func TestNotBack(t *testing.T) {
	api := podSpec{ns: "n", name: "api", node: "x", kind: "StatefulSet", owner: "api"}
	ds := podSpec{ns: "n", name: "ds", node: "w", kind: "DaemonSet", owner: "ds", since: stamp(t0)}
	want := map[string]int{"n/StatefulSet/api": 1, "n/DaemonSet/ds": 1}
	back := region{node: strings.Replace(nodeOK, "%s", stamp(t0), 1), hrs: hrList(hrReady), orgs: `{"items":[]}`, pods: listOf(api, ds)}
	with := func(f func(*region)) region { r := back; f(&r); return r }
	staleDS := ds
	staleDS.since = stamp(t0.Add(-time.Second))
	api2 := api
	api2.name = "api-2"
	for _, tc := range []struct {
		name string
		r    region
		left []string
	}{
		{"back", back, nil},
		{"more pods than before is back", with(func(r *region) { r.pods = listOf(api, api2, ds) }), nil},
		{"stale heartbeat", with(func(r *region) { r.node = strings.Replace(nodeOK, "%s", stamp(t0.Add(-time.Second)), 1) }),
			[]string{`node w has not reported since the restart: its last heartbeat is "2026-12-17T09:59:59Z"`}},
		{"node not Ready", with(func(r *region) { r.node = `{"status":{"conditions":[{"type":"Ready","status":"Unknown"}]}}` }),
			[]string{"node w is not Ready"}},
		{"cordoned", with(func(r *region) {
			r.node = `{"spec":{"unschedulable":true},"status":{"conditions":[{"type":"Ready","status":"True","lastHeartbeatTime":"` + stamp(t0) + `"}]}}`
		}), []string{"node w is cordoned"}},
		{"unreadable node", with(func(r *region) { r.fail = map[string]error{" get node ": errors.New("refused")} }), []string{"refused"}},
		{"node not JSON", with(func(r *region) { r.node = "{" }),
			[]string{"node w is not Ready", "node w: unexpected end of JSON input"}},
		{"no HelmRelease", with(func(r *region) { r.hrs = hrList() }), []string{"no HelmRelease was found: nothing was measured"}},
		{"HelmReleases unreadable", with(func(r *region) { r.fail = map[string]error{hrResource: errors.New("no hr")} }), []string{"no hr"}},
		{"HelmRelease states", with(func(r *region) {
			r.hrs = hrList(hrReady,
				`{"metadata":{"namespace":"f","name":"s"},"status":{"conditions":[{"type":"Ready","status":"False"},{"type":"Stalled","status":"True"}]}}`,
				`{"metadata":{"namespace":"f","name":"n"}}`,
				`{"metadata":{"namespace":"f","name":"u"},"status":{"conditions":[{"type":"Ready","status":"False","reason":"Progressing"}]}}`,
				`{"metadata":{"namespace":"f","name":"z"},"spec":{"suspend":true}}`)
		}), []string{"HelmRelease f/n has no Ready condition", "HelmRelease f/s is stalled", "HelmRelease f/u is Ready=False (Progressing)"}},
		{"fewer pods", with(func(r *region) { r.pods = listOf(ds) }), []string{"n/StatefulSet/api runs 0 of 1 ready pods"}},
		{"the stale-ready DaemonSet pod is not back", with(func(r *region) { r.pods = listOf(api, staleDS) }),
			[]string{"n/DaemonSet/ds runs 0 of 1 ready pods"}},
		{"pods unreadable", with(func(r *region) { r.fail = map[string]error{" get pods ": errors.New("no pods")} }), []string{"no pods"}},
	} {
		tl := &tool{r: &fake{reply: tc.r.reply}}
		if got := tl.notBack(context.Background(), "kc", "w", t0, want); !reflect.DeepEqual(got, tc.left) {
			t.Errorf("%s:\n got %q\nwant %q", tc.name, got, tc.left)
		}
	}
}

func TestReadPods(t *testing.T) {
	f := &fake{reply: region{
		orgs: `{"items":[{"metadata":{"name":"acme","labels":{"openova.io/organization":"acme"}}}]}`,
		pods: listOf(podSpec{ns: "n", name: "b"}, podSpec{ns: "acme", name: "wp"}, podSpec{ns: "n", name: "a"}),
	}.reply}
	s, err := (&tool{r: f}).readPods(context.Background(), "kc")
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Pods) != 2 || s.Pods[0].Name != "n/a" || s.Pods[1].Name != "n/b" {
		t.Fatalf("the pods of the Organization acme are read, or not sorted: %+v", s.Pods)
	}
	calls := []string{"kubectl --kubeconfig kc get namespaces -o json -A -l openova.io/organization", "kubectl --kubeconfig kc get pods -o json -A"}
	if !reflect.DeepEqual(f.log, calls) {
		t.Fatalf("calls %q, want %q", f.log, calls)
	}
	for _, r := range []region{{fail: map[string]error{"namespaces": errors.New("x")}}, {orgs: "{"}, {orgs: `{"items":[]}`, pods: "["}} {
		if _, err := (&tool{r: &fake{reply: r.reply}}).readPods(context.Background(), "kc"); err == nil {
			t.Errorf("%+v: no error", r)
		}
	}
}

func TestJudge(t *testing.T) {
	api := podSpec{ns: "n", name: "api", uid: "u1", node: "w", kind: "StatefulSet", owner: "api", since: stamp(t0)}
	web := podSpec{ns: "n", name: "web", uid: "u2", node: "x", kind: "StatefulSet", owner: "web"}
	ds := podSpec{ns: "n", name: "ds", uid: "u3", node: "w", kind: "DaemonSet", owner: "ds", since: stamp(t0)}
	for _, tc := range []struct {
		name          string
		before, after snapshot
		pass          bool
		lines         []string
	}{
		{"clean", snap(api, web, ds), snap(api, web, ds), true, nil},
		{"a crash after", snap(api, web), snap(api, set(web, func(p *podSpec) { p.crash = true })), false,
			[]string{"FAIL n/StatefulSet/web/main: 1 bad pods after the restart, 0 before: n/web on x, 0 restarts, CrashLoopBackOff"}},
		{"a crash known before", snap(api, set(web, func(p *podSpec) { p.crash = true })), snap(api, set(web, func(p *podSpec) { p.crash = true })), true,
			[]string{"known n/StatefulSet/web/main: 1 bad pods, 1 before the restart: n/web on x, 0 restarts, CrashLoopBackOff"}},
		{"the node restart is not counted", snap(set(api, func(p *podSpec) { p.restarts = 3 })), snap(set(api, func(p *podSpec) { p.restarts = 4 })), true, nil},
		{"a recreated pod has no prior restarts", snap(set(api, func(p *podSpec) { p.restarts = 3 })),
			snap(set(api, func(p *podSpec) { p.restarts, p.uid = 4, "u9" })), false,
			[]string{"FAIL n/StatefulSet/api/main: 1 bad pods after the restart, 0 before: n/api on w, 4 restarts"}},
		{"another node has no allowance", snap(set(web, func(p *podSpec) { p.restarts = 3 })), snap(set(web, func(p *podSpec) { p.restarts = 4 })), false,
			[]string{"FAIL n/StatefulSet/web/main: 1 bad pods after the restart, 0 before: n/web on x, 4 restarts"}},
		{"the line shows the judged count", snap(set(api, func(p *podSpec) { p.restarts = 4 })), snap(set(api, func(p *podSpec) { p.restarts = 5 })), true,
			[]string{"known n/StatefulSet/api/main: 1 bad pods, 1 before the restart: n/api on w, 4 restarts (one more was the node restart)"}},
		{"a container that did not restart gets no allowance", snap(set(api, func(p *podSpec) { p.restarts = 2 })),
			snap(set(api, func(p *podSpec) { p.restarts, p.crash = 2, true })), false,
			[]string{"FAIL n/StatefulSet/api/main: 1 bad pods after the restart, 0 before: n/api on w, 2 restarts, CrashLoopBackOff"}},
		{"an owner with fewer ready pods fails by name", snap(api, web), snap(api, set(web, func(p *podSpec) { p.notReady = true })), false,
			[]string{"FAIL n/StatefulSet/web runs 0 of 1 ready pods after the restart"}},
		{"the stale-ready DaemonSet pod is not back", snap(ds), snap(set(ds, func(p *podSpec) { p.since = stamp(t0.Add(-time.Minute)) })), false,
			[]string{"FAIL n/DaemonSet/ds runs 0 of 1 ready pods after the restart"}},
	} {
		// No pod was read at back: every restart is one since then.
		lines, pass := judge(tc.before, snapshot{}, tc.after, "w", t0)
		if pass != tc.pass || !reflect.DeepEqual(lines, tc.lines) {
			t.Errorf("%s: pass %v, want %v\n got %q\nwant %q", tc.name, pass, tc.pass, lines, tc.lines)
		}
	}
}

// TestJudgeStillRestarting holds both directions of the rule: restarts that had
// ended when the region was back are no fault of it, and a container that the
// restart broke is one.
func TestJudgeStillRestarting(t *testing.T) {
	web := podSpec{ns: "n", name: "web", uid: "u1", node: "w", kind: "StatefulSet", owner: "web", since: stamp(t0)}
	moved := func(restarts int, f func(*podSpec)) podSpec {
		p := web
		p.uid, p.node, p.restarts = "u2", "x", restarts
		if f != nil {
			f(&p)
		}
		return p
	}
	const bad = "FAIL n/StatefulSet/web/main: 1 bad pods after the restart, 0 before: n/web on x, "
	const gone = "FAIL n/StatefulSet/web runs 0 of 1 ready pods after the restart"
	unready := func(p *podSpec) { p.notReady = true }
	for _, tc := range []struct {
		name        string
		back, after snapshot
		lines       []string
	}{
		{"restarted while its store was away, then ran", snap(moved(6, nil)), snap(moved(6, nil)), nil},
		{"still restarting, ready at the reading", snap(moved(6, nil)), snap(moved(7, nil)), []string{bad + "7 restarts"}},
		{"passes the bound after the region was back", snap(moved(3, nil)), snap(moved(4, nil)), []string{bad + "4 restarts"}},
		{"one restart under the bound", snap(moved(0, nil)), snap(moved(1, nil)), nil},
		{"waits in CrashLoopBackOff, its count at rest", snap(moved(6, nil)),
			snap(moved(6, func(p *podSpec) { p.crash, p.notReady = true, true })), []string{bad + "6 restarts, CrashLoopBackOff", gone}},
		{"never ready again, its count at rest", snap(moved(6, unready)), snap(moved(6, unready)), []string{gone}},
		{"never ready again without a restart", snap(moved(0, unready)), snap(moved(0, unready)), []string{gone}},
		{"made again since the region was back, above the bound", snap(moved(6, nil)),
			snap(moved(4, func(p *podSpec) { p.uid = "u3" })), []string{bad + "4 restarts"}},
	} {
		lines, pass := judge(snap(web), tc.back, tc.after, "w", t0)
		if pass != (tc.lines == nil) || !reflect.DeepEqual(lines, tc.lines) {
			t.Errorf("%s: pass %v\n got %q\nwant %q", tc.name, pass, lines, tc.lines)
		}
	}
}
