package routes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/operations"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/modelkeys"
)

const (
	enPath     = "/api/v1/sovereigns/alpha/machines/shop/vm-a/enrolment"
	enPassword = "correct horse:battery staple"
	enEntry    = "machine-ops/sa/mr-shop/enrol-vm-a/e1"
)

// enAt is version v of the entry at path, as the fake vault names it.
func enAt(path string, v int64) string { return path + "@" + strconv.FormatInt(v, 10) }

var enV1, enV2 = enAt(enEntry, 1), enAt(enEntry, 2)

// enBody is an enrolment request of the account admin with enPassword.
func enBody(namespace, policy string) string {
	b, _ := json.Marshal(EnrolRequest{Namespace: namespace, Policy: policy, Username: "admin", Password: enPassword})
	return string(b)
}

// enVault is OpenBao as the route sees it: the newest version of each entry,
// the versions that still hold a credential, each write and destroy it was
// asked for, and the error each answers. A write with lands set is applied and
// still answers writeErr: its answer was lost.
type enVault struct {
	current                      map[string]int64
	held                         map[string]map[string]string
	writes, destroys             []string
	bounded                      []bool
	curErr, writeErr, destroyErr error
	lands                        bool
	beforeWrite, afterWrite      func()
}

func newEnVault() *enVault {
	return &enVault{current: map[string]int64{}, held: map[string]map[string]string{}}
}

// put makes version v the newest of the entry at path, holding a credential or not.
func (v *enVault) put(path string, version int64, holds bool) {
	v.current[path] = version
	if holds {
		v.held[enAt(path, version)] = map[string]string{"username": "earlier", "password": "earlier"}
	}
}

func (v *enVault) Current(ctx context.Context, path string) (int64, bool, error) {
	if v.curErr != nil {
		return 0, false, v.curErr
	}
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	n := v.current[path]
	_, held := v.held[enAt(path, n)]
	return n, held, nil
}

func (v *enVault) Write(ctx context.Context, path string, cas int64, data map[string]string) error {
	if v.beforeWrite != nil {
		v.beforeWrite()
	}
	v.writes = append(v.writes, enAt(path, cas+1))
	if err := ctx.Err(); err != nil {
		return err
	}
	if v.current[path] != cas {
		return modelkeys.ErrExists
	}
	if v.writeErr == nil || v.lands {
		v.current[path] = cas + 1
		v.held[enAt(path, cas+1)] = maps.Clone(data)
	}
	if v.afterWrite != nil {
		v.afterWrite()
	}
	if v.writeErr != nil {
		return v.writeErr
	}
	return ctx.Err()
}

