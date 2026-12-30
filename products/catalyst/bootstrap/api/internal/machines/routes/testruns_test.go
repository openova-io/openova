package routes

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
)

const (
	trAgentEmail = "probe@a.agents.invalid"
	trRequest    = "/api/v1/org/machine-test-runs"
	trRuns       = "/api/v1/sovereigns/alpha/test-runs/"
	trSmoke      = `{"scope":"shop/smoke","reason":"  smoke test  "}`
)

// trAgent is the token of an agent of the Organization a, as the agent
// token verifier stamps it.
func trAgent() *auth.Claims {
	return &auth.Claims{Email: trAgentEmail, Typ: "agent", Agent: "probe", Tier: "developer", Org: "a"}
}

func trAdmin(email string) *auth.Claims { return &auth.Claims{Tier: "admin", Email: email} }

func trScope(ns, name string, edit func(spec, status map[string]any)) *unstructured.Unstructured {
	spec := map[string]any{
		"enabled":         true,
		"profiles":        []any{"web-passive"},
		"machineSelector": map[string]any{"matchLabels": map[string]any{"test": "yes"}},
		"windowRef":       map[string]any{"name": "always"},
		"expiresAt":       "2026-12-31T00:00:00Z",
		"approvers":       []any{prApprover},
	}
	status := map[string]any{}
	if edit != nil {
		edit(spec, status)
	}
	return prObj("TestScope", ns, name, nil, spec, status)
}

func trRun(name, scope string, edit func(spec, status map[string]any)) *unstructured.Unstructured {
	spec := map[string]any{"kind": v1alpha1.RunKindTest, "policyRef": map[string]any{"kind": "TestScope", "name": scope}, "requestedBy": trAgentEmail}
	status := map[string]any{}
	if edit != nil {
		edit(spec, status)
	}
	return prObj("MachineRun", "shop", name, nil, spec, status)
}

func trNamespace(name string, labels map[string]any) *unstructured.Unstructured {
	u := prObj("Namespace", "", name, labels, nil, nil)
	u.SetAPIVersion("v1")
	return u
}

// trNew is the fixture of the test run routes: the patch fixture's clock,
// cache and audit stream, the namespaces of the Organizations a (shop) and
// b (rival), and on the cluster the TestScopes and the runs of each state.
func trNew() *prFix {
	f := prNew()
	full := []any{}
	for i := range maxApprovals {
		full = append(full, map[string]any{"by": fmt.Sprintf("a%d@example.test", i), "at": "2026-12-16T09:00:00Z"})
	}
	objects := []runtime.Object{
		trScope("shop", "smoke", nil),
		trScope("shop", "off", func(sp, _ map[string]any) { sp["enabled"] = false }),
		trScope("shop", "killed", func(_, st map[string]any) { st["killedAt"] = "2026-12-16T09:00:00Z" }),
		// old expires at the clock's own second: a scope is spent at its expiry.
		trScope("shop", "old", func(sp, _ map[string]any) { sp["expiresAt"] = "2026-12-16T10:00:00Z" }),
		trScope("shop", "bad", func(sp, _ map[string]any) { sp["profiles"] = []any{"loud"} }),
		trScope("shop", "garbled", func(sp, _ map[string]any) { sp["profiles"] = "x" }),
		trScope("rival", "smoke", nil),
		trScope("spare", "smoke", nil),
		trScope("plain", "smoke", nil),
		trRun("t-wait", "smoke", nil),
		trRun("t-given", "smoke", func(sp, _ map[string]any) {
			sp["approvals"] = []any{map[string]any{"by": prApprover, "at": "2026-12-16T09:00:00Z"}}
		}),
		trRun("t-full", "smoke", func(sp, _ map[string]any) { sp["approvals"] = full }),
		trRun("t-started", "smoke", func(_, st map[string]any) { st["startedAt"] = "2026-12-16T09:00:00Z" }),
		trRun("t-done", "smoke", func(_, st map[string]any) { st["phase"] = v1alpha1.RunSucceeded }),
		trRun("t-killed", "smoke", func(_, st map[string]any) { st["phase"] = v1alpha1.RunKilled }),
		trRun("t-cancelled", "smoke", func(sp, _ map[string]any) { sp["cancelRequested"] = true }),
		trRun("t-self", "smoke", func(sp, _ map[string]any) { sp["requestedBy"] = " " + strings.ToUpper(prApprover) }),
		trRun("t-off", "off", nil),
		trRun("t-killscope", "killed", nil),
		trRun("t-old", "old", nil),
		trRun("t-bad", "bad", nil),
		trRun("t-garbled", "garbled", nil),
		trRun("t-gone", "gone", nil),
		prRun("r-wait", "weekly", nil),
	}
	f.dyn = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{testScopes: "TestScopeList", machineRuns: "MachineRunList"}, objects...)
	f.cache[kindNamespace] = []*unstructured.Unstructured{
		trNamespace("shop", map[string]any{"catalyst.openova.io/organization": "a"}),
		trNamespace("rival", map[string]any{"openova.io/organization": " B "}),
		// spare is the Organization b's by its first label; the second is not read.
		trNamespace("spare", map[string]any{"catalyst.openova.io/organization": "b", "openova.io/organization": "a"}),
		trNamespace("plain", nil),
	}
	r := chi.NewRouter()
	r.Post("/api/v1/org/machine-test-runs", f.rt.RequestTest)
	r.Post("/api/v1/sovereigns/{id}/test-runs/{namespace}/{name}/approvals", f.rt.ApproveTest)
	r.Post("/api/v1/sovereigns/{id}/test-runs/{namespace}/{name}/cancellation", f.rt.CancelTest)
	r.Post("/api/v1/sovereigns/{id}/machine-runs/{namespace}/{name}/approvals", f.rt.Approve)
	r.Post("/api/v1/sovereigns/{id}/machine-runs/{namespace}/{name}/cancellation", f.rt.Cancel)
	r.Post("/api/v1/sovereigns/{id}/test-scopes/{namespace}/{name}/kill", f.rt.Kill)
	f.h = r
	return f
}

