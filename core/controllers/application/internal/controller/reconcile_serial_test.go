package controller

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
	ctrl "sigs.k8s.io/controller-runtime"
	crcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

func appKey(ns, name string) ctrl.Request {
	return ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}}
}

// clusterState is every object of every kind the fake cluster holds, as JSON.
func clusterState(t *testing.T, r *Reconciler) string {
	t.Helper()
	var gvrs []schema.GroupVersionResource
	for gvr := range listKindMap() {
		gvrs = append(gvrs, gvr)
	}
	sort.Slice(gvrs, func(i, j int) bool { return gvrs[i].String() < gvrs[j].String() })
	var b strings.Builder
	for _, gvr := range gvrs {
		list, err := r.Dynamic.Resource(gvr).Namespace("").List(context.Background(), metav1.ListOptions{})
		if err != nil {
			t.Fatalf("list %s: %v", gvr, err)
		}
		for _, o := range list.Items {
			data, err := json.Marshal(o.Object)
			if err != nil {
				t.Fatal(err)
			}
			b.WriteString(gvr.String() + " " + string(data) + "\n")
		}
	}
	return b.String()
}

// TestRunner_SecondPassOfAnUnchangedObjectWritesNothing: for every fixture of
// the output golden, once its passes are done, one more pass through the run
// loop makes no create, update or patch, changes no object and commits
// nothing to Git — there is no write for a watch to see, so no write loop.
func TestRunner_SecondPassOfAnUnchangedObjectWritesNothing(t *testing.T) {
	for _, w := range goldenWorlds() {
		t.Run(w.name, func(t *testing.T) {
			fg := newFakeGitea()
			fg.orgsExist["acme"] = true
			r := newReconciler(t, fg, w.objs...)
			r.Cfg.PeerObserverURLTemplate = peerObserverStub(t).URL + "/{region}"
			run := &Runner{R: r}
			for _, step := range w.steps {
				if step != nil {
					step(t, r, fg)
					continue
				}
				if _, err := run.Reconcile(context.Background(), appKey(w.app[0], w.app[1])); err != nil {
					t.Fatalf("pass: %v", err)
				}
			}
			// The settled object is read once more (an unrelated HelmRelease
			// status change, a resync).
			dyn := r.Dynamic.(*dynamicfake.FakeDynamicClient)
			before := clusterState(t, r)
			fg.mu.Lock()
			commits := len(fg.commits)
			fg.mu.Unlock()
			dyn.ClearActions()
			time.Sleep(1100 * time.Millisecond) // the next pass is a later second: lastReconciledAt would move
			if _, err := run.Reconcile(context.Background(), appKey(w.app[0], w.app[1])); err != nil {
				t.Fatalf("second pass: %v", err)
			}
			for _, a := range dyn.Actions() {
				switch a.GetVerb() {
				case "create", "update", "patch":
					t.Errorf("second pass wrote: %s %s/%s", a.GetVerb(), a.GetResource().Resource, a.GetSubresource())
				}
			}
			if after := clusterState(t, r); after != before {
				t.Errorf("second pass changed the cluster:\n--- before\n%s\n--- after\n%s", before, after)
			}
			fg.mu.Lock()
			if len(fg.commits) != commits {
				t.Errorf("second pass committed %d change(s) to Git", len(fg.commits)-commits)
			}
			fg.mu.Unlock()
		})
	}
}

