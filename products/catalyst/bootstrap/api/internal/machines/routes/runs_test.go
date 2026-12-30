package routes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/operations"
)

// prNow is the clock of every run route test: no test waits on real time.
var prNow = time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)

const (
	prOwner    = "owner@example.test"
	prApprover = "approver@example.test"
	prBase     = "/api/v1/sovereigns/alpha/machine-runs"
	prCanary   = `{"namespace":"shop","policy":"weekly","ring":"canary","reason":"monthly patch"}`
)

type prRecorder struct {
	events []audit.Event
	err    error
}

func (p *prRecorder) Publish(_ context.Context, ev audit.Event) error {
	p.events = append(p.events, ev)
	return p.err
}

func prObj(kind, ns, name string, labels, spec, status map[string]any) *unstructured.Unstructured {
	meta := map[string]any{"namespace": ns, "name": name}
	if labels != nil {
		meta["labels"] = labels
	}
	o := map[string]any{"apiVersion": "machines.openova.io/v1alpha1", "kind": kind, "metadata": meta}
	if spec != nil {
		o["spec"] = spec
	}
	if status != nil {
		o["status"] = status
	}
	return &unstructured.Unstructured{Object: o}
}

func prMachine(ns, name, ring, phase string) *unstructured.Unstructured {
	return prObj("Machine", ns, name, map[string]any{"patch": "yes", "ring": ring},
		map[string]any{"class": v1alpha1.ClassVirtualMachine},
		map[string]any{"phase": phase, "primaryAddress": "10.0.0.5"})
}

func prPolicy(name string, edit func(spec map[string]any)) *unstructured.Unstructured {
	ring := func(n string) map[string]any {
		return map[string]any{"name": n, "matchLabels": map[string]any{"ring": n}}
	}
	spec := map[string]any{
		"machineSelector": map[string]any{"matchLabels": map[string]any{"patch": "yes"}},
		"windowRef":       map[string]any{"name": "always"},
		"rings":           []any{ring("canary"), ring("broad"), ring("empty")},
		"approval":        map[string]any{"required": true, "approvers": []any{prApprover, prOwner}},
	}
	if edit != nil {
		edit(spec)
	}
	return prObj("PatchPolicy", "shop", name, nil, spec, nil)
}

func prRun(name, policy string, edit func(spec, status map[string]any)) *unstructured.Unstructured {
	spec := map[string]any{"kind": v1alpha1.RunKindPatch, "policyRef": map[string]any{"kind": "PatchPolicy", "name": policy}, "requestedBy": prOwner, "ring": "canary"}
	status := map[string]any{}
	if edit != nil {
		edit(spec, status)
	}
	return prObj("MachineRun", "shop", name, nil, spec, status)
}

type prFix struct {
	rt    *Runs
	dyn   *dynamicfake.FakeDynamicClient
	pub   *prRecorder
	cache map[string][]*unstructured.Unstructured
	h     http.Handler
}