// Destroy records whether its context carries a deadline and, as OpenBao's client
// does, fails on a context that is over.
func (v *enVault) Destroy(ctx context.Context, path string, version int64) error {
	_, bounded := ctx.Deadline()
	v.destroys = append(v.destroys, enAt(path, version))
	v.bounded = append(v.bounded, bounded)
	if v.destroyErr != nil {
		return v.destroyErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	delete(v.held, enAt(path, version))
	return nil
}

// heldVersions are the versions that hold a credential, in order.
func (v *enVault) heldVersions() []string {
	return slices.Sorted(maps.Keys(v.held))
}

type enFix struct {
	*prFix
	e   *Enrol
	v   *enVault
	log *bytes.Buffer
}

func enNew() *enFix {
	f := prNew()
	v := newEnVault()
	router := chi.NewRouter()
	e := RegisterEnrol(router, f.rt, v)
	f.h = router
	buf := &bytes.Buffer{}
	f.rt.Log = slog.New(slog.NewTextHandler(buf, nil))
	return &enFix{prFix: f, e: e, v: v, log: buf}
}

type enReply struct {
	EnrolAnswer
	Error  string `json:"error"`
	Detail string `json:"detail"`
}

func (f *enFix) do(t *testing.T, tier, path, body string) (int, enReply, string) {
	t.Helper()
	return f.send(t, context.Background(), tier, path, body)
}

// send is do on a request whose context is ctx: a test cancels it to leave mid-request.
func (f *enFix) send(t *testing.T, ctx context.Context, tier, path, body string) (int, enReply, string) {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if tier != "" {
		ctx = context.WithValue(ctx, auth.ClaimsKey, &auth.Claims{Tier: tier, Email: prOwner})
	}
	r = r.WithContext(ctx)
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	var a enReply
	if err := json.Unmarshal(w.Body.Bytes(), &a); err != nil {
		t.Fatalf("the answer %d is not JSON: %s", w.Code, w.Body.String())
	}
	return w.Code, a, w.Body.String()
}

// machine adds a Machine in namespace ns to the cache, as prMachine makes it
// and then changed by edit.
func (f *enFix) machine(ns, name string, edit func(spec, status map[string]any)) {
	u := prMachine(ns, name, "canary", v1alpha1.PhaseActive)
	if edit != nil {
		spec, _ := u.Object["spec"].(map[string]any)
		status, _ := u.Object["status"].(map[string]any)
		edit(spec, status)
	}
	f.cache[k8scache.KindMachine] = append(f.cache[k8scache.KindMachine], u)
}

// run adds to the cluster a run of kind for target in namespace ns, in phase
// (none when phase is ""), with spec changed by edit.
func (f *enFix) run(t *testing.T, ns, name, kind, target, phase string, edit func(spec map[string]any)) {
	t.Helper()
	spec := map[string]any{"kind": kind, "policyRef": map[string]any{"kind": "ScanPolicy", "name": "discovery"}, "targets": []any{target}, "requestedBy": prOwner, "credentialVersion": int64(1)}
	if edit != nil {
		edit(spec)
	}
	status := map[string]any{}
	if phase != "" {
		status["phase"] = phase
	}
	if err := f.dyn.Tracker().Add(prObj("MachineRun", ns, name, nil, spec, status)); err != nil {
		t.Fatal(err)
	}
}

// created is the object of each create the route sent to the cluster.
func (f *enFix) created() []*unstructured.Unstructured {
	var out []*unstructured.Unstructured
	for _, a := range f.dyn.Actions() {
		if c, ok := a.(k8stesting.CreateAction); ok {
			if u, ok := c.GetObject().(*unstructured.Unstructured); ok {
				out = append(out, u)
			}
		}
	}
	return out
}

// lists counts the lists the route sent to the cluster.
func (f *enFix) lists() int {
	n := 0
	for _, a := range f.dyn.Actions() {
		if a.GetVerb() == "list" {
			n++
		}
	}
	return n
}

// createdVersion is the credential version of the one run the route made.
func (f *enFix) createdVersion(t *testing.T) int64 {
	t.Helper()
	objs := f.created()
	if len(objs) != 1 {
		t.Fatalf("%d creates, want 1", len(objs))
	}
	run, err := v1alpha1.MachineRunFromUnstructured(objs[0])
	if err != nil {
		t.Fatal(err)
	}
	return run.Spec.CredentialVersion
}

var enRunName = regexp.MustCompile(`^enrol-[0-9a-f]{16}$`)

// TestEnrolGate: only a sovereign-admin of tier admin or owner enrols, and
// nothing is stored before the cache and the cluster answer.
func TestEnrolGate(t *testing.T) {
	for _, c := range []struct {
		name, tier string
		edit       func(*enFix)
		status     int
		code       string
	}{
		{"no session", "", nil, 401, "unauthorized"},
		{"a member", "member", nil, 403, "forbidden"},
		{"an admin", "admin", nil, 201, ""},
		{"an owner", "owner", nil, 201, ""},
		{"no cluster in the cache", "owner", func(f *enFix) { f.rt.Clusters = func() []string { return nil } }, 503, "cache-unavailable"},
		{"the kind not served", "owner", func(f *enFix) { delete(f.cache, k8scache.KindMachine) }, 404, "machines-not-installed"},
		{"the cache not synced", "owner", func(f *enFix) { f.rt.Synced = func(_, _ string) bool { return false } }, 503, "cache-not-synced"},
		{"the cluster unreachable", "owner", func(f *enFix) {
			f.rt.Dynamic = func(string) (dynamic.Interface, error) { return nil, errors.New("dial refused") }
		}, 503, "cluster-unavailable"},
	} {
		f := enNew()
		if c.edit != nil {
			c.edit(f)
		}
		status, got, _ := f.do(t, c.tier, enPath, enBody("shop", "discovery"))
		want := 0
		if c.status == 201 {
			want = 1
		}
		if status != c.status || got.Error != c.code || f.writes() != want || len(f.v.writes) != want {
			t.Errorf("%s: got %d %q with %d writes and %d stores, want %d %q with %d", c.name, status, got.Error, f.writes(), len(f.v.writes), c.status, c.code, want)
		}
	}
}

// TestEnrolStoresTheCredentialInOpenBaoOnly: the credential goes to the
// machine's enrolment path in OpenBao as its first version, the run names the
// machine, the policy and that version and holds no part of the credential, and
// the intent is recorded first.
func TestEnrolStoresTheCredentialInOpenBaoOnly(t *testing.T) {
	for _, ns := range []string{"shop", operations.PlatformNamespace} {
		f := enNew()
		status, got, raw := f.do(t, "owner", enPath, enBody(ns, "discovery"))
		if status != 201 || got.Namespace != ns || !enRunName.MatchString(got.Name) || got.Machine != "shop/vm-a" {
			t.Fatalf("policy in %s: answer %d %s", ns, status, raw)
		}
		if want := map[string]map[string]string{enV1: {"username": "admin", "password": enPassword}}; !maps.EqualFunc(f.v.held, want, maps.Equal) || len(f.v.destroys) != 0 {
			t.Errorf("policy in %s: OpenBao holds %v and destroyed %v", ns, f.v.held, f.v.destroys)
		}
		if enEntry != runner.EnrolSecret(runner.Ref{Namespace: "shop", Name: "vm-a"}) {
			t.Errorf("the route stores at %s, the runner reads %s", enEntry, runner.EnrolSecret(runner.Ref{Namespace: "shop", Name: "vm-a"}))
		}
		objs := f.created()
		if len(objs) != 1 {
			t.Fatalf("policy in %s: %d creates", ns, len(objs))
		}
		run, err := v1alpha1.MachineRunFromUnstructured(objs[0])
		if err != nil {
			t.Fatal(err)
		}
		want := v1alpha1.MachineRunSpec{Kind: v1alpha1.RunKindEnrol, PolicyRef: v1alpha1.PolicyRef{Kind: "ScanPolicy", Name: "discovery"}, Targets: []string{"shop/vm-a"}, RequestedBy: prOwner, CredentialVersion: 1}
		if run.Namespace != ns || run.Name != got.Name || run.Spec.Kind != want.Kind || run.Spec.PolicyRef != want.PolicyRef ||
			!slices.Equal(run.Spec.Targets, want.Targets) || run.Spec.RequestedBy != want.RequestedBy || run.Spec.Reason != "" || run.Spec.Ring != "" ||
			run.Spec.CredentialVersion != want.CredentialVersion {
			t.Errorf("policy in %s: run %s/%s %+v, want %+v", ns, run.Namespace, run.Name, run.Spec, want)
		}
		if _, found := objs[0].Object["status"]; found {
			t.Errorf("policy in %s: the run was created with a status", ns)
		}
		written, _ := json.Marshal(objs[0].Object)
		for _, part := range []string{enPassword, "admin", "username", "password"} {
			if strings.Contains(string(written), part) || strings.Contains(raw, part) || strings.Contains(f.log.String(), part) {
				t.Errorf("policy in %s: %q is in the run, the answer or the log", ns, part)
			}
		}
		if f.lists() != 2 {
			t.Errorf("policy in %s: %d lists of the runs, want those of shop and %s", ns, f.lists(), operations.PlatformNamespace)
		}
		prOperation(t, f.pub.events, "enrol machineruns "+ns+"/"+got.Name+" for shop/vm-a", prOwner, "ok")
	}
}

// TestEnrolRefusals: a request the route refuses stores nothing, writes
// nothing and records nothing; a machine of another namespace named under this
// one answers exactly as one that does not exist.
func TestEnrolRefusals(t *testing.T) {
	long := func(n int) string { return strings.Repeat("a", n) }
	body := func(user, password string) string {
		b, _ := json.Marshal(EnrolRequest{Namespace: "shop", Policy: "discovery", Username: user, Password: password})
		return string(b)
	}
	base := "/api/v1/sovereigns/alpha/machines/"
	for _, c := range []struct {
		name, path, body string
		edit             func(*enFix)
		status           int
		code             string
	}{
		{"not JSON", enPath, `{"namespace":`, nil, 400, "invalid-body"},
		{"a field it does not know", enPath, strings.TrimSuffix(enBody("shop", "discovery"), "}") + `,"keep":true}`, nil, 400, "invalid-body"},
		{"two values", enPath, enBody("shop", "discovery") + "{}", nil, 400, "invalid-body"},
		{"a namespace that is not a name", enPath, enBody("Shop", "discovery"), nil, 400, "invalid-body"},
		{"no policy", enPath, enBody("shop", ""), nil, 400, "invalid-body"},
		{"no username", enPath, body("", "pw"), nil, 400, "invalid-body"},
		{"a username with a space", enPath, body("ad min", "pw"), nil, 400, "invalid-body"},
		{"a username with a colon", enPath, body("ad:min", "pw"), nil, 400, "invalid-body"},
		{"a username with a delete", enPath, body("ad\x7fmin", "pw"), nil, 400, "invalid-body"},
		{"a username of 65", enPath, body(long(65), "pw"), nil, 400, "invalid-body"},
		{"a username of 64", enPath, body(long(64), "pw"), nil, 201, ""},
		{"no password", enPath, body("admin", ""), nil, 400, "invalid-body"},
		{"a password with a line break", enPath, body("admin", "pw\nnext"), nil, 400, "invalid-body"},
		{"a password with a return", enPath, body("admin", "pw\rnext"), nil, 400, "invalid-body"},
		{"a password with a NUL", enPath, body("admin", "pw\x00"), nil, 400, "invalid-body"},
		{"a password of 1025", enPath, body("admin", long(1025)), nil, 400, "invalid-body"},
		{"a password of 1024", enPath, body("admin", long(1024)), nil, 201, ""},
		{"a namespace in the path that is not a name", base + "Shop/vm-a/enrolment", enBody("shop", "discovery"), nil, 404, "machine-not-found"},
		{"a machine name that is not a name", base + "shop/vm_a/enrolment", enBody("shop", "discovery"), nil, 404, "machine-not-found"},
		{"an unknown machine", base + "shop/vm-x/enrolment", enBody("shop", "discovery"), nil, 404, "machine-not-found"},
		{"a machine that does not read", enPath, enBody("shop", "discovery"), func(f *enFix) {
			f.cache[k8scache.KindMachine] = nil
			f.machine("shop", "vm-a", func(_, st map[string]any) { st["phase"] = int64(5) })
		}, 422, "machine-invalid"},
		{"host keys pinned", enPath, enBody("shop", "discovery"), func(f *enFix) {
			f.cache[k8scache.KindMachine] = nil
			f.machine("shop", "vm-a", func(_, st map[string]any) {
				st["hostKeys"] = []any{map[string]any{"type": "ssh-ed25519", "sha256": "SHA256:x", "pinnedAt": "2026-12-16T09:00:00Z"}}
			})
		}, 409, "already-enrolled"},
		{"a fingerprint pinned", enPath, enBody("shop", "discovery"), func(f *enFix) {
			f.cache[k8scache.KindMachine] = nil
			f.machine("shop", "vm-a", func(_, st map[string]any) { st["pinnedFingerprint"] = map[string]any{} })
		}, 409, "already-enrolled"},
		{"not active", base + "shop/vm-c/enrolment", enBody("shop", "discovery"), nil, 409, "not-eligible"},
		{"a node", enPath, enBody("shop", "discovery"), func(f *enFix) {
			f.cache[k8scache.KindMachine] = nil
			f.machine("shop", "vm-a", func(sp, _ map[string]any) { sp["class"] = v1alpha1.ClassNode })
		}, 409, "not-eligible"},
		{"no address", enPath, enBody("shop", "discovery"), func(f *enFix) {
			f.cache[k8scache.KindMachine] = nil
			f.machine("shop", "vm-a", func(_, st map[string]any) { delete(st, "primaryAddress") })
		}, 409, "not-eligible"},
		{"quarantined", enPath, enBody("shop", "discovery"), func(f *enFix) {
			f.cache[k8scache.KindMachine] = nil
			f.machine("shop", "vm-a", func(_, st map[string]any) {
				st["conditions"] = []any{map[string]any{"type": "Quarantined", "status": "True", "reason": "x", "message": "x", "lastTransitionTime": "2026-12-16T09:00:00Z"}}
			})
		}, 409, "not-eligible"},
		{"a namespace whose login is the nodes'", base + "node/vm-a/enrolment", enBody("node", "discovery"), func(f *enFix) { f.machine("node", "vm-a", nil) }, 409, "not-eligible"},
		{"a policy of another namespace", enPath, enBody("other", "discovery"), nil, 422, "policy-out-of-reach"},
		{"no OpenBao", enPath, enBody("shop", "discovery"), func(f *enFix) { f.e.Vault = nil }, 503, "openbao-unavailable"},
	} {
		f := enNew()
		if c.edit != nil {
			c.edit(f)
		}
		status, got, raw := f.do(t, "owner", c.path, c.body)
		want := 0
		if c.status == 201 {
			want = 1
		}
		if status != c.status || got.Error != c.code || f.writes() != want || len(f.v.writes) != want || len(f.pub.events) != 2*want {
			t.Errorf("%s: got %d %q with %d writes, %d stores and %d events, want %d %q with %d", c.name, status, got.Error, f.writes(), len(f.v.writes), len(f.pub.events), c.status, c.code, want)
		}
		if strings.Contains(raw, enPassword) || strings.Contains(raw, "pw") {
			t.Errorf("%s: the answer shows the password: %s", c.name, raw)
		}
	}
	// vm-x is a machine of the namespace other: named under shop it answers
	// exactly as a machine that exists nowhere.
	f := enNew()
	s1, a1, _ := f.do(t, "owner", base+"shop/vm-x/enrolment", enBody("shop", "discovery"))
	s2, a2, _ := f.do(t, "owner", base+"shop/vm-z/enrolment", enBody("shop", "discovery"))
	if s1 != s2 || a1.Error != a2.Error || strings.ReplaceAll(a1.Detail, "vm-x", "vm-z") != a2.Detail {
		t.Errorf("another namespace's machine answers %d %+v, an unknown one %d %+v", s1, a1, s2, a2)
	}
}

// TestEnrolWaitsForALiveRun: while an enrol run of the machine has not ended, in
// the machine's namespace or the platform's, the route answers 409 and touches
// neither OpenBao nor the cluster; a run that ended, a run of another machine and
// a run of another kind hold no credential, so the version OpenBao still holds is
// destroyed and the enrolment proceeds with the next one.
func TestEnrolWaitsForALiveRun(t *testing.T) {
	for _, c := range []struct {
		name, ns, kind, target, phase string
		live                          bool
	}{
		{"a run not started", "shop", v1alpha1.RunKindEnrol, "shop/vm-a", "", true},
		{"a pending run of the platform namespace", operations.PlatformNamespace, v1alpha1.RunKindEnrol, "shop/vm-a", v1alpha1.RunPending, true},
		{"a running run", "shop", v1alpha1.RunKindEnrol, "shop/vm-a", v1alpha1.RunRunning, true},
		{"a failed run", "shop", v1alpha1.RunKindEnrol, "shop/vm-a", v1alpha1.RunFailed, false},
		{"a cancelled run of the platform namespace", operations.PlatformNamespace, v1alpha1.RunKindEnrol, "shop/vm-a", v1alpha1.RunCancelled, false},
		{"a run of another machine", "shop", v1alpha1.RunKindEnrol, "shop/vm-b", "", false},
		{"a facts run of the machine", "shop", v1alpha1.RunKindFacts, "shop/vm-a", "", false},
	} {
		f := enNew()
		f.v.put(enEntry, 1, true)
		f.run(t, c.ns, "enrol-earlier", c.kind, c.target, c.phase, nil)
		status, got, raw := f.do(t, "owner", enPath, enBody("shop", "discovery"))
		if c.live {
			if status != 409 || got.Error != "enrolment-in-progress" || !strings.Contains(got.Detail, c.ns+"/enrol-earlier") ||
				f.writes() != 0 || len(f.v.writes) != 0 || len(f.v.destroys) != 0 || len(f.pub.events) != 0 ||
				!slices.Equal(f.v.heldVersions(), []string{enV1}) {
				t.Errorf("%s: %d %s, %d cluster writes, OpenBao writes %v and destroys %v, %d events", c.name, status, raw, f.writes(), f.v.writes, f.v.destroys, len(f.pub.events))
			}
			continue
		}
		if status != 201 || !slices.Equal(f.v.destroys, []string{enV1}) || !slices.Equal(f.v.writes, []string{enV2}) ||
			!slices.Equal(f.v.heldVersions(), []string{enV2}) || f.createdVersion(t) != 2 {
			t.Errorf("%s: %d %s, OpenBao destroyed %v, wrote %v, holds %v", c.name, status, raw, f.v.destroys, f.v.writes, f.v.heldVersions())
		}
	}

	// A machine of the platform namespace has its runs listed once.
	f := enNew()
	f.machine(operations.PlatformNamespace, "vm-p", nil)
	path := "/api/v1/sovereigns/alpha/machines/" + operations.PlatformNamespace + "/vm-p/enrolment"
	if status, _, raw := f.do(t, "owner", path, enBody(operations.PlatformNamespace, "discovery")); status != 201 || f.lists() != 1 {
		t.Errorf("a machine of %s: %d %s after %d lists", operations.PlatformNamespace, status, raw, f.lists())
	}

	// A list the cluster refuses and a run that does not read answer as such,
	// with OpenBao untouched and nothing recorded.
	gr := v1alpha1.GroupVersion.WithResource("machineruns").GroupResource()
	for _, c := range []struct {
		name   string
		edit   func(*testing.T, *enFix)
		status int
		code   string
	}{
		{"the list forbidden", func(_ *testing.T, f *enFix) {
			f.dyn.PrependReactor("list", "machineruns", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, apierrors.NewForbidden(gr, "", errors.New("no verb"))
			})
		}, 403, "cluster-forbidden"},
		{"the list failed", func(_ *testing.T, f *enFix) {
			f.dyn.PrependReactor("list", "machineruns", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, errors.New("connection reset")
			})
		}, 502, "cluster-failed"},
		{"a run that does not read", func(t *testing.T, f *enFix) {
			f.run(t, operations.PlatformNamespace, "enrol-garbled", v1alpha1.RunKindEnrol, "shop/vm-a", "", func(sp map[string]any) { sp["targets"] = "shop/vm-a" })
		}, 422, "run-invalid"},
	} {
		f := enNew()
		f.v.put(enEntry, 1, true)
		c.edit(t, f)
		status, got, raw := f.do(t, "owner", enPath, enBody("shop", "discovery"))
		if status != c.status || got.Error != c.code || f.writes() != 0 || len(f.v.writes) != 0 || len(f.v.destroys) != 0 || len(f.pub.events) != 0 {
			t.Errorf("%s: %d %s, %d cluster writes, OpenBao writes %v and destroys %v, %d events", c.name, status, raw, f.writes(), f.v.writes, f.v.destroys, len(f.pub.events))
		}
	}
}

