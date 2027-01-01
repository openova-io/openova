package routes

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
)

const ksPath = "/api/v1/sovereigns/alpha/test-scopes/shop/smoke/kill"

// ksNew is the run routes' fixture with one TestScope shop/smoke on the
// cluster, which carries an annotation of its own, and the kill route mounted.
func ksNew() *prFix {
	f := prNew()
	scope := prObj("TestScope", "shop", "smoke", nil, map[string]any{"profile": "network-passive", "approvers": []any{prApprover}}, nil)
	scope.SetAnnotations(map[string]string{"team": "qa"})
	f.dyn = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{testScopes: "TestScopeList", machineRuns: "MachineRunList"}, scope)
	r := chi.NewRouter()
	r.Post("/api/v1/sovereigns/{id}/test-scopes/{namespace}/{name}/kill", f.rt.Kill)
	f.h = r
	return f
}

type ksReply struct {
	KillAnswer
	Error string `json:"error"`
}

// ksKill sends a kill and returns the status, the answer and the number of
// patches sent to the cluster, each of which must go to the status alone.
func (f *prFix) ksKill(t *testing.T, tier, path string) (int, ksReply, int) {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, path, nil)
	if tier != "" {
		r = r.WithContext(context.WithValue(r.Context(), auth.ClaimsKey, &auth.Claims{Tier: tier, Email: prOwner}))
	}
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	var a ksReply
	if err := json.Unmarshal(w.Body.Bytes(), &a); err != nil {
		t.Fatalf("the answer %d is not JSON: %s", w.Code, w.Body.String())
	}
	patches := 0
	for _, act := range f.dyn.Actions() {
		if act.GetVerb() == "patch" {
			patches++
			if act.GetSubresource() != "status" {
				t.Errorf("the kill patches the scope itself, not its status: %v", act)
			}
		}
	}
	return w.Code, a, patches
}

// ksKilledAt is status.killedAt stored on the scope, read past the reactors;
// the scope's annotations must be kept and none added.
func (f *prFix) ksKilledAt(t *testing.T) string {
	t.Helper()
	o, err := f.dyn.Tracker().Get(testScopes, "shop", "smoke")
	if err != nil {
		t.Fatalf("read the scope: %v", err)
	}
	u, ok := o.(*unstructured.Unstructured)
	if !ok {
		t.Fatalf("the scope is a %T", o)
	}
	if a := u.GetAnnotations(); len(a) != 1 || a["team"] != "qa" {
		t.Errorf("the kill changed the scope's annotations: %v", a)
	}
	at, _, err := unstructured.NestedString(u.Object, "status", "killedAt")
	if err != nil {
		t.Fatalf("read status.killedAt: %v", err)
	}
	return at
}

// TestKillWritesTheTimeOfNow: a sovereign-admin's kill writes the time of the
// request to status.killedAt of the scope, recorded in the audit stream first,
// and a second kill writes its own time.
func TestKillWritesTheTimeOfNow(t *testing.T) {
	f := ksNew()
	status, got, patches := f.ksKill(t, "admin", ksPath)
	if status != 200 || got.Error != "" || patches != 1 || got.Namespace != "shop" || got.Name != "smoke" || got.RequestedAt != "2026-12-16T10:00:00Z" || got.RearmAfter != "" {
		t.Fatalf("kill = %d %+v with %d patches, want 200 shop/smoke at 2026-12-16T10:00:00Z with 1 patch and no re-arm", status, got, patches)
	}
	if at := f.ksKilledAt(t); at != got.RequestedAt {
		t.Errorf("status.killedAt = %q, want %q", at, got.RequestedAt)
	}
	prOperation(t, f.pub.events, "kill testscopes shop/smoke", prOwner, "ok")
	// The second clock reads in Muscat time: the time written is still UTC.
	later := prNow.Add(90*time.Minute + 500*time.Millisecond).In(time.FixedZone("UTC+4", 4*60*60))
	f.rt.Now = func() time.Time { return later }
	if status, got, patches = f.ksKill(t, "owner", ksPath); status != 200 || patches != 2 || got.RequestedAt != "2026-12-16T11:30:00Z" {
		t.Errorf("second kill = %d %+v with %d patches, want 200 at 2026-12-16T11:30:00Z", status, got, patches)
	}
	if at := f.ksKilledAt(t); at != "2026-12-16T11:30:00Z" {
		t.Errorf("status.killedAt after the second kill = %q", at)
	}
	prOperation(t, f.pub.events[2:], "kill testscopes shop/smoke", prOwner, "ok")
}