func prNew() *prFix {
	approvals := []any{}
	for i := range maxApprovals {
		approvals = append(approvals, map[string]any{"by": fmt.Sprintf("a%d@example.test", i), "at": "2026-12-16T09:00:00Z"})
	}
	runs := []runtime.Object{
		prRun("r-wait", "weekly", nil),
		prRun("r-done", "weekly", func(_, st map[string]any) { st["phase"] = v1alpha1.RunSucceeded }),
		prRun("r-started", "weekly", func(_, st map[string]any) { st["startedAt"] = "2026-12-16T09:00:00Z" }),
		prRun("r-open", "open", nil),
		prRun("r-absent", "absent", nil),
		prRun("r-given", "weekly", func(sp, _ map[string]any) {
			sp["approvals"] = []any{map[string]any{"by": prApprover, "at": "2026-12-16T09:00:00Z"}}
		}),
		prRun("r-full", "weekly", func(sp, _ map[string]any) { sp["approvals"] = approvals }),
		prRun("r-scan", "weekly", func(sp, _ map[string]any) { sp["kind"] = v1alpha1.RunKindScan }),
		prRun("r-cancelled", "weekly", func(sp, _ map[string]any) { sp["cancelRequested"] = true }),
		prRun("r-failed", "weekly", func(_, st map[string]any) { st["phase"] = v1alpha1.RunFailed }),
		prRun("r-partial", "weekly", func(_, st map[string]any) { st["phase"] = v1alpha1.RunPartiallyFailed }),
		prRun("r-over", "weekly", func(_, st map[string]any) { st["phase"] = v1alpha1.RunCancelled }),
		prRun("r-optional", "optional", nil),
		prRun("r-garbled", "garbled", nil),
		prRun("r-lost", "lost", nil),
	}
	fleet := prPolicy("fleet", func(s map[string]any) { s["namespaces"] = []any{"shop"} })
	fleet.SetNamespace(operations.PlatformNamespace)
	// skewed has a valid spec and a status that does not decode: the decoder
	// fills the spec before it fails on the status.
	skewed := prPolicy("skewed", nil)
	skewed.Object["status"] = "x"
	always := map[string]any{
		"timeZone": "UTC",
		"spans":    []any{map[string]any{"days": []any{"mo", "tu", "we", "th", "fr", "sa", "su"}, "start": "00:00", "duration": "24h"}},
	}
	f := &prFix{pub: &prRecorder{}}
	f.dyn = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{machineRuns: "MachineRunList"}, runs...)
	f.cache = map[string][]*unstructured.Unstructured{
		k8scache.KindPatchPolicy: {
			prPolicy("weekly", nil),
			prPolicy("paused", func(s map[string]any) { s["suspended"] = true }),
			prPolicy("lost", func(s map[string]any) { s["windowRef"] = map[string]any{"name": "gone"} }),
			prPolicy("open", func(s map[string]any) { delete(s, "approval") }),
			prPolicy("optional", func(s map[string]any) {
				s["approval"] = map[string]any{"required": false, "approvers": []any{prApprover}}
			}),
			prPolicy("closed", func(s map[string]any) { s["windowRef"] = map[string]any{"name": "night"}; delete(s, "approval") }),
			prPolicy("bad", func(s map[string]any) { s["rings"] = []any{} }),
			prPolicy("garbled", func(s map[string]any) { s["rings"] = "x" }),
			prPolicy("warped", func(s map[string]any) { s["windowRef"] = map[string]any{"name": "broken"} }),
			prPolicy("martian", func(s map[string]any) { s["windowRef"] = map[string]any{"name": "mars"} }),
			prPolicy("localtime", func(s map[string]any) { s["windowRef"] = map[string]any{"name": "local"} }),
			fleet,
			skewed,
		},
		k8scache.KindMaintenanceWindow: {
			prObj("MaintenanceWindow", "shop", "always", nil, always, nil),
			prObj("MaintenanceWindow", operations.PlatformNamespace, "always", nil, always, nil),
			prObj("MaintenanceWindow", "shop", "night", nil, map[string]any{
				"timeZone": "UTC",
				"spans":    []any{map[string]any{"days": []any{"th"}, "start": "02:00", "duration": "2h"}},
			}, nil),
			prObj("MaintenanceWindow", "shop", "broken", nil, map[string]any{"timeZone": "UTC", "spans": "never"}, nil),
			// The definition admits both zones; the controllers know neither.
			prObj("MaintenanceWindow", "shop", "mars", nil, map[string]any{"timeZone": "Mars/Olympus", "spans": always["spans"]}, nil),
			prObj("MaintenanceWindow", "shop", "local", nil, map[string]any{"timeZone": "Local", "spans": always["spans"]}, nil),
		},
		k8scache.KindMachine: {
			prMachine("shop", "vm-a", "canary", v1alpha1.PhaseActive),
			prMachine("shop", "vm-b", "broad", v1alpha1.PhaseActive),
			prMachine("shop", "vm-c", "canary", "Provisioning"),
			prMachine("other", "vm-x", "canary", v1alpha1.PhaseActive),
			// vm-u is in the ring but lacks the label the policies select by.
			prObj("Machine", "shop", "vm-u", map[string]any{"ring": "canary"},
				map[string]any{"class": v1alpha1.ClassVirtualMachine},
				map[string]any{"phase": v1alpha1.PhaseActive, "primaryAddress": "10.0.0.6"}),
		},
	}
	f.rt = &Runs{
		Bus:      audit.NewBus(audit.BusConfig{Publisher: f.pub}),
		Clusters: func() []string { return []string{"alpha"} },
		List: func(_, kind string) ([]*unstructured.Unstructured, error) {
			items, ok := f.cache[kind]
			if !ok {
				return nil, errors.New("the kind is not served")
			}
			return items, nil
		},
		Synced:  func(_, _ string) bool { return true },
		Dynamic: func(string) (dynamic.Interface, error) { return f.dyn, nil },
		Now:     func() time.Time { return prNow },
	}
	router := chi.NewRouter()
	router.Post("/api/v1/sovereigns/{id}/machine-runs", func(w http.ResponseWriter, r *http.Request) { f.rt.Request(w, r) })
	router.Post("/api/v1/sovereigns/{id}/machine-runs/{namespace}/{name}/approvals", func(w http.ResponseWriter, r *http.Request) { f.rt.Approve(w, r) })
	router.Post("/api/v1/sovereigns/{id}/machine-runs/{namespace}/{name}/cancellation", func(w http.ResponseWriter, r *http.Request) { f.rt.Cancel(w, r) })
	f.h = router
	return f
}

type prReply struct {
	RunAnswer
	Error  string `json:"error"`
	Detail string `json:"detail"`
}

func (f *prFix) do(t *testing.T, tier, email, path, body string) (int, prReply) {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if tier != "" {
		r = r.WithContext(context.WithValue(r.Context(), auth.ClaimsKey, &auth.Claims{Tier: tier, Email: email}))
	}
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	var a prReply
	if err := json.Unmarshal(w.Body.Bytes(), &a); err != nil {
		t.Fatalf("the answer %d is not JSON: %s", w.Code, w.Body.String())
	}
	return w.Code, a
}

// writes counts the creates and updates the routes sent to the cluster.
func (f *prFix) writes() int {
	n := 0
	for _, a := range f.dyn.Actions() {
		if a.GetVerb() == "create" || a.GetVerb() == "update" {
			n++
		}
	}
	return n
}

func (f *prFix) stored(t *testing.T, name string) *v1alpha1.MachineRun {
	t.Helper()
	u, err := f.dyn.Resource(machineRuns).Namespace("shop").Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read the run %s: %v", name, err)
	}
	run, err := v1alpha1.MachineRunFromUnstructured(u)
	if err != nil {
		t.Fatalf("decode the run %s: %v", name, err)
	}
	return run
}