// TestEnrolRecoversFromALostAnswer: a write OpenBao applied whose answer was lost
// is destroyed at once; when that destroy fails too, the next enrolment finds the
// credential no run holds, destroys it and proceeds. Either way the next request
// makes its run with the next version, and OpenBao holds that one alone.
func TestEnrolRecoversFromALostAnswer(t *testing.T) {
	for _, destroyFails := range []bool{false, true} {
		f := enNew()
		f.v.lands = true
		f.v.writeErr = errors.New("openbao: write of mounted/" + enEntry + ": unexpected EOF")
		if destroyFails {
			f.v.destroyErr = errors.New("openbao: destroy: status 503")
		}
		status, got, raw := f.do(t, "owner", enPath, enBody("shop", "discovery"))
		wantHeld := []string{}
		if destroyFails {
			wantHeld = []string{enV1}
		}
		if status != 503 || got.Error != "openbao-unavailable" || f.writes() != 0 || !slices.Equal(f.v.destroys, []string{enV1}) ||
			!slices.Equal(f.v.heldVersions(), wantHeld) || strings.Contains(raw, enPassword) {
			t.Errorf("answer lost (destroy fails %v): %d %s, %d cluster writes, destroyed %v, holds %v", destroyFails, status, raw, f.writes(), f.v.destroys, f.v.heldVersions())
		}
		if logged := f.log.String(); destroyFails != strings.Contains(logged, "was not erased") || strings.Contains(logged, enPassword) {
			t.Errorf("answer lost (destroy fails %v): log %q", destroyFails, logged)
		}
		if len(f.pub.events) != 2 || f.pub.events[1].Result != "error" {
			t.Errorf("answer lost (destroy fails %v): the audit result does not record the error: %+v", destroyFails, f.pub.events)
		}

		f.v.writeErr, f.v.destroyErr = nil, nil
		f.rt.Now = func() time.Time { return prNow.Add(time.Second) }
		status, _, raw = f.do(t, "owner", enPath, enBody("shop", "discovery"))
		wantDestroys := []string{enV1}
		if destroyFails {
			wantDestroys = []string{enV1, enV1}
		}
		if status != 201 || f.createdVersion(t) != 2 || !slices.Equal(f.v.writes, []string{enV1, enV2}) ||
			!slices.Equal(f.v.destroys, wantDestroys) || !slices.Equal(f.v.heldVersions(), []string{enV2}) {
			t.Errorf("the next request (destroy failed %v): %d %s, wrote %v, destroyed %v, holds %v", destroyFails, status, raw, f.v.writes, f.v.destroys, f.v.heldVersions())
		}
	}
}