type trReply struct {
	TestRunAnswer
	Error  string `json:"error"`
	Detail string `json:"detail"`
}

// send posts body to path under the claims (none when nil) and returns the
// status and the raw answer.
func (f *prFix) send(t *testing.T, claims *auth.Claims, path, body string) (int, []byte) {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if claims != nil {
		r = r.WithContext(context.WithValue(r.Context(), auth.ClaimsKey, claims))
	}
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	return w.Code, w.Body.Bytes()
}

func (f *prFix) trDo(t *testing.T, claims *auth.Claims, path, body string) (int, trReply) {
	t.Helper()
	code, raw := f.send(t, claims, path, body)
	var a trReply
	if err := json.Unmarshal(raw, &a); err != nil {
		t.Fatalf("the answer %d is not JSON: %s", code, raw)
	}
	return code, a
}

// changes counts every create, update and patch sent to the cluster.
func (f *prFix) changes() int {
	n := 0
	for _, a := range f.dyn.Actions() {
		if v := a.GetVerb(); v == "create" || v == "update" || v == "patch" {
			n++
		}
	}
	return n
}

func trCheck(t *testing.T, name string, gotStatus int, got trReply, wantStatus int, wantCode string, gotChanges, wantChanges int) {
	t.Helper()
	if gotStatus != wantStatus || got.Error != wantCode || gotChanges != wantChanges {
		t.Errorf("%s: got %d %q (%s) with %d changes, want %d %q with %d changes", name, gotStatus, got.Error, got.Detail, gotChanges, wantStatus, wantCode, wantChanges)
	}
}

var trRunName = regexp.MustCompile(`^test-[0-9a-f]{16}$`)