func prCheck(t *testing.T, name string, gotStatus int, got prReply, wantStatus int, wantCode string, gotWrites, wantWrites int) {
	t.Helper()
	if gotStatus != wantStatus || got.Error != wantCode || gotWrites != wantWrites {
		t.Errorf("%s: got %d %q with %d writes, want %d %q with %d writes", name, gotStatus, got.Error, gotWrites, wantStatus, wantCode, wantWrites)
	}
}

// prShown is what an answer reports of approvalRequired/approved/windowOpen,
// "-" for a field it leaves out because the route could not read it.
func prShown(a prReply) string {
	s := make([]string, 0, 3)
	for _, p := range []*bool{a.ApprovalRequired, a.Approved, a.WindowOpen} {
		if p == nil {
			s = append(s, "-")
		} else {
			s = append(s, fmt.Sprint(*p))
		}
	}
	return strings.Join(s, "/")
}

// prOperation checks the two audit events of one write: the intent, then its
// result, both under the operation machine-run and naming what was written.
func prOperation(t *testing.T, events []audit.Event, target, actor, result string) {
	t.Helper()
	if len(events) != 2 {
		t.Fatalf("want 2 audit events, got %+v", events)
	}
	in, out := events[0], events[1]
	if in.AuditType != "operation-machine-run" || in.Phase != audit.PhaseIntent || in.Actor != actor || in.Detail != "machine-run "+target || in.ID == "" || in.SovereignID != "alpha" ||
		out.AuditType != "operation-machine-run" || out.Phase != audit.PhaseResult || out.Actor != actor || out.Result != result ||
		!strings.HasPrefix(out.Detail, "machine-run "+target+" (intent "+in.ID+")") {
		t.Errorf("audit events %+v", events)
	}
}

// TestRunRoutesGate: who may call, and what the cache and the cluster must hold.
func TestRunRoutesGate(t *testing.T) {
	for _, c := range []struct {
		name, tier, path string
		edit             func(*prFix)
		status           int
		code             string
	}{
		{"no session", "", prBase, nil, 401, "unauthorized"},
		{"a member", "member", prBase, nil, 403, "forbidden"},
		{"an admin", "admin", prBase, nil, 201, ""},
		{"an owner", "owner", prBase, nil, 201, ""},
		{"no cluster in the cache", "owner", prBase, func(f *prFix) { f.rt.Clusters = func() []string { return nil } }, 503, "cache-unavailable"},
		{"a cluster not registered", "owner", "/api/v1/sovereigns/beta/machine-runs", nil, 404, "cluster-not-found"},
		{"a Sovereign's own fqdn", "owner", "/api/v1/sovereigns/t07.omani.works/machine-runs", func(f *prFix) { f.rt.FQDN = "t07.omani.works" }, 201, ""},
		{"the kind not served", "owner", prBase, func(f *prFix) { delete(f.cache, k8scache.KindMachine) }, 404, "machines-not-installed"},
		{"the cache not synced", "owner", prBase, func(f *prFix) { f.rt.Synced = func(_, k string) bool { return k != k8scache.KindMaintenanceWindow } }, 503, "cache-not-synced"},
		{"the cluster unreachable", "owner", prBase, func(f *prFix) {
			f.rt.Dynamic = func(string) (dynamic.Interface, error) { return nil, errors.New("dial refused") }
		}, 503, "cluster-unavailable"},
	} {
		f := prNew()
		if c.edit != nil {
			c.edit(f)
		}
		status, got := f.do(t, c.tier, prOwner, c.path, prCanary)
		want := 0
		if c.status == 201 {
			want = 1
		}
		prCheck(t, c.name, status, got, c.status, c.code, f.writes(), want)
	}
}

var prRunName = regexp.MustCompile(`^patch-[0-9a-f]{16}$`)

// TestRequestMakesARunUnderTheAuditRule: the run is created as asked, by the
// session, after the intent is recorded; the answer says the run waits for an approval.
func TestRequestMakesARunUnderTheAuditRule(t *testing.T) {
	f := prNew()
	status, got := f.do(t, "owner", prOwner, prBase, prCanary)
	if status != 201 || !prRunName.MatchString(got.Name) || got.Namespace != "shop" || prShown(got) != "true/false/true" || got.NextChange != "" || got.CancelRequested {
		t.Fatalf("answer %d %+v (%s)", status, got, prShown(got))
	}
	run := f.stored(t, got.Name)
	if run.Spec.Kind != v1alpha1.RunKindPatch || run.Spec.PolicyRef.Kind != "PatchPolicy" || run.Spec.PolicyRef.Name != "weekly" || run.Spec.RequestedBy != prOwner || run.Spec.Ring != "canary" || run.Spec.Reason != "monthly patch" || len(run.Spec.Approvals) != 0 || len(run.Spec.Targets) != 0 {
		t.Errorf("stored run %+v", run.Spec)
	}
	prOperation(t, f.pub.events, "request machineruns shop/"+got.Name, prOwner, "ok")
	first := got.Name
	// The same request at the same instant meets the run it made.
	status, got = f.do(t, "owner", prOwner, prBase, prCanary)
	prCheck(t, "the same request again", status, got, 409, "run-exists", f.writes(), 2)
	// Another one asking, or the same one a moment later, makes another run.
	status, got = f.do(t, "admin", prApprover, prBase, prCanary)
	if status != 201 || got.Name == first {
		t.Errorf("the same request by another one: %d %+v, want 201 and a name other than %s", status, got, first)
	}
	f.rt.Now = func() time.Time { return prNow.Add(time.Nanosecond) }
	status, got = f.do(t, "owner", prOwner, prBase, prCanary)
	if status != 201 || got.Name == first {
		t.Errorf("the same request a nanosecond later: %d %+v, want 201 and a name other than %s", status, got, first)
	}

	// The machines a request names are the run's targets, and its reason is
	// kept without the spaces around it.
	f = prNew()
	status, got = f.do(t, "owner", prOwner, prBase, `{"namespace":"shop","policy":"weekly","ring":"canary","targets":["shop/vm-a"],"reason":"  kernel fix\n"}`)
	if status != 201 {
		t.Fatalf("a request naming shop/vm-a: %d %+v", status, got)
	}
	if sp := f.stored(t, got.Name).Spec; !slices.Equal(sp.Targets, []string{"shop/vm-a"}) || sp.Reason != "kernel fix" {
		t.Errorf("a request naming shop/vm-a with the reason %q: stored targets %v, reason %q", "  kernel fix\n", sp.Targets, sp.Reason)
	}

	// A closed window is no refusal: the answer says when it opens. A policy
	// without an approval rule makes a run that needs none.
	f = prNew()
	status, got = f.do(t, "owner", prOwner, prBase, `{"namespace":"shop","policy":"closed","ring":"canary"}`)
	if status != 201 || prShown(got) != "false/true/false" || got.NextChange != "2026-12-17T02:00:00Z" {
		t.Errorf("a request in a closed window: %d %+v (%s)", status, got, prShown(got))
	}
}