// TestEnrolErasesWhenTheClientLeaves: a client that leaves while the credential is
// written or while the run is made does not stop the destroy of the version
// written, which runs on a context of its own with a deadline.
func TestEnrolErasesWhenTheClientLeaves(t *testing.T) {
	for _, during := range []string{"the write", "the create"} {
		f := enNew()
		ctx, cancel := context.WithCancel(context.Background())
		if during == "the write" {
			f.v.afterWrite = cancel
		} else {
			f.dyn.PrependReactor("create", "machineruns", func(k8stesting.Action) (bool, runtime.Object, error) {
				cancel()
				return true, nil, context.Canceled
			})
		}
		status, _, raw := f.send(t, ctx, "owner", enPath, enBody("shop", "discovery"))
		cancel()
		if status == 201 || !slices.Equal(f.v.writes, []string{enV1}) || !slices.Equal(f.v.destroys, []string{enV1}) ||
			!slices.Equal(f.v.bounded, []bool{true}) || len(f.v.heldVersions()) != 0 || strings.Contains(f.log.String(), "was not erased") {
			t.Errorf("the client leaves during %s: %d %s, wrote %v, destroyed %v (deadline %v), holds %v", during, status, raw, f.v.writes, f.v.destroys, f.v.bounded, f.v.heldVersions())
		}
	}
}