// TestKillKeepsALaterTime: a time recorded in status.killedAt that is later than
// now is kept, and it decides which spec.rearmAfter the answer names; an earlier
// or an unreadable one gives way to the time of now.
func TestKillKeepsALaterTime(t *testing.T) {
	const now, rearm = "2026-12-16T10:00:00Z", "2026-12-16T11:00:00Z"
	for _, c := range []struct{ recorded, want, rearm string }{
		{"2026-12-16T12:00:00Z", "2026-12-16T12:00:00Z", ""},
		{"2026-12-16T09:00:00Z", now, rearm},
		{"yesterday", now, rearm},
	} {
		f := ksNew()
		o, err := f.dyn.Tracker().Get(testScopes, "shop", "smoke")
		if err != nil {
			t.Fatalf("read the scope: %v", err)
		}
		u := o.(*unstructured.Unstructured)
		if err := errors.Join(
			unstructured.SetNestedField(u.Object, c.recorded, "status", "killedAt"),
			unstructured.SetNestedField(u.Object, rearm, "spec", "rearmAfter"),
			f.dyn.Tracker().Update(testScopes, u, "shop")); err != nil {
			t.Fatalf("record a kill at %s: %v", c.recorded, err)
		}
		status, got, patches := f.ksKill(t, "owner", ksPath)
		if status != 200 || patches != 1 || got.RequestedAt != c.want || got.RearmAfter != c.rearm {
			t.Errorf("kill of a scope killed at %s = %d %+v with %d patches, want 200 at %s, re-arm %q", c.recorded, status, got, patches, c.want, c.rearm)
		}
		if at := f.ksKilledAt(t); at != c.want {
			t.Errorf("status.killedAt after a kill at %s = %q, want %q", c.recorded, at, c.want)
		}
		prOperation(t, f.pub.events, "kill testscopes shop/smoke", prOwner, "ok")
	}
}

// TestKillNamesTheRearmThatEndsIt: a spec.rearmAfter later than the kill is
// named in the answer, the kill holding only until then; one not later is not.
func TestKillNamesTheRearmThatEndsIt(t *testing.T) {
	f := ksNew()
	o, err := f.dyn.Tracker().Get(testScopes, "shop", "smoke")
	if err != nil {
		t.Fatalf("read the scope: %v", err)
	}
	u := o.(*unstructured.Unstructured)
	if err := unstructured.SetNestedField(u.Object, "2026-12-16T12:00:00Z", "spec", "rearmAfter"); err != nil {
		t.Fatal(err)
	}
	if err := f.dyn.Tracker().Update(testScopes, u, "shop"); err != nil {
		t.Fatalf("re-arm the scope: %v", err)
	}
	if status, got, _ := f.ksKill(t, "owner", ksPath); status != 200 || got.RequestedAt != "2026-12-16T10:00:00Z" || got.RearmAfter != "2026-12-16T12:00:00Z" {
		t.Errorf("kill before the re-arm = %d %+v, want 200 at 10:00 naming the re-arm at 12:00", status, got)
	}
	for _, at := range []time.Time{prNow.Add(2 * time.Hour), prNow.Add(3 * time.Hour)} {
		f.rt.Now = func() time.Time { return at }
		if status, got, _ := f.ksKill(t, "owner", ksPath); status != 200 || got.RearmAfter != "" {
			t.Errorf("kill at %s, not before the re-arm = %d %+v, want 200 naming no re-arm", at, status, got)
		}
	}
}