// prBody is a request body in the namespace shop.
func prBody(policy, ring, reason string, targets []string) string {
	b, err := json.Marshal(RunRequest{Namespace: "shop", Policy: policy, Ring: ring, Reason: reason, Targets: targets})
	if err != nil {
		panic(err)
	}
	return string(b)
}

// prTargets is n distinct machines of the namespace shop that do not exist.
func prTargets(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("shop/m-%d", i)
	}
	return out
}

// TestRequestRefusals: each rule of a request, one mutant per row; no row writes.
func TestRequestRefusals(t *testing.T) {
	for _, c := range []struct {
		name, body string
		status     int
		code       string
	}{
		{"one machine of the ring", `{"namespace":"shop","policy":"weekly","targets":["shop/vm-a"]}`, 201, ""},
		{"a machine of another ring", `{"namespace":"shop","policy":"weekly","ring":"canary","targets":["shop/vm-b"]}`, 422, "outside-policy"},
		{"a machine a patch cannot reach", `{"namespace":"shop","policy":"weekly","targets":["shop/vm-c"]}`, 422, "outside-policy"},
		{"a machine of another namespace", `{"namespace":"shop","policy":"weekly","targets":["other/vm-x"]}`, 422, "outside-policy"},
		{"a machine that does not exist", `{"namespace":"shop","policy":"weekly","targets":["shop/vm-z"]}`, 422, "outside-policy"},
		{"a machine of the ring the policy does not select", `{"namespace":"shop","policy":"weekly","ring":"canary","targets":["shop/vm-u"]}`, 422, "outside-policy"},
		{"a platform policy, a machine of a namespace it names", `{"namespace":"catalyst-infra","policy":"fleet","targets":["shop/vm-a"]}`, 201, ""},
		{"a platform policy, a machine of a namespace it does not name", `{"namespace":"catalyst-infra","policy":"fleet","targets":["other/vm-x"]}`, 422, "outside-policy"},
		{"a policy with no ring", `{"namespace":"shop","policy":"bad","ring":"canary"}`, 422, "policy-invalid"},
		{"a policy that does not decode", `{"namespace":"shop","policy":"garbled","ring":"canary"}`, 422, "policy-invalid"},
		{"a policy whose status does not decode", `{"namespace":"shop","policy":"skewed","ring":"canary"}`, 422, "policy-invalid"},
		{"a policy whose window does not decode", `{"namespace":"shop","policy":"warped","ring":"canary"}`, 422, "window-invalid"},
		{"a policy whose window's zone is unknown", `{"namespace":"shop","policy":"martian","ring":"canary"}`, 422, "window-invalid"},
		{"a ring the policy lacks", `{"namespace":"shop","policy":"weekly","ring":"gold"}`, 422, "ring-unknown"},
		{"a ring with no machine", `{"namespace":"shop","policy":"weekly","ring":"empty"}`, 422, "ring-empty"},
		{"neither ring nor machine", `{"namespace":"shop","policy":"weekly"}`, 400, "invalid-body"},
		{"a machine named twice", `{"namespace":"shop","policy":"weekly","targets":["shop/vm-a","shop/vm-a"]}`, 400, "invalid-body"},
		{"a field the request lacks", `{"namespace":"shop","policy":"weekly","ring":"canary","approvals":[]}`, 400, "invalid-body"},
		{"two JSON values", prCanary + prCanary, 400, "invalid-body"},
		{"a namespace that is no name", `{"namespace":"Shop_1","policy":"weekly","ring":"canary"}`, 400, "invalid-body"},
		{"no such policy", `{"namespace":"shop","policy":"absent","ring":"canary"}`, 404, "policy-not-found"},
		{"a policy of another namespace", `{"namespace":"other","policy":"weekly","ring":"canary"}`, 404, "policy-not-found"},
		{"a suspended policy", `{"namespace":"shop","policy":"paused","ring":"canary"}`, 409, "policy-suspended"},
		{"a policy whose window is missing", `{"namespace":"shop","policy":"lost","ring":"canary"}`, 409, "window-missing"},
		// The limits of the definition: each row would be answered otherwise
		// (the row below it) without its check.
		{"a policy that is no name", `{"namespace":"shop","policy":"Bad_Name","ring":"canary"}`, 400, "invalid-body"},
		{"a ring of 64 characters", prBody("weekly", strings.Repeat("r", 64), "", nil), 400, "invalid-body"},
		{"a ring of 63 characters", prBody("weekly", strings.Repeat("r", 63), "", nil), 422, "ring-unknown"},
		{"a reason of 1025 characters", prBody("weekly", "canary", strings.Repeat("x", 1025), nil), 400, "invalid-body"},
		{"a reason of 1024 characters", prBody("weekly", "canary", strings.Repeat("x", 1024), nil), 201, ""},
		{"1001 machines", prBody("weekly", "", "", prTargets(1001)), 400, "invalid-body"},
		{"1000 machines", prBody("weekly", "", "", prTargets(1000)), 422, "outside-policy"},
		{"a machine without its namespace", prBody("weekly", "", "", []string{"vm-a"}), 400, "invalid-body"},
		{"a machine of 318 characters", prBody("weekly", "", "", []string{"shop/" + strings.Repeat("a", 313)}), 400, "invalid-body"},
		{"a machine of 317 characters", prBody("weekly", "", "", []string{"shop/" + strings.Repeat("a", 312)}), 422, "outside-policy"},
		{"a body over 64 KiB", `{"namespace":"shop","policy":"weekly","ring":"canary"` + strings.Repeat(" ", 70000) + `}`, 400, "invalid-body"},
		{"a body of 64 KiB", `{"namespace":"shop","policy":"weekly","ring":"canary"` + strings.Repeat(" ", 65000) + `}`, 201, ""},
	} {
		f := prNew()
		status, got := f.do(t, "owner", prOwner, prBase, c.body)
		want := 0
		if c.status == 201 {
			want = 1
		}
		prCheck(t, c.name, status, got, c.status, c.code, f.writes(), want)
	}
}