// TestEnrolLeavesNoCredentialBehind: without the audit stream or a readable entry
// nothing is stored or destroyed; a credential another enrolment wrote since the
// read is neither replaced nor destroyed; a write that fails and a run the cluster
// refuses have their version destroyed, and the answer is the cluster's.
func TestEnrolLeavesNoCredentialBehind(t *testing.T) {
	f := enNew()
	f.v.put(enEntry, 1, true)
	f.pub.err = errors.New("no responders")
	status, got, _ := f.do(t, "owner", enPath, enBody("shop", "discovery"))
	if status != 503 || got.Error != "audit-unavailable" || len(f.v.writes) != 0 || len(f.v.destroys) != 0 || f.writes() != 0 {
		t.Errorf("without the audit stream: %d %q, OpenBao writes %v and destroys %v, %d cluster writes", status, got.Error, f.v.writes, f.v.destroys, f.writes())
	}

	f = enNew()
	f.v.curErr = errors.New("openbao: read metadata: status 403")
	status, got, _ = f.do(t, "owner", enPath, enBody("shop", "discovery"))
	if status != 503 || got.Error != "openbao-unavailable" || len(f.v.writes) != 0 || len(f.v.destroys) != 0 || f.writes() != 0 || len(f.pub.events) != 0 {
		t.Errorf("the entry unreadable: %d %q, OpenBao writes %v and destroys %v, %d cluster writes, %d events", status, got.Error, f.v.writes, f.v.destroys, f.writes(), len(f.pub.events))
	}

	for _, c := range []struct {
		name         string
		edit         func(*enFix)
		status       int
		code         string
		writes, held []string
		destroys     []string
	}{
		{"the credential no run holds is not destroyed", func(f *enFix) {
			f.v.put(enEntry, 1, true)
			f.v.destroyErr = errors.New("openbao: destroy: status 503")
		}, 503, "openbao-unavailable", nil, []string{enV1}, []string{enV1}},
		{"another enrolment wrote since the read", func(f *enFix) {
			f.v.beforeWrite = func() { f.v.put(enEntry, 1, true) }
		}, 409, "enrolment-in-progress", []string{enV1}, []string{enV1}, nil},
		{"the write refused", func(f *enFix) {
			f.v.writeErr = errors.New("openbao: write: status 403")
		}, 503, "openbao-unavailable", []string{enV1}, []string{}, []string{enV1}},
	} {
		f := enNew()
		c.edit(f)
		status, got, raw := f.do(t, "owner", enPath, enBody("shop", "discovery"))
		if status != c.status || got.Error != c.code || f.writes() != 0 || !slices.Equal(f.v.writes, c.writes) ||
			!slices.Equal(f.v.destroys, c.destroys) || !slices.Equal(f.v.heldVersions(), c.held) || strings.Contains(raw, enPassword) {
			t.Errorf("%s: %d %s, %d cluster writes, OpenBao wrote %v, destroyed %v, holds %v", c.name, status, raw, f.writes(), f.v.writes, f.v.destroys, f.v.heldVersions())
		}
		if len(f.pub.events) != 2 || f.pub.events[1].Result != "error" {
			t.Errorf("%s: the audit result does not record the error: %+v", c.name, f.pub.events)
		}
	}

	gr := v1alpha1.GroupVersion.WithResource("machineruns").GroupResource()
	for _, c := range []struct {
		err    error
		status int
		code   string
	}{
		{apierrors.NewAlreadyExists(gr, "x"), 409, "run-exists"},
		{apierrors.NewForbidden(gr, "x", errors.New("no verb")), 403, "cluster-forbidden"},
		{errors.New("connection reset"), 502, "cluster-failed"},
	} {
		for _, eraseFails := range []bool{false, true} {
			f := enNew()
			if eraseFails {
				f.v.destroyErr = errors.New("openbao: destroy: status 503")
			}
			f.dyn.PrependReactor("create", "machineruns", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, c.err })
			status, got, raw := f.do(t, "owner", enPath, enBody("shop", "discovery"))
			if status != c.status || got.Error != c.code || !slices.Equal(f.v.destroys, []string{enV1}) || !slices.Equal(f.v.bounded, []bool{true}) || strings.Contains(raw, enPassword) {
				t.Errorf("create refused %s (erase fails %v): %d %s, destroyed %v", c.code, eraseFails, status, raw, f.v.destroys)
			}
			if !eraseFails && len(f.v.held) != 0 {
				t.Errorf("create refused %s: OpenBao still holds %v", c.code, f.v.heldVersions())
			}
			logged := f.log.String()
			if eraseFails != strings.Contains(logged, "was not erased") || strings.Contains(logged, enPassword) || strings.Contains(logged, "admin") {
				t.Errorf("create refused %s (erase fails %v): log %q", c.code, eraseFails, logged)
			}
			if eraseFails && (!strings.Contains(logged, "machine=shop/vm-a") || !strings.Contains(logged, "version=1")) {
				t.Errorf("create refused %s: the log does not name the machine and the version: %q", c.code, logged)
			}
			if len(f.pub.events) != 2 || f.pub.events[1].Result != "error" {
				t.Errorf("create refused %s: the audit result does not record the error: %+v", c.code, f.pub.events)
			}
		}
	}
}