// TestRequestTestRun: an agent of the Organization a asks for a test of its
// scope shop/smoke; the run refers to the scope, holds nothing else the
// request could set, and waits for an approval.
func TestRequestTestRun(t *testing.T) {
	f := trNew()
	code, got := f.trDo(t, trAgent(), trRequest, trSmoke)
	trCheck(t, "request", code, got, http.StatusCreated, "", f.changes(), 1)
	if !trRunName.MatchString(got.Name) || got.Namespace != "shop" || got.Scope != "shop/smoke" || got.Phase != "" ||
		!slices.Equal(got.Approvers, []string{prApprover}) || got.Approved == nil || *got.Approved || got.CancelRequested {
		t.Fatalf("answer %+v", got)
	}
	run := f.stored(t, got.Name)
	if run.Spec.Kind != v1alpha1.RunKindTest || run.Spec.PolicyRef != (v1alpha1.PolicyRef{Kind: "TestScope", Name: "smoke"}) ||
		run.Spec.RequestedBy != trAgentEmail || run.Spec.Reason != "smoke test" || run.Spec.Ring != "" || len(run.Spec.Targets) != 0 ||
		len(run.Spec.Approvals) != 0 || run.Spec.CancelRequested || run.Status.Phase != "" {
		t.Errorf("stored run %+v", run)
	}
	prOperation(t, f.pub.events, "request machineruns shop/"+got.Name, trAgentEmail, "ok")
	// The API server keeps one run of a name: the same request at the same
	// instant is refused, not merged.
	code, again := f.trDo(t, trAgent(), trRequest, trSmoke)
	trCheck(t, "the same request again", code, again, http.StatusConflict, "run-exists", f.changes(), 2)
}

// TestRequestTestRunAdmins: a session of the Organization asks for its own
// scope; a sovereign-admin asks for any scope and needs no namespace cache.
func TestRequestTestRunAdmins(t *testing.T) {
	f := trNew()
	code, got := f.trDo(t, &auth.Claims{Tier: auth.OrgScopedTier, Org: "a", Email: "ceo@a.example.test"}, trRequest, `{"scope":"shop/smoke"}`)
	trCheck(t, "Organization session", code, got, http.StatusCreated, "", f.changes(), 1)
	delete(f.cache, kindNamespace)
	code, got = f.trDo(t, &auth.Claims{Tier: "owner", Email: prOwner}, trRequest, `{"scope":"rival/smoke"}`)
	trCheck(t, "sovereign-admin", code, got, http.StatusCreated, "", f.changes(), 2)
	if got.Namespace != "rival" || f.stored2(t, "rival", got.Name).Spec.RequestedBy != prOwner {
		t.Errorf("answer %+v", got)
	}
	code, got = f.trDo(t, trAgent(), trRequest, `{"scope":"shop/smoke"}`)
	trCheck(t, "agent without the namespace cache", code, got, http.StatusNotFound, "machines-not-installed", f.changes(), 2)
}

func (f *prFix) stored2(t *testing.T, ns, name string) *v1alpha1.MachineRun {
	t.Helper()
	u, err := f.dyn.Resource(machineRuns).Namespace(ns).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read the run %s/%s: %v", ns, name, err)
	}
	run, err := v1alpha1.MachineRunFromUnstructured(u)
	if err != nil {
		t.Fatalf("decode the run %s/%s: %v", ns, name, err)
	}
	return run
}