// TestRequestRefusesAWindowTheControllersCannotRead: a window the definition
// admits but the window and patch controllers cannot read (a zone they do not
// know, Local, spans that do not decode) is refused 422 with their reason, as
// operations.CheckWindow gives it.
func TestRequestRefusesAWindowTheControllersCannotRead(t *testing.T) {
	crd, err := os.ReadFile("../../../../../../../platform/machine-operations/chart/crds/maintenancewindows.yaml")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^\s+timeZone:\n(?:\s+\w+:.*\n)*?\s+pattern: '([^']+)'`).FindSubmatch(crd)
	if m == nil {
		t.Fatal("the MaintenanceWindow definition has no pattern for spec.timeZone")
	}
	zone := regexp.MustCompile(string(m[1]))
	for _, c := range []struct{ policy, zone, detail string }{
		{"martian", "Mars/Olympus", `the MaintenanceWindow shop/mars: the time zone "Mars/Olympus" is not known`},
		{"localtime", "Local", `the MaintenanceWindow shop/local: the time zone "Local" is not known`},
		{"warped", "", "the MaintenanceWindow shop/broken: "},
	} {
		if c.zone != "" && !zone.MatchString(c.zone) {
			t.Errorf("the definition refuses the zone %q; the row tests nothing", c.zone)
		}
		f := prNew()
		status, got := f.do(t, "owner", prOwner, prBase, prBody(c.policy, "canary", "", nil))
		prCheck(t, c.policy, status, got, 422, "window-invalid", f.writes(), 0)
		if !strings.HasPrefix(got.Detail, c.detail) {
			t.Errorf("%s: the detail %q does not begin %q", c.policy, got.Detail, c.detail)
		}
		if len(f.pub.events) != 0 {
			t.Errorf("%s: a refusal recorded %+v", c.policy, f.pub.events)
		}
	}
}

// TestRunsResolveTheClusterOfThePath: on a Sovereign a path id the cache does
// not hold is the cluster the Sovereign registered for itself, else the first;
// an id the cache holds is that cluster. The write and its record name it. The
// id of a child whose cluster is not held is never the Sovereign's own.
func TestRunsResolveTheClusterOfThePath(t *testing.T) {
	for _, c := range []struct {
		name, id string
		clusters []string
		want     string
	}{
		{"the Sovereign's own cluster", "t07.omani.works", []string{"alpha", "sovereign-t07.omani.works"}, "sovereign-t07.omani.works"},
		{"no cluster of its own: the first", "t07.omani.works", []string{"beta", "alpha"}, "beta"},
		{"an id the cache holds", "alpha", []string{"alpha", "sovereign-t07.omani.works"}, "alpha"},
	} {
		f := prNew()
		f.rt.FQDN = "t07.omani.works"
		f.rt.Clusters = func() []string { return c.clusters }
		var used []string
		f.rt.Dynamic = func(cluster string) (dynamic.Interface, error) {
			used = append(used, cluster)
			return f.dyn, nil
		}
		status, got := f.do(t, "owner", prOwner, "/api/v1/sovereigns/"+c.id+"/machine-runs", prCanary)
		prCheck(t, c.name, status, got, 201, "", f.writes(), 1)
		if !slices.Equal(used, []string{c.want}) || len(f.pub.events) != 2 || f.pub.events[0].SovereignID != c.want {
			t.Errorf("%s: the route used %v and recorded %+v, want %s", c.name, used, f.pub.events, c.want)
		}
	}
	rt := &Runs{FQDN: "t07.omani.works", IsChild: func(id string) bool { return id == "child1" }}
	for id, want := range map[string]string{"child1": "child1", "own": "sovereign-t07.omani.works"} {
		if got := rt.cluster(id, []string{"sovereign-t07.omani.works"}); got != want {
			t.Errorf("a run for %s goes to %s, want %s", id, got, want)
		}
	}
}

