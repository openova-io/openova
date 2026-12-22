package inventory

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/source"
)

// hvKey is a hypervisor source in the platform's namespace, the only one the
// controller accepts it in.
var hvKey = types.NamespacedName{Namespace: ns, Name: "vsphere"}

func hypervisorSpec(provider string) map[string]interface{} {
	return map[string]interface{}{"type": "hypervisor", "hypervisor": map[string]interface{}{"provider": provider}}
}

// fakeMigration is the migration controller's internal route as a test server:
// it answers with code and body, or with the machines it holds.
type fakeMigration struct {
	mu       sync.Mutex
	machines []map[string]interface{}
	code     int
	body     string
	paths    []string
	auths    []string
}

func (f *fakeMigration) set(code int, body string, machines ...map[string]interface{}) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.code, f.body, f.machines = code, body, machines
}

func (f *fakeMigration) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paths = append(f.paths, r.URL.EscapedPath())
	f.auths = append(f.auths, r.Header.Get("Authorization"))
	if f.code != 0 && f.code != http.StatusOK {
		w.WriteHeader(f.code)
		_, _ = w.Write([]byte(f.body))
		return
	}
	list := f.machines
	if list == nil {
		list = []map[string]interface{}{}
	}
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"machines": list})
}

func vmOf(id string, on bool) map[string]interface{} {
	return map[string]interface{}{"id": id, "name": "name-" + id, "poweredOn": on, "guestFamily": "linux", "diskBytes": 1 << 30, "nics": 1}
}