// TestNextPass_EveryCombination: when the run loop reads an Application again
// without an event, for every phase and every state of its regions' Serving
// conditions.
func TestNextPass_EveryCombination(t *testing.T) {
	back := ctrl.Result{Requeue: true}
	recheck := ctrl.Result{RequeueAfter: UnsettledRecheck}
	none := ctrl.Result{}
	regions := map[string][]interface{}{
		"no regions":             nil,
		"every region serving":   {servingRow("a", "True", ReasonServing), servingRow("b", "True", ReasonServing)},
		"a region not serving":   {servingRow("a", "True", ReasonServing), servingRow("b", "Unknown", ReasonServingNotObservable)},
		"a region failing":       {servingRow("a", "True", ReasonServing), servingRow("b", "False", ReasonEndpointNotServing)},
		"no probe declared":      {servingRow("a", "Unknown", ReasonNoFunctionalProbe), servingRow("b", "Unknown", ReasonNoFunctionalProbe)},
		"region row, no Serving": {map[string]interface{}{"name": "a", "ready": int64(1)}},
	}
	want := map[string]map[string]ctrl.Result{
		"":                {"no regions": none, "every region serving": none, "a region not serving": none, "a region failing": none, "no probe declared": none, "region row, no Serving": none},
		PhasePending:      {"no regions": recheck, "every region serving": recheck, "a region not serving": recheck, "a region failing": recheck, "no probe declared": recheck, "region row, no Serving": recheck},
		PhaseProvisioning: {"no regions": recheck, "every region serving": recheck, "a region not serving": recheck, "a region failing": recheck, "no probe declared": recheck, "region row, no Serving": recheck},
		PhaseReady:        {"no regions": none, "every region serving": none, "a region not serving": recheck, "a region failing": recheck, "no probe declared": none, "region row, no Serving": none},
		PhaseDegraded:     {"no regions": back, "every region serving": back, "a region not serving": back, "a region failing": back, "no probe declared": back, "region row, no Serving": back},
		PhaseFailed:       {"no regions": none, "every region serving": none, "a region not serving": none, "a region failing": none, "no probe declared": none, "region row, no Serving": none},
		PhaseUninstalling: {"no regions": none, "every region serving": none, "a region not serving": none, "a region failing": none, "no probe declared": none, "region row, no Serving": none},
	}
	cells := 0
	for phase, row := range want {
		if len(row) != len(regions) {
			t.Fatalf("phase %q: %d cells, want one per region state (%d)", phase, len(row), len(regions))
		}
		for state, rows := range regions {
			app := &unstructured.Unstructured{Object: map[string]interface{}{}}
			status := map[string]interface{}{}
			if phase != "" {
				status["phase"] = phase
			}
			if rows != nil {
				status["regions"] = rows
			}
			app.Object["status"] = status
			if got := nextPass(app); got != row[state] {
				t.Errorf("phase %q, %s: next pass %+v, want %+v", phase, state, got, row[state])
			}
			cells++
		}
	}
	if cells != 7*6 {
		t.Fatalf("%d cells, want 42", cells)
	}
}

func servingRow(name, status, reason string) map[string]interface{} {
	return map[string]interface{}{"name": name, "conditions": []interface{}{map[string]interface{}{
		"type": ConditionServing, "status": status, "reason": reason, "message": "m",
	}}}
}

// stateOutcome is what one row of the states table observes.
type stateOutcome struct {
	result ctrl.Result
	err    string // "" or a part of the error
	writes int    // create, update and patch calls of the pass
	ready  string // the Ready condition's message after the pass, "" when no Application
	// notReady is the readiness probe's answer, "" for ready.
	notReady string
}

func countWrites(dyn *dynamicfake.FakeDynamicClient) int {
	n := 0
	for _, a := range dyn.Actions() {
		switch a.GetVerb() {
		case "create", "update", "patch":
			n++
		}
	}
	return n
}

func singleRegionWorld(t *testing.T, extra ...*unstructured.Unstructured) (*Reconciler, *dynamicfake.FakeDynamicClient) {
	t.Helper()
	objs := append([]*unstructured.Unstructured{
		makeEnv("acme-prod", "acme", "prod"), makeOrg("acme"),
		makeBlueprint("bp-wp", "1.0.0", nil, []string{"single-region"}),
		makeApp("acme", "site", "acme-prod", "bp-wp", "1.0.0", "single-region", []string{testRegionA}, nil),
	}, extra...)
	fg := newFakeGitea()
	fg.orgsExist["acme"] = true
	r := newReconciler(t, fg, objs...)
	return r, r.Dynamic.(*dynamicfake.FakeDynamicClient)
}

func runStatePass(t *testing.T, r *Reconciler, dyn *dynamicfake.FakeDynamicClient, ns, name string) stateOutcome {
	t.Helper()
	dyn.ClearActions()
	res, err := (&Runner{R: r}).Reconcile(context.Background(), appKey(ns, name))
	out := stateOutcome{result: res, writes: countWrites(dyn)}
	if err != nil {
		out.err = err.Error()
	}
	if app, gerr := r.Dynamic.Resource(ApplicationGVR).Namespace(ns).Get(context.Background(), name, metav1.GetOptions{}); gerr == nil {
		_, _, out.ready = readReadyCondition(app)
	}
	return out
}