// TestEnrolNamesEachRequestApart: two requests of one machine at two instants
// make two names; the name depends on the policy, the target and the actor.
func TestEnrolNamesEachRequestApart(t *testing.T) {
	in := &EnrolRequest{Namespace: "shop", Policy: "discovery"}
	base := enrolName(in, "shop/vm-a", prOwner, prNow)
	other := &EnrolRequest{Namespace: "shop", Policy: "weekly"}
	platform := &EnrolRequest{Namespace: operations.PlatformNamespace, Policy: "discovery"}
	for name, got := range map[string]string{
		"a later instant":     enrolName(in, "shop/vm-a", prOwner, prNow.Add(1)),
		"another policy":      enrolName(other, "shop/vm-a", prOwner, prNow),
		"another namespace":   enrolName(platform, "shop/vm-a", prOwner, prNow),
		"another machine":     enrolName(in, "shop/vm-b", prOwner, prNow),
		"another actor":       enrolName(in, "shop/vm-a", prApprover, prNow),
		"the password is not": enrolName(&EnrolRequest{Namespace: "shop", Policy: "discovery", Password: "x"}, "shop/vm-a", prOwner, prNow),
	} {
		if name == "the password is not" {
			if got != base {
				t.Errorf("the name depends on the password: %s, %s", got, base)
			}
			continue
		}
		if got == base || !enRunName.MatchString(got) {
			t.Errorf("%s: %s against %s", name, got, base)
		}
	}
}