// TestRequestTestRunRefusals: who may not ask, what is no request, and the
// scopes that bar a run; none writes.
func TestRequestTestRunRefusals(t *testing.T) {
	nameless := trAgent()
	nameless.Org = " "
	for _, c := range []struct {
		name   string
		claims *auth.Claims
		body   string
		edit   func(*prFix)
		status int
		code   string
	}{
		{"no session", nil, trSmoke, nil, http.StatusUnauthorized, "unauthorized"},
		{"viewer of the Sovereign", &auth.Claims{Tier: "viewer", Email: "v@example.test"}, trSmoke, nil, http.StatusForbidden, "forbidden"},
		{"agent of no Organization", nameless, trSmoke, nil, http.StatusForbidden, "forbidden"},
		{"unknown field", trAgent(), `{"scope":"shop/smoke","ring":"canary"}`, nil, http.StatusBadRequest, "invalid-body"},
		{"no scope", trAgent(), `{}`, nil, http.StatusBadRequest, "invalid-body"},
		{"scope without a name", trAgent(), `{"scope":"shop"}`, nil, http.StatusBadRequest, "invalid-body"},
		{"bad namespace", trAgent(), `{"scope":"Shop/smoke"}`, nil, http.StatusBadRequest, "invalid-body"},
		{"bad name", trAgent(), `{"scope":"shop/smoke!"}`, nil, http.StatusBadRequest, "invalid-body"},
		{"long reason", trAgent(), `{"scope":"shop/smoke","reason":"` + strings.Repeat("x", maxReason+1) + `"}`, nil, http.StatusBadRequest, "invalid-body"},
		{"another Organization's scope", trAgent(), `{"scope":"rival/smoke"}`, nil, http.StatusNotFound, "scope-not-found"},
		{"first label decides", trAgent(), `{"scope":"spare/smoke"}`, nil, http.StatusNotFound, "scope-not-found"},
		{"namespace of no Organization", trAgent(), `{"scope":"plain/smoke"}`, nil, http.StatusNotFound, "scope-not-found"},
		{"namespace not cached", trAgent(), `{"scope":"nowhere/smoke"}`, nil, http.StatusNotFound, "scope-not-found"},
		{"no such scope", trAgent(), `{"scope":"shop/gone"}`, nil, http.StatusNotFound, "scope-not-found"},
		{"scope switched off", trAgent(), `{"scope":"shop/off"}`, nil, http.StatusConflict, "scope-disabled"},
		{"scope killed", trAgent(), `{"scope":"shop/killed"}`, nil, http.StatusConflict, "scope-killed"},
		{"scope expired", trAgent(), `{"scope":"shop/old"}`, nil, http.StatusConflict, "scope-expired"},
		{"scope invalid", trAgent(), `{"scope":"shop/bad"}`, nil, http.StatusUnprocessableEntity, "scope-invalid"},
		{"scope unreadable", trAgent(), `{"scope":"shop/garbled"}`, nil, http.StatusUnprocessableEntity, "scope-invalid"},
		{"no cluster", trAgent(), trSmoke, func(f *prFix) { f.rt.Clusters = func() []string { return nil } }, http.StatusServiceUnavailable, "cache-unavailable"},
		{"namespaces not synced", trAgent(), trSmoke, func(f *prFix) { f.rt.Synced = func(_, _ string) bool { return false } }, http.StatusServiceUnavailable, "cache-not-synced"},
		{"scope read fails", trAgent(), trSmoke, func(f *prFix) {
			f.dyn.PrependReactor("get", "testscopes", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, apierrors.NewForbidden(testScopes.GroupResource(), "smoke", nil)
			})
		}, http.StatusForbidden, "cluster-forbidden"},
		{"audit refused", trAgent(), trSmoke, func(f *prFix) { f.pub.err = fmt.Errorf("the stream is down") }, http.StatusServiceUnavailable, "audit-unavailable"},
	} {
		f := trNew()
		if c.edit != nil {
			c.edit(f)
		}
		code, got := f.trDo(t, c.claims, trRequest, c.body)
		trCheck(t, c.name, code, got, c.status, c.code, f.changes(), 0)
	}
}

// TestRequestTestRunIsolation: another Organization's scope is answered
// byte for byte as a scope that does not exist.
func TestRequestTestRunIsolation(t *testing.T) {
	f := trNew()
	code, theirs := f.send(t, trAgent(), trRequest, `{"scope":"rival/smoke"}`)
	if err := f.dyn.Tracker().Delete(testScopes, "rival", "smoke"); err != nil {
		t.Fatal(err)
	}
	b := trAgent()
	b.Org, b.Email = "b", "probe@b.agents.invalid"
	codeNone, none := f.send(t, b, trRequest, `{"scope":"rival/smoke"}`)
	if code != http.StatusNotFound || code != codeNone || string(theirs) != string(none) || f.changes() != 0 {
		t.Errorf("another Organization's scope: %d %s; no scope: %d %s", code, theirs, codeNone, none)
	}
}

// TestTestRunAgentRefused: an agent requests and does nothing else; approve,
// cancel and kill with its token are refused and change no object.
func TestTestRunAgentRefused(t *testing.T) {
	for _, path := range []string{
		trRuns + "shop/t-wait/approvals",
		trRuns + "shop/t-wait/cancellation",
		"/api/v1/sovereigns/alpha/test-scopes/shop/smoke/kill",
	} {
		f := trNew()
		for _, claims := range []*auth.Claims{trAgent(), {Typ: "agent", Agent: "probe", Tier: "owner", Org: "a", Email: trAgentEmail}} {
			code, got := f.trDo(t, claims, path, "")
			trCheck(t, path+" as an agent of tier "+claims.Tier, code, got, http.StatusForbidden, "forbidden", f.changes(), 0)
		}
		if run := f.stored(t, "t-wait"); len(run.Spec.Approvals) != 0 || run.Spec.CancelRequested {
			t.Errorf("%s: the run changed: %+v", path, run.Spec)
		}
	}
}