// TestRunLoop_States: the states of the run loop, one row each.
func TestRunLoop_States(t *testing.T) {
	serverError := apierrors.NewInternalError(errors.New("etcdserver: request timed out"))
	rows := []struct {
		name string
		run  func(t *testing.T) stateOutcome
		want stateOutcome
		// wantReadyPart is a part of the Ready message; "" means no check.
		wantReadyPart string
	}{
		{
			// The API answers an error to the read of the Application: the
			// error goes back to the library, which logs it as "Reconciler
			// error" and requeues with back-off; nothing is written.
			name: "the API answers an error to the read",
			run: func(t *testing.T) stateOutcome {
				r, dyn := singleRegionWorld(t)
				dyn.PrependReactor("get", "applications", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, serverError
				})
				return runStatePass(t, r, dyn, "acme", "site")
			},
			want: stateOutcome{err: "etcdserver: request timed out"},
		},
		{
			// The API answers an error inside the pass: the error is written
			// in the Ready condition (Degraded) and the library's back-off
			// reads the Application again.
			name: "the API answers an error inside the pass",
			run: func(t *testing.T) stateOutcome {
				r, dyn := singleRegionWorld(t)
				dyn.PrependReactor("get", "environments", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, serverError
				})
				return runStatePass(t, r, dyn, "acme", "site")
			},
			want:          stateOutcome{result: ctrl.Result{Requeue: true}, writes: 3},
			wantReadyPart: "fetch Environment: Internal error occurred: etcdserver: request timed out",
		},
		{
			// The key of an Application that is gone: nothing is read, written
			// or requeued.
			name: "the Application is gone before the pass",
			run: func(t *testing.T) stateOutcome {
				r, dyn := singleRegionWorld(t)
				if err := r.Dynamic.Resource(ApplicationGVR).Namespace("acme").Delete(context.Background(), "site", metav1.DeleteOptions{}); err != nil {
					t.Fatal(err)
				}
				return runStatePass(t, r, dyn, "acme", "site")
			},
			want: stateOutcome{},
		},
		{
			// The Application is deleted while the pass runs (after the pass
			// read it): the status write finds it gone and writes nothing,
			// and the pass ends without a requeue.
			name: "the Application is deleted during the pass",
			run: func(t *testing.T) stateOutcome {
				r, dyn := singleRegionWorld(t)
				once := false
				dyn.PrependReactor("get", "blueprints", func(k8stesting.Action) (bool, runtime.Object, error) {
					if !once {
						once = true
						if err := dyn.Tracker().Delete(ApplicationGVR, "acme", "site"); err != nil {
							t.Fatal(err)
						}
					}
					return false, nil, nil
				})
				return runStatePass(t, r, dyn, "acme", "site")
			},
			// The finalizer was added before the delete; no status write.
			want: stateOutcome{writes: 2},
		},
		{
			name: "a pass that waits on what no object announces",
			run: func(t *testing.T) stateOutcome {
				r, dyn := singleRegionWorld(t)
				return runStatePass(t, r, dyn, "acme", "site")
			},
			want:          stateOutcome{result: ctrl.Result{RequeueAfter: UnsettledRecheck}, writes: 3},
			wantReadyPart: "waiting for the downstream HelmRelease(s) to report Ready",
		},
		// The two states the library owns, through the library. A replica
		// that is not the leader answers ready: it stands by, and a rolling
		// update must be able to replace it. The leader answers not ready
		// until its informer caches have synced, and its controller starts no
		// worker before the sync (pkg/internal/controller, Controller.Start).
		{name: "not the leader, caches not synced", run: readinessRow(false, false), want: stateOutcome{}},
		{name: "not the leader, caches synced", run: readinessRow(false, true), want: stateOutcome{}},
		{name: "the leader, caches not synced", run: readinessRow(true, false), want: stateOutcome{notReady: "informer caches have not synced"}},
		{name: "the leader, caches synced", run: readinessRow(true, true), want: stateOutcome{}},
		{
			// A pass that panics is recovered by the controller (RecoverPanic
			// is left at its default, true): the panic becomes the error
			// "panic: <value> [recovered]", which the work loop logs as
			// "Reconciler error" and requeues with back-off; the stack is
			// logged by the panic handlers of k8s.io/apimachinery/pkg/util/runtime
			// and controller_runtime_reconcile_panics_total rises.
			name: "a pass panics",
			run: func(t *testing.T) stateOutcome {
				r, dyn := singleRegionWorld(t)
				dyn.PrependReactor("get", "environments", func(k8stesting.Action) (bool, runtime.Object, error) {
					panic("a defect in a pass")
				})
				mgr, err := ctrl.NewManager(&rest.Config{Host: "http://127.0.0.1:1"}, ctrl.Options{
					Metrics:                metricsserver.Options{BindAddress: "0"},
					HealthProbeBindAddress: "0",
				})
				if err != nil {
					t.Fatalf("manager: %v", err)
				}
				skip := true
				c, err := crcontroller.NewUnmanaged("application", mgr, crcontroller.Options{Reconciler: &Runner{R: r}, SkipNameValidation: &skip})
				if err != nil {
					t.Fatalf("controller: %v", err)
				}
				dyn.ClearActions()
				res, err := c.Reconcile(context.Background(), appKey("acme", "site"))
				out := stateOutcome{result: res, writes: countWrites(dyn)}
				if err != nil {
					out.err = err.Error()
				}
				return out
			},
			// The placement rewrite and the finalizer were written before the
			// panic.
			want: stateOutcome{err: "panic: a defect in a pass [recovered]", writes: 2},
		},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			got := row.run(t)
			if row.want.err == "" && got.err != "" || row.want.err != "" && !strings.Contains(got.err, row.want.err) {
				t.Errorf("error = %q, want %q", got.err, row.want.err)
			}
			if got.result != row.want.result {
				t.Errorf("result = %+v, want %+v", got.result, row.want.result)
			}
			if got.writes != row.want.writes {
				t.Errorf("writes = %d, want %d", got.writes, row.want.writes)
			}
			if row.want.notReady == "" && got.notReady != "" || row.want.notReady != "" && !strings.Contains(got.notReady, row.want.notReady) {
				t.Errorf("readiness = %q, want %q", got.notReady, row.want.notReady)
			}
			if row.wantReadyPart != "" && !strings.Contains(got.ready, row.wantReadyPart) {
				t.Errorf("Ready message = %q, want it to hold %q", got.ready, row.wantReadyPart)
			}
		})
	}
}