// prUnsynced leaves the informers of the kinds unsynced.
func prUnsynced(kinds ...string) func(*prFix) {
	return func(f *prFix) { f.rt.Synced = func(_, k string) bool { return !slices.Contains(kinds, k) } }
}

// prUnserved takes the policies and windows out of the cache: List fails.
func prUnserved(f *prFix) {
	delete(f.cache, k8scache.KindPatchPolicy)
	delete(f.cache, k8scache.KindMaintenanceWindow)
}

// TestApprove: who approves which run; the requester never approves its own
// run. An approval needs only the run: with the policy or the window unread
// (gone, undecodable, not synced, not served) it is written and the answer
// leaves out what was not read.
func TestApprove(t *testing.T) {
	path := func(run string) string { return prBase + "/shop/" + run + "/approvals" }
	pw := []string{k8scache.KindPatchPolicy, k8scache.KindMaintenanceWindow}
	for _, c := range []struct {
		name, tier, email, run string
		edit                   func(*prFix)
		status                 int
		code                   string
		writes                 int
		shown                  string
	}{
		{"a named approver", "admin", prApprover, "r-wait", nil, 200, "", 1, "true/true/true"},
		{"a named approver in other case", "owner", "Approver@Example.TEST", "r-wait", nil, 200, "", 1, "true/true/true"},
		{"the requester, though named", "owner", "OWNER@example.test", "r-wait", nil, 403, "self-approval", 0, ""},
		{"an admin not named", "admin", "other@example.test", "r-wait", nil, 403, "not-an-approver", 0, ""},
		{"a named approver of tier member", "member", prApprover, "r-wait", nil, 403, "forbidden", 0, ""},
		{"no session", "", "", "r-wait", nil, 401, "unauthorized", 0, ""},
		{"a finished run", "admin", prApprover, "r-done", nil, 409, "run-finished", 0, ""},
		{"a failed run", "admin", prApprover, "r-failed", nil, 409, "run-finished", 0, ""},
		{"a partly failed run", "admin", prApprover, "r-partial", nil, 409, "run-finished", 0, ""},
		{"a cancelled run", "admin", prApprover, "r-over", nil, 409, "run-finished", 0, ""},
		{"a started run", "admin", prApprover, "r-started", nil, 409, "run-started", 0, ""},
		{"a run whose cancellation was asked", "admin", prApprover, "r-cancelled", nil, 409, "run-cancelled", 0, ""},
		{"a policy without approval", "admin", prApprover, "r-open", nil, 409, "approval-not-required", 0, ""},
		{"a policy whose approval is not required", "admin", prApprover, "r-optional", nil, 409, "approval-not-required", 0, ""},
		{"a policy that is gone", "admin", prApprover, "r-absent", nil, 200, "", 1, "-/-/-"},
		{"a policy that does not decode", "admin", prApprover, "r-garbled", nil, 200, "", 1, "-/-/-"},
		{"a window that is gone", "admin", prApprover, "r-lost", nil, 200, "", 1, "true/true/-"},
		{"an approval already given", "admin", prApprover, "r-given", nil, 200, "", 0, "true/true/true"},
		{"no room for an approval", "admin", prApprover, "r-full", nil, 409, "approvals-full", 0, ""},
		{"a run that is no patch", "admin", prApprover, "r-scan", nil, 404, "run-not-found", 0, ""},
		{"no such run", "admin", prApprover, "r-none", nil, 404, "run-not-found", 0, ""},
		{"the policy and the window not synced", "admin", prApprover, "r-wait", prUnsynced(pw...), 200, "", 1, "-/-/-"},
		{"the policy and the window not served", "admin", prApprover, "r-wait", prUnserved, 200, "", 1, "-/-/-"},
		{"the window not synced", "admin", prApprover, "r-wait", prUnsynced(k8scache.KindMaintenanceWindow), 200, "", 1, "true/true/-"},
		{"an admin not named, the policy not synced", "admin", "other@example.test", "r-wait", prUnsynced(pw...), 200, "", 1, "-/-/-"},
		{"the requester, the policy not synced", "owner", prOwner, "r-wait", prUnsynced(pw...), 403, "self-approval", 0, ""},
		{"a started run, the policy not synced", "admin", prApprover, "r-started", prUnsynced(pw...), 409, "run-started", 0, ""},
	} {
		f := prNew()
		if c.edit != nil {
			c.edit(f)
		}
		status, got := f.do(t, c.tier, c.email, path(c.run), "")
		prCheck(t, c.name, status, got, c.status, c.code, f.writes(), c.writes)
		if c.status == 200 && (prShown(got) != c.shown || got.NextChange != "") {
			t.Errorf("%s: the answer %+v reports %s, want %s", c.name, got, prShown(got), c.shown)
		}
		if c.writes == 1 && len(f.stored(t, c.run).Spec.Approvals) != 1 {
			t.Errorf("%s: the run holds %+v, want the one approval", c.name, f.stored(t, c.run).Spec.Approvals)
		}
	}
	f := prNew()
	f.do(t, "admin", prApprover, path("r-wait"), "")
	prOperation(t, f.pub.events, "approve machineruns shop/r-wait", prApprover, "ok")
	run := f.stored(t, "r-wait")
	if len(run.Spec.Approvals) != 1 || run.Spec.Approvals[0].By != prApprover || !run.Spec.Approvals[0].At.Time.Equal(prNow) {
		t.Errorf("stored approvals %+v", run.Spec.Approvals)
	}
}