// TestApproveTestRun: an approver of the scope approves a run that waits, by
// the scope as it is now.
func TestApproveTestRun(t *testing.T) {
	f := trNew()
	code, got := f.trDo(t, trAdmin(prApprover), trRuns+"shop/t-wait/approvals", "")
	trCheck(t, "approve", code, got, http.StatusOK, "", f.changes(), 1)
	if got.Approved == nil || !*got.Approved || got.Scope != "shop/smoke" || !slices.Equal(got.Approvers, []string{prApprover}) {
		t.Errorf("answer %+v", got)
	}
	if a := f.stored(t, "t-wait").Spec.Approvals; len(a) != 1 || a[0].By != prApprover || !a[0].At.Equal(&metav1.Time{Time: prNow}) {
		t.Errorf("approvals %+v", a)
	}
	prOperation(t, f.pub.events, "approve machineruns shop/t-wait", prApprover, "ok")
	for _, c := range []struct {
		name, run, email, tier string
		status                 int
		code                   string
		approved               bool
	}{
		{"already approved", "t-given", prApprover, "admin", http.StatusOK, "", true},
		{"full", "t-full", prApprover, "admin", http.StatusConflict, "approvals-full", false},
		{"started", "t-started", prApprover, "admin", http.StatusConflict, "run-started", false},
		{"finished", "t-done", prApprover, "admin", http.StatusConflict, "run-finished", false},
		{"killed", "t-killed", prApprover, "admin", http.StatusConflict, "run-finished", false},
		{"cancelled", "t-cancelled", prApprover, "admin", http.StatusConflict, "run-cancelled", false},
		{"own request", "t-self", prApprover, "admin", http.StatusForbidden, "self-approval", false},
		{"not an approver", "t-wait", prOwner, "owner", http.StatusForbidden, "not-an-approver", false},
		{"viewer", "t-wait", prApprover, "viewer", http.StatusForbidden, "forbidden", false},
		{"scope switched off", "t-off", prApprover, "admin", http.StatusConflict, "scope-disabled", false},
		{"scope killed", "t-killscope", prApprover, "admin", http.StatusConflict, "scope-killed", false},
		{"scope expired", "t-old", prApprover, "admin", http.StatusConflict, "scope-expired", false},
		{"scope invalid", "t-bad", prApprover, "admin", http.StatusUnprocessableEntity, "scope-invalid", false},
		{"scope unreadable", "t-garbled", prApprover, "admin", http.StatusUnprocessableEntity, "scope-invalid", false},
		{"scope gone", "t-gone", prApprover, "admin", http.StatusNotFound, "scope-not-found", false},
		{"patch run", "r-wait", prApprover, "admin", http.StatusNotFound, "run-not-found", false},
		{"no run", "t-none", prApprover, "admin", http.StatusNotFound, "run-not-found", false},
	} {
		f := trNew()
		code, got := f.trDo(t, &auth.Claims{Tier: c.tier, Email: c.email}, trRuns+"shop/"+c.run+"/approvals", "")
		trCheck(t, c.name, code, got, c.status, c.code, f.changes(), 0)
		if c.status == http.StatusOK && (got.Approved == nil || *got.Approved != c.approved) {
			t.Errorf("%s: answer %+v", c.name, got)
		}
	}
}