// readinessRow answers the readiness probe of a replica that is or is not
// the leader, with its caches synced or not.
func readinessRow(leader, synced bool) func(t *testing.T) stateOutcome {
	return func(t *testing.T) stateOutcome {
		elected := make(chan struct{})
		if leader {
			close(elected)
		}
		err := ReadyCheck(elected, func(context.Context) bool { return synced })(httptest.NewRequest(http.MethodGet, "/readyz", nil))
		if err != nil {
			return stateOutcome{notReady: err.Error()}
		}
		return stateOutcome{}
	}
}

// TestStatusUnchangedButTime: a status write is skipped only when the stored
// status equals the computed one in everything but lastReconciledAt.
func TestStatusUnchangedButTime(t *testing.T) {
	stored := func(extra map[string]interface{}) map[string]interface{} {
		m := map[string]interface{}{"phase": "Ready", "observedGeneration": float64(2), "regions": []interface{}{map[string]interface{}{"name": "a", "ready": float64(1)}}}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	next := func(extra map[string]interface{}) map[string]interface{} {
		m := map[string]interface{}{"phase": "Ready", "observedGeneration": int64(2), "regions": []interface{}{map[string]interface{}{"name": "a", "ready": int64(1)}}}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	cases := []struct {
		name  string
		prior interface{}
		next  map[string]interface{}
		skip  bool
	}{
		{"only the time of the pass moved", stored(map[string]interface{}{"lastReconciledAt": "t1"}), next(map[string]interface{}{"lastReconciledAt": "t2"}), true},
		{"nothing moved", stored(nil), next(nil), true},
		{"the phase moved", stored(map[string]interface{}{"lastReconciledAt": "t1"}), next(map[string]interface{}{"phase": "Degraded", "lastReconciledAt": "t2"}), false},
		{"a region's readiness moved", stored(map[string]interface{}{"lastReconciledAt": "t1"}), next(map[string]interface{}{"regions": []interface{}{map[string]interface{}{"name": "a", "ready": int64(0)}}, "lastReconciledAt": "t2"}), false},
		{"the time is set for the first time", stored(nil), next(map[string]interface{}{"lastReconciledAt": "t2"}), false},
		{"no stored status", nil, next(nil), false},
	}
	for _, c := range cases {
		if got := statusUnchangedButTime(c.prior, c.next); got != c.skip {
			t.Errorf("%s: skip = %v, want %v", c.name, got, c.skip)
		}
	}
}