// TestCancel: a cancellation is written once and never on a finished run.
func TestCancel(t *testing.T) {
	path := func(run string) string { return prBase + "/shop/" + run + "/cancellation" }
	pw := []string{k8scache.KindPatchPolicy, k8scache.KindMaintenanceWindow}
	for _, c := range []struct {
		name, tier, run string
		edit            func(*prFix)
		status          int
		code            string
		writes          int
		shown           string
	}{
		{"a waiting run", "admin", "r-wait", nil, 200, "", 1, "true/false/true"},
		{"a started run", "owner", "r-started", nil, 200, "", 1, "true/false/true"},
		{"a cancellation already asked", "owner", "r-cancelled", nil, 200, "", 0, "true/false/true"},
		{"a run whose policy is gone", "owner", "r-absent", nil, 200, "", 1, "-/-/-"},
		{"a run whose policy does not decode", "owner", "r-garbled", nil, 200, "", 1, "-/-/-"},
		{"a run whose window is gone", "owner", "r-lost", nil, 200, "", 1, "true/false/-"},
		{"the policy and the window not synced", "owner", "r-wait", prUnsynced(pw...), 200, "", 1, "-/-/-"},
		{"the policy and the window not served", "owner", "r-wait", prUnserved, 200, "", 1, "-/-/-"},
		{"the window not synced", "owner", "r-wait", prUnsynced(k8scache.KindMaintenanceWindow), 200, "", 1, "true/false/-"},
		{"a finished run", "owner", "r-done", nil, 409, "run-finished", 0, ""},
		{"a failed run", "owner", "r-failed", nil, 409, "run-finished", 0, ""},
		{"a partly failed run", "owner", "r-partial", nil, 409, "run-finished", 0, ""},
		{"a cancelled run", "owner", "r-over", nil, 409, "run-finished", 0, ""},
		{"a member", "member", "r-wait", nil, 403, "forbidden", 0, ""},
		{"a run that is no patch", "owner", "r-scan", nil, 404, "run-not-found", 0, ""},
	} {
		f := prNew()
		if c.edit != nil {
			c.edit(f)
		}
		status, got := f.do(t, c.tier, prOwner, path(c.run), "")
		prCheck(t, c.name, status, got, c.status, c.code, f.writes(), c.writes)
		if c.status != 200 {
			continue
		}
		if !got.CancelRequested || !f.stored(t, c.run).Spec.CancelRequested {
			t.Errorf("%s: the run is not marked cancelled", c.name)
		}
		if prShown(got) != c.shown || got.NextChange != "" {
			t.Errorf("%s: the answer %+v reports %s, want %s", c.name, got, prShown(got), c.shown)
		}
	}
	f := prNew()
	f.do(t, "owner", prOwner, path("r-wait"), "")
	prOperation(t, f.pub.events, "cancel machineruns shop/r-wait", prOwner, "ok")
}

// TestRunPathsThatAreNoNames: a namespace or a name a run cannot have is
// answered 404 before the cluster is asked anything.
func TestRunPathsThatAreNoNames(t *testing.T) {
	for _, tail := range []string{"shop/R_bad", "Shop_1/r-wait"} {
		for _, action := range []string{"approvals", "cancellation"} {
			f := prNew()
			status, got := f.do(t, "owner", prApprover, prBase+"/"+tail+"/"+action, "")
			prCheck(t, tail+" "+action, status, got, 404, "run-not-found", f.writes(), 0)
			if n := len(f.dyn.Actions()); n != 0 {
				t.Errorf("%s %s: the route asked the cluster %d times: %v", tail, action, n, f.dyn.Actions())
			}
		}
	}
}

// TestRunWritesNeedTheAuditStreamAndAnswerTheCluster: no write without the
// intent recorded, and each cluster refusal answered with its own words.
func TestRunWritesNeedTheAuditStreamAndAnswerTheCluster(t *testing.T) {
	routes := []struct{ name, email, path, body, verb string }{
		{"request", prOwner, prBase, prCanary, "create"},
		{"approve", prApprover, prBase + "/shop/r-wait/approvals", "", "update"},
		{"cancel", prOwner, prBase + "/shop/r-wait/cancellation", "", "update"},
	}
	for _, rr := range routes {
		f := prNew()
		f.pub.err = errors.New("no responders")
		status, got := f.do(t, "owner", rr.email, rr.path, rr.body)
		prCheck(t, rr.name+" without the audit stream", status, got, 503, "audit-unavailable", f.writes(), 0)
		gr := v1alpha1.GroupVersion.WithResource("machineruns").GroupResource()
		for _, e := range []struct {
			err    error
			status int
			code   string
		}{
			{apierrors.NewAlreadyExists(gr, "x"), 409, "run-exists"},
			{apierrors.NewConflict(gr, "x", errors.New("changed")), 409, "conflict"},
			{apierrors.NewInvalid(schema.GroupKind{Group: gr.Group, Kind: "MachineRun"}, "x", nil), 422, "run-invalid"},
			{apierrors.NewNotFound(gr, "x"), 404, "run-not-found"},
			{apierrors.NewForbidden(gr, "x", errors.New("no verb")), 403, "cluster-forbidden"},
			{errors.New("connection reset"), 502, "cluster-failed"},
		} {
			f := prNew()
			f.dyn.PrependReactor(rr.verb, "machineruns", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, e.err })
			status, got := f.do(t, "owner", rr.email, rr.path, rr.body)
			prCheck(t, rr.name+" refused "+e.code, status, got, e.status, e.code, f.writes(), 1)
			if len(f.pub.events) != 2 || f.pub.events[1].Result != "error" {
				t.Errorf("%s refused %s: the audit result does not record the error: %+v", rr.name, e.code, f.pub.events)
			}
		}
	}
	// A run the cluster cannot read is answered with the cluster's words, not
	// as a run that does not exist, and nothing is recorded or written.
	for _, rr := range routes[1:] {
		f := prNew()
		f.dyn.PrependReactor("get", "machineruns", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("connection reset")
		})
		status, got := f.do(t, "owner", rr.email, rr.path, rr.body)
		prCheck(t, rr.name+" of a run the cluster cannot read", status, got, 502, "cluster-failed", f.writes(), 0)
		if len(f.pub.events) != 0 {
			t.Errorf("%s of a run the cluster cannot read recorded %+v", rr.name, f.pub.events)
		}
	}
}