// newHypervisorWorld is a sources world whose hypervisor sources call fake and
// read a token file; seen records the provider each source got.
func newHypervisorWorld(t *testing.T, spec map[string]interface{}) (*sourcesWorld, *fakeMigration, *[]string) {
	t.Helper()
	fake := &fakeMigration{}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	tok := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tok, []byte("projected-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	w := newSourcesWorld(t, nil, nil, machineSource(hvKey, spec))
	w.key = hvKey
	seen := &[]string{}
	w.r.hypervisorHook = func(h *source.Hypervisor) {
		*seen = append(*seen, h.Provider)
		h.BaseURL, h.TokenFile = srv.URL, tok
	}
	return w, fake, seen
}

func TestSourceForHypervisor(t *testing.T) {
	r := &Reconciler{}
	ms := &v1alpha1.MachineSource{ObjectMeta: metav1.ObjectMeta{Namespace: hvKey.Namespace, Name: hvKey.Name},
		Spec: v1alpha1.MachineSourceSpec{Type: "hypervisor", Hypervisor: &v1alpha1.HypervisorSource{Provider: "vcenter-a"}}}
	src, err := r.SourceFor(ms)
	if err != nil {
		t.Fatal(err)
	}
	h, ok := src.(*source.Hypervisor)
	if !ok {
		t.Fatalf("source %T, want *source.Hypervisor", src)
	}
	if h.Type() != v1alpha1.SourceTypeHypervisor || h.Provider != "vcenter-a" || h.BaseURL != "" || h.TokenFile != "" {
		t.Errorf("source %+v, want provider vcenter-a with the mounted defaults", h)
	}
	for _, spec := range []v1alpha1.MachineSourceSpec{
		{Type: "hypervisor"},
		{Type: "hypervisor", Hypervisor: &v1alpha1.HypervisorSource{}},
		{Type: "hypervisor", Provider: "vcenter-a"},
	} {
		if _, err := r.SourceFor(&v1alpha1.MachineSource{Spec: spec}); err == nil || !strings.Contains(err.Error(), "spec.hypervisor.provider") {
			t.Errorf("spec %+v: error %v, want one naming spec.hypervisor.provider", spec, err)
		}
	}
	// Every SourceProvider is the platform's: a source of another namespace
	// would list the platform's hypervisors into that namespace.
	ms.Namespace = "org-acme"
	if src, err := r.SourceFor(ms); err == nil || !strings.Contains(err.Error(), "namespace "+ns) {
		t.Errorf("a source of namespace org-acme: %+v, error %v, want a refusal naming %s", src, err, ns)
	}
}

func TestReconcileHypervisorListsWithParent(t *testing.T) {
	w, fake, seen := newHypervisorWorld(t, hypervisorSpec("vcenter-a"))
	fake.set(http.StatusOK, "", vmOf("vm-1", true), vmOf("vm-2", false))
	w.mustReconcile()
	got := w.machinesIn(hvKey.Namespace)
	if len(got) != 2 {
		t.Fatalf("machines %v, want vm-1 and vm-2", got)
	}
	for id, power := range map[string]string{"vm-1": "Running", "vm-2": "Stopped"} {
		m := got[id]
		if m == nil || m.Status.Parent != "vcenter-a" || m.Status.PowerState != power || m.Status.DisplayName != "name-"+id || m.Status.Phase != v1alpha1.PhaseActive {
			t.Errorf("%s: %+v, want parent vcenter-a, %s, Active", id, m, power)
		}
	}
	if strings.Join(*seen, ",") != "vcenter-a" {
		t.Errorf("sources %v, want vcenter-a once", *seen)
	}
	if len(fake.paths) != 1 || fake.paths[0] != "/internal/v1/providers/vcenter-a/machines" || fake.auths[0] != "Bearer projected-token" {
		t.Errorf("calls %v %v", fake.paths, fake.auths)
	}
	if c := condition(w.source(), v1alpha1.ConditionComplete); c != metav1.ConditionTrue {
		t.Errorf("Complete %s, want True", c)
	}
}

// A failed call and a refused call are errors, never an empty listing: the
// machines the inventory knew stay Active.
func TestReconcileHypervisorCallFailsOrIsRefused(t *testing.T) {
	for _, c := range []struct {
		name string
		code int
		body string
	}{
		{"failed", http.StatusServiceUnavailable, `{"error":"source-unreachable","message":"the hypervisor did not answer"}`},
		{"refused", http.StatusUnauthorized, `{"error":"unauthenticated","message":"token refused"}`},
		{"unknown provider", http.StatusNotFound, `{"error":"provider-not-found","message":"no such provider"}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			w, fake, _ := newHypervisorWorld(t, hypervisorSpec("vcenter-a"))
			fake.set(http.StatusOK, "", vmOf("vm-1", true))
			w.mustReconcile()
			fake.set(c.code, c.body)
			if _, err := w.reconcile(); err == nil || !strings.Contains(err.Error(), fmt.Sprint(c.code)) {
				t.Fatalf("error %v, want the route's %d", err, c.code)
			}
			ms := w.source()
			if condition(ms, v1alpha1.ConditionReady) != metav1.ConditionFalse || reasonOf(ms, v1alpha1.ConditionReady) != "EnumerationFailed" {
				t.Errorf("conditions %+v", ms.Status.Conditions)
			}
			if p := w.machinesIn(hvKey.Namespace)["vm-1"].Status.Phase; p != v1alpha1.PhaseActive {
				t.Errorf("vm-1 is %s after the call, want Active", p)
			}
		})
	}
}

// A listing of a full page is not known to be whole: it marks nothing stale.
func TestReconcileHypervisorFullPageMarksNothing(t *testing.T) {
	w, fake, _ := newHypervisorWorld(t, hypervisorSpec("vcenter-a"))
	fake.set(http.StatusOK, "", vmOf("vm-0", true))
	w.mustReconcile()
	page := make([]map[string]interface{}, 0, source.HypervisorPageSize)
	for i := 1; i <= source.HypervisorPageSize; i++ {
		page = append(page, vmOf(fmt.Sprintf("vm-%d", i), true))
	}
	fake.set(http.StatusOK, "", page...)
	w.mustReconcile()
	if p := w.machinesIn(hvKey.Namespace)["vm-0"].Status.Phase; p != v1alpha1.PhaseActive {
		t.Errorf("vm-0 is %s after a full page, want Active", p)
	}
	if c := condition(w.source(), v1alpha1.ConditionComplete); c != metav1.ConditionFalse {
		t.Errorf("Complete %s, want False", c)
	}
}

// A machine that carries the migration fence is never retired or purged; one
// without it is.
func TestReconcileHypervisorFencedMachineIsNeverRetired(t *testing.T) {
	w, fake, _ := newHypervisorWorld(t, hypervisorSpec("vcenter-a"))
	fake.set(http.StatusOK, "", vmOf("vm-1", true), vmOf("vm-2", true))
	w.mustReconcile()
	fenced := w.machinesIn(hvKey.Namespace)["vm-2"]
	u := newObject(v1alpha1.MachineKind)
	if err := w.c.Get(context.Background(), types.NamespacedName{Namespace: hvKey.Namespace, Name: fenced.Name}, u); err != nil {
		t.Fatal(err)
	}
	u.SetAnnotations(map[string]string{v1alpha1.AnnotationMigrationFenced: "plan-7"})
	if err := w.c.Update(context.Background(), u); err != nil {
		t.Fatal(err)
	}
	fake.set(http.StatusOK, "")
	w.mustReconcile()
	got := w.machinesIn(hvKey.Namespace)
	if got["vm-1"].Status.Phase != v1alpha1.PhaseStale || got["vm-2"].Status.Phase != v1alpha1.PhaseStale {
		t.Fatalf("phases %s %s, want both Stale", got["vm-1"].Status.Phase, got["vm-2"].Status.Phase)
	}
	w.now = w.now.Add(721 * time.Hour)
	w.mustReconcile()
	got = w.machinesIn(hvKey.Namespace)
	if got["vm-1"].Status.Phase != v1alpha1.PhaseRetired || got["vm-2"].Status.Phase != v1alpha1.PhaseStale {
		t.Errorf("phases %s %s, want vm-1 Retired and the fenced vm-2 Stale", got["vm-1"].Status.Phase, got["vm-2"].Status.Phase)
	}
	w.now = w.now.Add(2161 * time.Hour)
	w.mustReconcile()
	got = w.machinesIn(hvKey.Namespace)
	if _, ok := got["vm-1"]; ok {
		t.Errorf("vm-1 still exists after the purge time")
	}
	if m := got["vm-2"]; m == nil || m.Status.Phase != v1alpha1.PhaseStale {
		t.Errorf("fenced vm-2 %+v, want it kept Stale", m)
	}
}

// The fence holds the clock: a machine whose fence is lifted after the retire
// and purge times is aged from the lift, not retired or purged at once.
func TestReconcileHypervisorLiftedFenceAgesFromTheLift(t *testing.T) {
	w, fake, _ := newHypervisorWorld(t, hypervisorSpec("vcenter-a"))
	fake.set(http.StatusOK, "", vmOf("vm-1", true))
	w.mustReconcile()
	setFence := func(on bool) {
		t.Helper()
		u := newObject(v1alpha1.MachineKind)
		name := w.machinesIn(hvKey.Namespace)["vm-1"].Name
		if err := w.c.Get(context.Background(), types.NamespacedName{Namespace: hvKey.Namespace, Name: name}, u); err != nil {
			t.Fatal(err)
		}
		a := map[string]string{}
		if on {
			a[v1alpha1.AnnotationMigrationFenced] = "plan-7"
		}
		u.SetAnnotations(a)
		if err := w.c.Update(context.Background(), u); err != nil {
			t.Fatal(err)
		}
	}
	setFence(true)
	fake.set(http.StatusOK, "")
	w.mustReconcile()
	w.now = w.now.Add(2161 * time.Hour)
	w.mustReconcile()
	setFence(false)
	w.now = w.now.Add(time.Hour)
	w.mustReconcile()
	m := w.machinesIn(hvKey.Namespace)["vm-1"]
	if m == nil || m.Status.Phase != v1alpha1.PhaseStale {
		t.Fatalf("vm-1 %+v one hour after the fence was lifted, want it Stale", m)
	}
	w.now = w.now.Add(720 * time.Hour)
	w.mustReconcile()
	if m := w.machinesIn(hvKey.Namespace)["vm-1"]; m == nil || m.Status.Phase != v1alpha1.PhaseRetired {
		t.Errorf("vm-1 %+v past the retire time from the lift, want it Retired", m)
	}
}

// A hypervisor source reports no OS: the facts run is the one writer of
// status.os, and an enumeration keeps what it wrote.
func TestReconcileHypervisorWritesNoOS(t *testing.T) {
	if v1alpha1.SourceReportsOS(v1alpha1.SourceTypeHypervisor) {
		t.Fatal("SourceReportsOS(hypervisor), want false: the facts run writes the OS")
	}
	w, fake, _ := newHypervisorWorld(t, hypervisorSpec("vcenter-a"))
	fake.set(http.StatusOK, "", vmOf("vm-1", true))
	w.mustReconcile()
	m := w.machinesIn(hvKey.Namespace)["vm-1"]
	if m == nil || m.Status.OS != nil {
		t.Fatalf("vm-1 %+v, want a Machine without an OS", m)
	}
	u := newObject(v1alpha1.MachineKind)
	if err := w.c.Get(context.Background(), types.NamespacedName{Namespace: hvKey.Namespace, Name: m.Name}, u); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedMap(u.Object, map[string]interface{}{"family": "unknown"}, "status", "os"); err != nil {
		t.Fatal(err)
	}
	if err := w.c.Status().Update(context.Background(), u); err != nil {
		t.Fatal(err)
	}
	w.mustReconcile()
	if got := w.machinesIn(hvKey.Namespace)["vm-1"].Status.OS; got == nil || *got != (v1alpha1.OS{Family: "unknown"}) {
		t.Errorf("OS %+v after an enumeration, want the facts run's unknown kept", got)
	}
}

// A hypervisor source without an interval is enumerated again after 6h.
func TestReconcileHypervisorRequeuesAfterSixHours(t *testing.T) {
	w, fake, _ := newHypervisorWorld(t, hypervisorSpec("vcenter-a"))
	fake.set(http.StatusOK, "", vmOf("vm-1", true))
	if res := w.mustReconcile(); res.RequeueAfter != 6*time.Hour {
		t.Errorf("requeue after %v, want 6h", res.RequeueAfter)
	}
}

func TestIntervalOfHypervisor(t *testing.T) {
	d, err := IntervalOf(v1alpha1.MachineSourceSpec{Type: v1alpha1.SourceTypeHypervisor})
	if err != nil || d != 6*time.Hour {
		t.Errorf("interval %v %v, want 6h", d, err)
	}
	if MigrationFenced(v1alpha1.SourceTypeCloudAccount, map[string]string{v1alpha1.AnnotationMigrationFenced: "x"}) {
		t.Error("the fence holds a cloud-account machine, want hypervisor only")
	}
}