// TestKillRefusals: who may kill, a scope that is not there, a scope the
// cluster cannot read (never answered as a missing one), the audit stream
// down, and each refusal of the cluster answered with its own words.
func TestKillRefusals(t *testing.T) {
	gr := testScopes.GroupResource()
	fail := func(verb string, err error) func(*prFix) {
		return func(f *prFix) {
			f.dyn.PrependReactor(verb, "testscopes", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, err })
		}
	}
	// held puts a scope of that namespace and name on the fake cluster, which
	// takes any name: only the route's own check of the name refuses it.
	held := func(ns, name string) func(*prFix) {
		return func(f *prFix) {
			if err := f.dyn.Tracker().Add(prObj("TestScope", ns, name, nil, map[string]any{"profile": "network-passive"}, nil)); err != nil {
				t.Fatalf("add the scope %s/%s: %v", ns, name, err)
			}
		}
	}
	for _, c := range []struct {
		name, tier, path string
		edit             func(*prFix)
		status           int
		code             string
		patches, events  int
	}{
		{"no session", "", ksPath, nil, 401, "unauthorized", 0, 0},
		{"a member", "member", ksPath, nil, 403, "forbidden", 0, 0},
		{"a namespace that cannot be", "owner", "/api/v1/sovereigns/alpha/test-scopes/Shop/smoke/kill", held("Shop", "smoke"), 404, "scope-not-found", 0, 0},
		{"a name that cannot be", "owner", "/api/v1/sovereigns/alpha/test-scopes/shop/Smoke/kill", held("shop", "Smoke"), 404, "scope-not-found", 0, 0},
		{"no such scope", "owner", "/api/v1/sovereigns/alpha/test-scopes/shop/other/kill", nil, 404, "scope-not-found", 0, 0},
		{"a cluster not registered", "owner", "/api/v1/sovereigns/beta/test-scopes/shop/smoke/kill", nil, 404, "cluster-not-found", 0, 0},
		{"a read that fails", "owner", ksPath, fail("get", errors.New("connection reset")), 502, "cluster-failed", 0, 0},
		{"a read forbidden", "owner", ksPath, fail("get", apierrors.NewForbidden(gr, "smoke", errors.New("no verb"))), 403, "cluster-forbidden", 0, 0},
		{"no audit stream", "owner", ksPath, func(f *prFix) { f.pub.err = errors.New("no responders") }, 503, "audit-unavailable", 0, 1},
		{"a patch in conflict", "owner", ksPath, fail("patch", apierrors.NewConflict(gr, "smoke", errors.New("changed"))), 409, "conflict", 1, 2},
		{"a patch invalid", "owner", ksPath, fail("patch", apierrors.NewInvalid(schema.GroupKind{Group: gr.Group, Kind: "TestScope"}, "smoke", nil)), 422, "scope-invalid", 1, 2},
		{"a scope gone before the patch", "owner", ksPath, fail("patch", apierrors.NewNotFound(gr, "smoke")), 404, "scope-not-found", 1, 2},
		{"a patch that fails", "owner", ksPath, fail("patch", errors.New("connection reset")), 502, "cluster-failed", 1, 2},
	} {
		f := ksNew()
		if c.edit != nil {
			c.edit(f)
		}
		status, got, patches := f.ksKill(t, c.tier, c.path)
		if status != c.status || got.Error != c.code || patches != c.patches || len(f.pub.events) != c.events {
			t.Errorf("%s: got %d %q with %d patches and %d audit events, want %d %q with %d and %d", c.name, status, got.Error, patches, len(f.pub.events), c.status, c.code, c.patches, c.events)
		}
		if c.events == 2 && f.pub.events[1].Result != "error" {
			t.Errorf("%s: the audit result does not record the error: %+v", c.name, f.pub.events)
		}
		if c.patches == 0 && c.status != 200 {
			if at := f.ksKilledAt(t); at != "" {
				t.Errorf("%s: the scope was killed at %s", c.name, at)
			}
		}
	}
}