// TestRegisterRuns holds what RegisterRuns wires: the three routes, the FQDN
// read from SOVEREIGN_FQDN, a nil bus kept nil, and the cache functions both
// without a cache (nothing listed, nothing synced, no client) and with one.
func TestRegisterRuns(t *testing.T) {
	env := func(k string) string { return map[string]string{"SOVEREIGN_FQDN": " " + fqdn + " "}[k] }
	r := chi.NewRouter()
	rt := RegisterRuns(r, nil, func() *k8scache.Factory { return nil }, env, nil)
	if rt.FQDN != fqdn || rt.Bus != nil || rt.Now == nil {
		t.Errorf("FQDN = %q Bus = %v Now set = %v, want %q, nil and set", rt.FQDN, rt.Bus, rt.Now != nil, fqdn)
	}
	if got := rt.Clusters(); got != nil {
		t.Errorf("Clusters without a cache = %v, want nil", got)
	}
	if _, err := rt.List("alpha", VirtualMachineKind); err == nil {
		t.Error("List without a cache answered")
	}
	if rt.Synced("alpha", VirtualMachineKind) {
		t.Error("Synced without a cache = true")
	}
	if _, err := rt.Dynamic("alpha"); err == nil {
		t.Error("Dynamic without a cache answered")
	}
	var routes []string
	_ = chi.Walk(r, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		routes = append(routes, method+" "+route)
		return nil
	})
	slices.Sort(routes)
	if strings.Join(routes, ",") != "POST /api/v1/org/machine-test-runs,"+
		"POST /api/v1/sovereigns/{id}/machine-runs,"+
		"POST /api/v1/sovereigns/{id}/machine-runs/{namespace}/{name}/approvals,"+
		"POST /api/v1/sovereigns/{id}/machine-runs/{namespace}/{name}/cancellation,"+
		"POST /api/v1/sovereigns/{id}/test-runs/{namespace}/{name}/approvals,"+
		"POST /api/v1/sovereigns/{id}/test-runs/{namespace}/{name}/cancellation,"+
		"POST /api/v1/sovereigns/{id}/test-scopes/{namespace}/{name}/kill" {
		t.Errorf("routes = %v", routes)
	}
	f := realCache(t, map[string][]string{"alpha": {"u"}})
	rt = RegisterRuns(chi.NewRouter(), nil, func() *k8scache.Factory { return f }, env, nil)
	if got := rt.Clusters(); !slices.Equal(got, []string{"alpha"}) {
		t.Errorf("Clusters = %v, want [alpha]", got)
	}
	if !rt.Synced("alpha", VirtualMachineKind) || rt.Synced("beta", VirtualMachineKind) || rt.Synced("alpha", k8scache.KindMachine) {
		t.Errorf("Synced = %v, want only alpha's %s", f.Synced(), VirtualMachineKind)
	}
	if items, err := rt.List("alpha", VirtualMachineKind); err != nil || len(items) != 1 {
		t.Errorf("List = %d items, %v, want 1 and no error", len(items), err)
	}
	if _, err := rt.Dynamic("alpha"); err != nil {
		t.Errorf("Dynamic(alpha) = %v", err)
	}
	if _, err := rt.Dynamic("beta"); err == nil {
		t.Error("Dynamic(beta) answered for a cluster the cache does not hold")
	}

	// The bus given is the one the registered routes record each write on.
	rec := &prRecorder{}
	bus := audit.NewBus(audit.BusConfig{Publisher: rec})
	r = chi.NewRouter()
	rt = RegisterRuns(r, nil, func() *k8scache.Factory { return nil }, env, bus)
	if rt.Bus != bus {
		t.Fatalf("Bus = %v, want the bus given", rt.Bus)
	}
	fx := prNew()
	rt.Clusters, rt.List, rt.Synced, rt.Dynamic, rt.Now, rt.FQDN = fx.rt.Clusters, fx.rt.List, fx.rt.Synced, fx.rt.Dynamic, fx.rt.Now, ""
	fx.h = r
	status, got := fx.do(t, "owner", prOwner, prBase+"/shop/r-wait/cancellation", "")
	prCheck(t, "a cancellation through the registered route", status, got, 200, "", fx.writes(), 1)
	prOperation(t, rec.events, "cancel machineruns shop/r-wait", prOwner, "ok")
	if len(fx.pub.events) != 0 {
		t.Errorf("the write was recorded on another bus: %+v", fx.pub.events)
	}
}