// TestRegisterEnrol holds what RegisterEnrol wires: the one route, the run
// routes' gate and the vault given.
func TestRegisterEnrol(t *testing.T) {
	r := chi.NewRouter()
	rt := &Runs{}
	v := newEnVault()
	e := RegisterEnrol(r, rt, v)
	if e.Runs != rt || e.Vault != v {
		t.Errorf("Enrol = %+v, want the runs and the vault given", e)
	}
	var routes []string
	_ = chi.Walk(r, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		routes = append(routes, method+" "+route)
		return nil
	})
	if !slices.Equal(routes, []string{"POST /api/v1/sovereigns/{id}/machines/{namespace}/{name}/enrolment"}) {
		t.Errorf("routes = %v", routes)
	}
	// The route mounted is the enrolment: without a session it answers 401.
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, enPath, strings.NewReader("{}")))
	if w.Code != http.StatusUnauthorized {
		t.Errorf("the mounted route answers %d without a session", w.Code)
	}
}

// TestEnrolRouteRunnerAndControllerShareOnePath: the route writes the
// credential, the runner of the run the route made reads it and the controller
// destroys it once that run is over, all three at runner.EnrolSecret of the
// machine: the subtree of the service account mr-<namespace> of the runs of the
// machine's namespace, which only that account reads.
func TestEnrolRouteRunnerAndControllerShareOnePath(t *testing.T) {
	const want = "machine-ops/sa/mr-shop/enrol-vm-a/e1"
	if got := runner.EnrolSecret(runner.Ref{Namespace: "shop", Name: "vm-a"}); got != want {
		t.Fatalf("the credential of shop/vm-a is at %s, want %s", got, want)
	}

	// The route stores the credential and makes the run.
	f := enNew()
	if status, _, raw := f.do(t, "owner", enPath, enBody("shop", "discovery")); status != 201 {
		t.Fatalf("the enrolment answered %d %s", status, raw)
	}
	objs := f.created()
	if len(objs) != 1 || len(f.v.writes) != 1 {
		t.Fatalf("%d runs made and writes %v, want one of each", len(objs), f.v.writes)
	}
	run, err := v1alpha1.MachineRunFromUnstructured(objs[0])
	if err != nil {
		t.Fatal(err)
	}
	stored := enAt(want, run.Spec.CredentialVersion)
	if f.v.writes[0] != stored || len(run.Spec.Targets) != 1 {
		t.Fatalf("the route wrote %v for the targets %v, want %s for one", f.v.writes, run.Spec.Targets, stored)
	}

	// The runner, started with the run's target and version, reads that version: it
	// finds the credential and goes on to the SSH CA key, which this OpenBao lacks,
	// so no machine is touched.
	held := maps.Clone(f.v.held)
	var mu sync.Mutex
	var reads []string
	bao := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, ok := strings.CutPrefix(r.URL.Path, "/v1/mounted/data/")
		switch {
		case r.URL.Path == "/v1/auth/kubernetes/login":
			_, _ = w.Write([]byte(`{"auth":{"client_token":"t"}}`))
		case ok && r.Method == http.MethodGet:
			at := path + "@" + r.URL.Query().Get("version")
			mu.Lock()
			reads = append(reads, at)
			mu.Unlock()
			data, found := held[at]
			if !found {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"data": data}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(bao.Close)
	target := run.Spec.Targets[0]
	cfg, err := runner.ParseArgs([]string{"--task=" + runner.TaskEnrol, "--mode=ssh", "--machine=" + target, "--run=" + run.Namespace + "/" + run.Name,
		"--address=127.0.0.1", "--evidence-endpoint=https://s3.example.test", "--evidence-region=us-east-1", "--evidence-bucket=machine-evidence",
		"--evidence-prefix=" + target + "/" + run.Name + "/", "--openbao-address=https://openbao.example.test",
		"--enrol-version=" + strconv.FormatInt(run.Spec.CredentialVersion, 10)})
	if err != nil {
		t.Fatal(err)
	}
	cfg.OpenBaoAddress = bao.URL
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("sa-jwt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	doc := runner.Run(context.Background(), cfg, runner.Env{WorkDir: t.TempDir(), TokenFile: token})
	mu.Lock()
	read := slices.Clone(reads)
	mu.Unlock()
	if !slices.Equal(read, []string{stored}) || !strings.Contains(doc.Message, "the SSH CA key was not read") {
		t.Errorf("the runner read %v and ended %s %q, want %s read and the SSH CA key missing", read, doc.Outcome, doc.Message, stored)
	}

	// The controller, once the run is over, destroys that version and only it.
	finished := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	u := objs[0].DeepCopy()
	u.SetNamespace(run.Namespace)
	if err := unstructured.SetNestedMap(u.Object, map[string]any{"phase": v1alpha1.RunSucceeded, "finishedAt": finished.Format(time.RFC3339)}, "status"); err != nil {
		t.Fatal(err)
	}
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(v1alpha1.MachineRunKind, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(v1alpha1.MachineRunKind.GroupVersion().WithKind(v1alpha1.MachineRunKind.Kind+"List"), &unstructured.UnstructuredList{})
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(u).Build()
	controller := &operations.RunReconciler{Client: c, Reader: c, Settings: operations.Settings{Retention: time.Hour}, Now: func() time.Time { return finished }, Eraser: f.v}
	if _, err := controller.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: run.Namespace, Name: run.Name}}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.v.destroys, []string{stored}) || len(f.v.held) != 0 {
		t.Errorf("the controller destroyed %v and OpenBao still holds %v, want %s destroyed and nothing held", f.v.destroys, f.v.heldVersions(), stored)
	}
}