// TestCancelTestRun: a sovereign-admin cancels a test run that has not ended.
func TestCancelTestRun(t *testing.T) {
	f := trNew()
	code, got := f.trDo(t, trAdmin(prOwner), trRuns+"shop/t-wait/cancellation", "")
	trCheck(t, "cancel", code, got, http.StatusOK, "", f.changes(), 1)
	if !got.CancelRequested || got.Approved != nil || got.Approvers != nil || got.Scope != "shop/smoke" {
		t.Errorf("answer %+v", got)
	}
	if !f.stored(t, "t-wait").Spec.CancelRequested {
		t.Error("the cancellation was not stored")
	}
	prOperation(t, f.pub.events, "cancel machineruns shop/t-wait", prOwner, "ok")
	for _, c := range []struct {
		name, run, tier string
		status          int
		code            string
	}{
		{"asked already", "t-cancelled", "admin", http.StatusOK, ""},
		{"started", "t-started", "admin", http.StatusOK, ""},
		{"finished", "t-done", "admin", http.StatusConflict, "run-finished"},
		{"killed", "t-killed", "admin", http.StatusConflict, "run-finished"},
		{"patch run", "r-wait", "admin", http.StatusNotFound, "run-not-found"},
		{"viewer", "t-wait", "viewer", http.StatusForbidden, "forbidden"},
	} {
		f := trNew()
		code, got := f.trDo(t, &auth.Claims{Tier: c.tier, Email: prOwner}, trRuns+"shop/"+c.run+"/cancellation", "")
		want := 0
		if c.run == "t-started" {
			want = 1
		}
		trCheck(t, c.name, code, got, c.status, c.code, f.changes(), want)
	}
}

// TestPatchRoutesKeepTestRuns: the patch run routes answer a test run as no
// run, and say which kind they looked for.
func TestPatchRoutesKeepTestRuns(t *testing.T) {
	for _, verb := range []string{"approvals", "cancellation"} {
		f := trNew()
		code, got := f.trDo(t, trAdmin(prApprover), "/api/v1/sovereigns/alpha/machine-runs/shop/t-wait/"+verb, "")
		trCheck(t, "patch "+verb, code, got, http.StatusNotFound, "run-not-found", f.changes(), 0)
		if got.Detail != "no patch run shop/t-wait" {
			t.Errorf("patch %s: detail %q", verb, got.Detail)
		}
		code, got = f.trDo(t, trAdmin(prApprover), trRuns+"shop/r-wait/"+verb, "")
		trCheck(t, "test "+verb, code, got, http.StatusNotFound, "run-not-found", f.changes(), 0)
		if got.Detail != "no test run shop/r-wait" {
			t.Errorf("test %s: detail %q", verb, got.Detail)
		}
	}
}

// TestRegisterTestRunRoutes: RegisterRuns mounts each test run route on its
// own handler.
func TestRegisterTestRunRoutes(t *testing.T) {
	f := trNew()
	r := chi.NewRouter()
	rt := RegisterRuns(r, nil, func() *k8scache.Factory { return nil }, func(string) string { return "" }, nil)
	rt.Bus, rt.Clusters, rt.List, rt.Synced, rt.Dynamic, rt.Now = f.rt.Bus, f.rt.Clusters, f.rt.List, f.rt.Synced, f.rt.Dynamic, f.rt.Now
	f.h = r
	code, got := f.trDo(t, trAgent(), trRequest, trSmoke)
	trCheck(t, "request", code, got, http.StatusCreated, "", f.changes(), 1)
	code, got = f.trDo(t, trAdmin(prApprover), trRuns+"shop/t-wait/approvals", "")
	trCheck(t, "approve", code, got, http.StatusOK, "", f.changes(), 2)
	code, got = f.trDo(t, trAdmin(prOwner), trRuns+"shop/t-given/cancellation", "")
	trCheck(t, "cancel", code, got, http.StatusOK, "", f.changes(), 3)
	if run := f.stored(t, "t-wait"); len(run.Spec.Approvals) != 1 || run.Spec.CancelRequested {
		t.Errorf("t-wait %+v", run.Spec)
	}
	if !f.stored(t, "t-given").Spec.CancelRequested {
		t.Error("t-given was not cancelled")
	}
}

// TestHome: a route without a cluster in its path acts on the Sovereign's
// own cluster.
func TestHome(t *testing.T) {
	for _, c := range []struct {
		clusters []string
		want     string
	}{
		{[]string{"alpha"}, "alpha"},
		{[]string{"alpha", "sovereign-t1", "beta"}, "sovereign-t1"},
	} {
		if got := home(c.clusters); got != c.want {
			t.Errorf("home(%v) = %q, want %q", c.clusters, got, c.want)
		}
	}
}
