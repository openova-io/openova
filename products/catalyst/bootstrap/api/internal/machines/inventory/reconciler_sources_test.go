package inventory

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/source"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

var (
	cloudKey = types.NamespacedName{Namespace: ns, Name: "cloud"}
	appsKey  = types.NamespacedName{Namespace: "apps", Name: "vms"}
)

// factsJSON: this Sovereign is region fsn with the name prefix sov1; the
// network of fsn is net-a, the one of another region net-b.
const factsJSON = `{"region_code":"fsn","name_prefix":"sov1","network_ids_json":"{\"fsn\":\"net-a\",\"nbg\":\"net-b\"}"}`

// fakeCloud is a provider pack that lists the machines it holds and records
// what it was asked.
type fakeCloud struct {
	machines   []providers.InventoryMachine
	unreadable bool
	err        error
	calls      int
	scope      providers.InventoryScope
	inputs     providers.ProviderCreds
}

func (f *fakeCloud) ListMachines(_ context.Context, creds providers.ProviderCreds, scope providers.InventoryScope) (providers.InventoryResult, error) {
	f.calls++
	f.scope, f.inputs = scope, creds
	if f.err != nil {
		return providers.InventoryResult{}, f.err
	}
	res := providers.InventoryComplete(scope, append([]providers.InventoryMachine(nil), f.machines...))
	if f.unreadable {
		for i := range res.Scopes {
			res.Scopes[i].Readable, res.Scopes[i].Error = false, "denied"
		}
	}
	return res, nil
}

// pushingCloud is a provider pack that pushes the changes of its machines: a
// watch runs until its context ends or quit ends the stream.
type pushingCloud struct {
	mu      sync.Mutex
	sink    func(bool, providers.InventoryMachine)
	started chan struct{}
	ended   chan struct{}
	quit    chan struct{}
}

func newPushingCloud() *pushingCloud {
	return &pushingCloud{started: make(chan struct{}, 16), ended: make(chan struct{}, 16), quit: make(chan struct{}, 1)}
}

func (p *pushingCloud) WatchMachines(ctx context.Context, _ providers.ProviderCreds, _ providers.InventoryScope, sink func(bool, providers.InventoryMachine)) error {
	p.mu.Lock()
	p.sink = sink
	p.mu.Unlock()
	p.started <- struct{}{}
	defer func() { p.ended <- struct{}{} }()
	select {
	case <-ctx.Done():
		return nil
	case <-p.quit:
		return errors.New("the stream ended")
	}
}

// push hands one change to the sink of the latest watch, as the cloud would.
func (p *pushingCloud) push(gone bool, m providers.InventoryMachine) {
	p.mu.Lock()
	sink := p.sink
	p.mu.Unlock()
	sink(gone, m)
}

// sourcesWorld is a world with the facts of the Sovereign, a cloud pack, a
// directory of the pack's inputs and the watches recorded instead of started
// in a manager.
type sourcesWorld struct {
	*world
	cloud     *fakeCloud
	pushes    *pushingCloud
	vmWatches []string
	vmErr     error
	starts    int
	startErr  error
}

func newSourcesWorld(t *testing.T, funcs *interceptor.Funcs, pushes *pushingCloud, objs ...client.Object) *sourcesWorld {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	for _, k := range [][2]schema.GroupVersionKind{
		{v1alpha1.MachineKind, v1alpha1.MachineListKind},
		{v1alpha1.MachineSourceKind, v1alpha1.MachineSourceListKind},
		{source.VirtualMachineKind, source.VirtualMachineListKind},
	} {
		scheme.AddKnownTypeWithName(k[0], &unstructured.Unstructured{})
		scheme.AddKnownTypeWithName(k[1], &unstructured.UnstructuredList{})
	}
	facts := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "infrastructure-facts"},
		Data:       map[string]string{"facts.auto.tfvars.json": factsJSON},
	}
	b := fake.NewClientBuilder().WithScheme(scheme).WithObjects(append([]client.Object{facts}, objs...)...).
		WithStatusSubresource(newObject(v1alpha1.MachineKind), newObject(v1alpha1.MachineSourceKind))
	if funcs != nil {
		b = b.WithInterceptorFuncs(*funcs)
	}
	// The directory first: its removal is registered before the stop of the
	// watches, so it runs after them.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "api-input"), []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	t.Cleanup(func() {
		cancel()
		wg.Wait()
	})
	w := &sourcesWorld{world: &world{t: t, c: b.Build(), now: t0, key: cloudKey}, cloud: &fakeCloud{}, pushes: pushes}
	w.r = &Reconciler{Client: w.c, Reader: w.c, Now: func() time.Time { return w.now }, events: make(chan event.GenericEvent, 8)}
	w.r.cloudHook = func(ca *source.CloudAccount) {
		ca.Dir, ca.Lister = dir, w.cloud
		if w.pushes != nil {
			ca.Watcher = w.pushes
		}
	}
	w.r.startWatch = func(run func(context.Context)) error {
		w.starts++
		if w.startErr != nil {
			return w.startErr
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			run(ctx)
		}()
		return nil
	}
	w.r.watchVirtualMachines = func(namespace string) error {
		w.vmWatches = append(w.vmWatches, namespace)
		return w.vmErr
	}
	return w
}

func machineSource(key types.NamespacedName, spec map[string]interface{}) *unstructured.Unstructured {
	u := newObject(v1alpha1.MachineSourceKind)
	u.SetNamespace(key.Namespace)
	u.SetName(key.Name)
	u.SetGeneration(1)
	u.Object["spec"] = spec
	return u
}

func cloudSpec() map[string]interface{} {
	return map[string]interface{}{"type": "cloud-account", "provider": "hetzner", "cloudRegion": "fsn1"}
}

func declaredSpec() map[string]interface{} {
	return map[string]interface{}{"type": "declared"}
}

func cloudVM(id, name, region, network, ip string) providers.InventoryMachine {
	return providers.InventoryMachine{
		ID: id, Name: name, Region: region, Network: network, Status: providers.StatusRunning,
		Flavor: "cx22", VCPU: 2, MemoryMiB: 4096, InstanceUUID: "iu-" + id,
		PrivateIPs: []string{ip}, Tags: map[string]string{"team": "web"},
	}
}

func virtualMachine(namespace, name, uid, providerID, address string) *unstructured.Unstructured {
	u := newObject(source.VirtualMachineKind)
	u.SetNamespace(namespace)
	u.SetName(name)
	u.SetUID(types.UID(uid))
	u.Object["status"] = map[string]interface{}{"providerId": providerID, "privateAddress": address, "powerState": "Running"}
	return u
}

// machinesIn are the Machines of a namespace by externalId.
func (w *sourcesWorld) machinesIn(namespace string) map[string]*v1alpha1.Machine {
	w.t.Helper()
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(v1alpha1.MachineListKind)
	if err := w.c.List(context.Background(), list, client.InNamespace(namespace)); err != nil {
		w.t.Fatal(err)
	}
	out := map[string]*v1alpha1.Machine{}
	for i := range list.Items {
		m, err := v1alpha1.MachineFromUnstructured(&list.Items[i])
		if err != nil {
			w.t.Fatal(err)
		}
		out[m.Spec.ExternalID] = m
	}
	return out
}

func (w *sourcesWorld) reconcileKey(key types.NamespacedName) {
	w.t.Helper()
	if _, err := w.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key}); err != nil {
		w.t.Fatalf("reconcile %s: %v", key, err)
	}
}

func (w *sourcesWorld) bumpGeneration() {
	w.t.Helper()
	u := newObject(v1alpha1.MachineSourceKind)
	if err := w.c.Get(context.Background(), w.key, u); err != nil {
		w.t.Fatal(err)
	}
	u.SetGeneration(u.GetGeneration() + 1)
	if err := w.c.Update(context.Background(), u); err != nil {
		w.t.Fatal(err)
	}
}

// watching reports whether the reconciler holds a cloud watch of the source.
func (w *sourcesWorld) watching() bool {
	w.r.mu.Lock()
	defer w.r.mu.Unlock()
	_, ok := w.r.cloudWatches[w.key]
	return ok
}

// watchDone waits until the reconciler knows that the cloud watch of the source ended.
func (w *sourcesWorld) watchDone() {
	w.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		w.r.mu.Lock()
		cw := w.r.cloudWatches[w.key]
		done := cw != nil && cw.done
		w.r.mu.Unlock()
		if done {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	w.t.Fatal("the cloud watch was not marked done")
}

func waitFor(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func reasonOf(ms *v1alpha1.MachineSource, kind string) string {
	if c := meta.FindStatusCondition(ms.Status.Conditions, kind); c != nil {
		return c.Reason
	}
	return ""
}

func TestReconcileDeclaredSource(t *testing.T) {
	vmA := virtualMachine("apps", "vm-a", "uid-a", "hetzner:1", "10.1.0.5")
	w := newSourcesWorld(t, nil, nil, machineSource(appsKey, declaredSpec()), vmA,
		virtualMachine("apps", "vm-b", "uid-b", "hetzner:2", "10.1.0.6"),
		virtualMachine("other", "vm-c", "uid-c", "hetzner:3", "10.1.0.7"))
	w.key = appsKey
	if res := w.mustReconcile(); res != (ctrl.Result{}) {
		t.Fatalf("result %+v, want no requeue", res)
	}
	got := w.machinesIn("apps")
	if len(got) != 2 || got["uid-a"] == nil || got["uid-b"] == nil {
		t.Fatalf("Machines %v, want uid-a and uid-b", keysOf(got))
	}
	a := got["uid-a"]
	if a.Spec.Class != "virtual-machine" || a.Status.Ownership != v1alpha1.OwnershipDeclared {
		t.Errorf("class %q ownership %q", a.Spec.Class, a.Status.Ownership)
	}
	wantOwner := v1alpha1.OwnerRef{APIVersion: "compose.openova.io/v1alpha1", Kind: "VirtualMachine", Namespace: "apps", Name: "vm-a"}
	if a.Status.OwnerRef == nil || *a.Status.OwnerRef != wantOwner {
		t.Errorf("owner %+v, want %+v", a.Status.OwnerRef, wantOwner)
	}
	if a.Status.PrimaryAddress != "10.1.0.5" || a.Status.PowerState != "Running" || a.Status.ProviderID != "hetzner:1" {
		t.Errorf("status %+v", a.Status)
	}
	if a.Labels[v1alpha1.LabelSource] != "vms" || a.Labels[v1alpha1.LabelOwnership] != "declared" {
		t.Errorf("labels %v", a.Labels)
	}
	if n := len(w.machinesIn("other")); n != 0 {
		t.Errorf("%d Machines in another namespace", n)
	}
	w.mustReconcile()
	if !reflect.DeepEqual(w.vmWatches, []string{"apps"}) || w.starts != 0 {
		t.Errorf("VirtualMachine watches %v and %d cloud watches, want one of apps and none", w.vmWatches, w.starts)
	}
	if err := w.c.Delete(context.Background(), vmA); err != nil {
		t.Fatal(err)
	}
	w.mustReconcile()
	got = w.machinesIn("apps")
	if got["uid-a"].Status.Phase != v1alpha1.PhaseStale || got["uid-b"].Status.Phase != v1alpha1.PhaseActive {
		t.Errorf("phases %s and %s, want Stale and Active", got["uid-a"].Status.Phase, got["uid-b"].Status.Phase)
	}
}

func TestReconcileDeclaredWatchFailure(t *testing.T) {
	w := newSourcesWorld(t, nil, nil, machineSource(appsKey, declaredSpec()), virtualMachine("apps", "vm-a", "uid-a", "hetzner:1", "10.1.0.5"))
	w.key = appsKey
	refused := errors.New("no informer")
	w.vmErr = refused
	if _, err := w.reconcile(); !errors.Is(err, refused) {
		t.Fatalf("error %v, want the watch's", err)
	}
	if n := len(w.machinesIn("apps")); n != 1 {
		t.Fatalf("%d Machines, want the one written before the watch error is returned", n)
	}
	w.vmErr = nil
	w.mustReconcile()
	w.mustReconcile()
	if !reflect.DeepEqual(w.vmWatches, []string{"apps", "apps"}) {
		t.Errorf("watches %v: a failed watch is tried again, a started one is not", w.vmWatches)
	}
}

func TestDeclaredSourcesMapsOneNamespace(t *testing.T) {
	w := newSourcesWorld(t, nil, nil,
		machineSource(appsKey, declaredSpec()),
		machineSource(types.NamespacedName{Namespace: "apps", Name: "cloud"}, cloudSpec()),
		machineSource(types.NamespacedName{Namespace: "other", Name: "vms"}, declaredSpec()))
	got := w.r.DeclaredSources(context.Background(), virtualMachine("apps", "vm-a", "uid-a", "", ""))
	if want := []reconcile.Request{{NamespacedName: appsKey}}; !reflect.DeepEqual(got, want) {
		t.Errorf("requests %v, want %v", got, want)
	}
}

func TestReconcileCloudRule2DeclaredOnce(t *testing.T) {
	vm := virtualMachine("apps", "sov1-a", "uid-a", "hetzner:101", "10.1.0.1")
	w := newSourcesWorld(t, nil, nil, machineSource(cloudKey, cloudSpec()), machineSource(appsKey, declaredSpec()), vm)
	w.cloud.machines = []providers.InventoryMachine{cloudVM("101", "sov1-a", "fsn1", "net-a", "10.0.0.1"), cloudVM("102", "sov1-b", "fsn1", "net-a", "10.0.0.2")}
	w.reconcileKey(appsKey)
	w.reconcileKey(cloudKey)
	if got := w.machinesIn(ns); len(got) != 1 || got["102"] == nil {
		t.Fatalf("Machines %v, want only 102: 101 is a declared machine", keysOf(got))
	}
	if n := w.source().Status.LastEnumeration.Sightings; n != 1 {
		t.Errorf("%d sightings recorded, want 1", n)
	}
	if err := w.c.Delete(context.Background(), vm); err != nil {
		t.Fatal(err)
	}
	w.reconcileKey(appsKey)
	if p := w.machinesIn("apps")["uid-a"].Status.Phase; p != v1alpha1.PhaseStale {
		t.Fatalf("declared Machine %s, want Stale", p)
	}
	w.reconcileKey(cloudKey)
	if got := w.machinesIn(ns); len(got) != 2 || got["101"] == nil {
		t.Errorf("Machines %v, want 101 once its declared Machine is no longer active", keysOf(got))
	}
}

func TestReconcileCloudRule2DeclaredAfterCloud(t *testing.T) {
	w := newSourcesWorld(t, nil, nil, machineSource(cloudKey, cloudSpec()), machineSource(appsKey, declaredSpec()))
	w.cloud.machines = []providers.InventoryMachine{cloudVM("101", "sov1-a", "fsn1", "net-a", "10.0.0.1"), cloudVM("102", "sov1-b", "fsn1", "net-a", "10.0.0.2")}
	w.reconcileKey(cloudKey)
	if got := w.machinesIn(ns); len(got) != 2 {
		t.Fatalf("Machines %v, want 101 and 102", keysOf(got))
	}
	if err := w.c.Create(context.Background(), virtualMachine("apps", "sov1-a", "uid-a", "hetzner:101", "10.1.0.1")); err != nil {
		t.Fatal(err)
	}
	w.reconcileKey(appsKey)
	if n := len(w.r.events); n != 1 {
		t.Fatalf("%d events, want the one of the cloud-account source", n)
	}
	if e := <-w.r.events; e.Object.GetNamespace() != cloudKey.Namespace || e.Object.GetName() != cloudKey.Name {
		t.Fatalf("event for %s/%s, want %s", e.Object.GetNamespace(), e.Object.GetName(), cloudKey)
	}
	w.reconcileKey(cloudKey)
	if got := w.machinesIn(ns); len(got) != 1 || got["102"] == nil {
		t.Fatalf("Machines %v, want only 102: 101 is now a declared machine", keysOf(got))
	}
	ms := w.source()
	if le := ms.Status.LastEnumeration; le == nil || le.MarkedStale != 0 || ms.Status.Held != nil {
		t.Errorf("last enumeration %+v held %+v: a declared machine is neither stale nor held", le, ms.Status.Held)
	}
	w.reconcileKey(appsKey)
	if n := len(w.r.events); n != 0 {
		t.Errorf("%d events, want none while the declared machines are unchanged", n)
	}
}

func TestReconcileCloudAccountScope(t *testing.T) {
	w := newSourcesWorld(t, nil, nil, machineSource(cloudKey, cloudSpec()))
	w.cloud.machines = []providers.InventoryMachine{
		cloudVM("201", "sov1-in", "fsn1", "net-a", "10.0.0.1"),
		cloudVM("202", "sov1-r", "nbg1", "net-a", "10.0.0.2"),
		cloudVM("203", "sov1-n", "fsn1", "net-b", "10.0.0.3"),
		cloudVM("204", "sov10-x", "fsn1", "net-a", "10.0.0.4"),
		cloudVM("205", "other", "fsn1", "net-a", "10.0.0.5"),
		cloudVM("", "sov1-e", "fsn1", "net-a", "10.0.0.6"),
	}
	res := w.mustReconcile()
	if res.RequeueAfter != 6*time.Hour {
		t.Errorf("requeue after %s, want the default interval 6h", res.RequeueAfter)
	}
	got := w.machinesIn(ns)
	if len(got) != 1 || got["201"] == nil {
		t.Fatalf("Machines %v, want only 201 of the region, the network and the name prefix", keysOf(got))
	}
	m := got["201"]
	if m.Name != MachineName("cloud", "virtual-machine", "201") {
		t.Errorf("name %s", m.Name)
	}
	if want := (v1alpha1.MachineSpec{SourceRef: v1alpha1.SourceRef{Name: "cloud"}, ExternalID: "201", Class: "virtual-machine"}); m.Spec != want {
		t.Errorf("spec %+v, want %+v", m.Spec, want)
	}
	st := m.Status
	if st.ProviderID != "hetzner:201" || st.DisplayName != "sov1-in" || st.PowerState != "Running" || st.PrimaryAddress != "10.0.0.1" {
		t.Errorf("status %+v", st)
	}
	if st.Shape == nil || *st.Shape != (v1alpha1.Shape{Flavor: "cx22", VCPU: 2, MemoryMiB: 4096}) {
		t.Errorf("shape %+v", st.Shape)
	}
	if st.Fingerprint == nil || st.Fingerprint.InstanceUUID != "iu-201" {
		t.Errorf("fingerprint %+v", st.Fingerprint)
	}
	if want := []v1alpha1.Address{{Type: "Private", IP: "10.0.0.1", Network: "net-a"}}; !reflect.DeepEqual(st.Addresses, want) {
		t.Errorf("addresses %+v, want %+v", st.Addresses, want)
	}
	if st.Ownership != v1alpha1.OwnershipUnmanaged || st.OwnerRef != nil {
		t.Errorf("ownership %q owner %+v", st.Ownership, st.OwnerRef)
	}
	wantLabels := map[string]string{
		v1alpha1.LabelClass: "virtual-machine", v1alpha1.LabelOwnership: "unmanaged", v1alpha1.LabelOSFamily: "unknown",
		v1alpha1.LabelPhase: "active", v1alpha1.LabelSource: "cloud", "team": "web",
	}
	if !reflect.DeepEqual(m.Labels, wantLabels) {
		t.Errorf("labels %v, want %v", m.Labels, wantLabels)
	}
	if want := (providers.InventoryScope{CloudRegion: "fsn1", NamePrefix: "sov1", NetworkIDs: []string{"net-a"}}); !reflect.DeepEqual(w.cloud.scope, want) {
		t.Errorf("scope %+v, want %+v", w.cloud.scope, want)
	}
	if want := map[string]string{"api-input": "x"}; !reflect.DeepEqual(w.cloud.inputs.Raw, want) {
		t.Errorf("inputs %v, want %v", w.cloud.inputs.Raw, want)
	}
	ms := w.source()
	if condition(ms, v1alpha1.ConditionReady) != metav1.ConditionTrue || condition(ms, v1alpha1.ConditionComplete) != metav1.ConditionTrue {
		t.Errorf("conditions %+v", ms.Status.Conditions)
	}
}

func TestReconcileCloudAccountIncompleteMarksNothing(t *testing.T) {
	w := newSourcesWorld(t, nil, nil, machineSource(cloudKey, cloudSpec()))
	in := cloudVM("201", "sov1-a", "fsn1", "net-a", "10.0.0.1")
	w.cloud.machines = []providers.InventoryMachine{in, cloudVM("206", "sov1-b", "fsn1", "net-a", "10.0.0.2")}
	w.mustReconcile()
	w.cloud.machines, w.cloud.unreadable = []providers.InventoryMachine{in}, true
	w.mustReconcile()
	if p := w.machinesIn(ns)["206"].Status.Phase; p != v1alpha1.PhaseActive {
		t.Errorf("after an incomplete enumeration 206 is %s, want Active", p)
	}
	ms := w.source()
	if c := condition(ms, v1alpha1.ConditionComplete); c != metav1.ConditionFalse {
		t.Errorf("Complete %s, want False", c)
	}
	if c, r := condition(ms, v1alpha1.ConditionReady), reasonOf(ms, v1alpha1.ConditionReady); c != metav1.ConditionFalse || r != "Incomplete" {
		t.Errorf("Ready %s %s, want False Incomplete", c, r)
	}
	if le := ms.Status.LastEnumeration; le == nil || le.Complete || le.MarkedStale != 0 {
		t.Errorf("last enumeration %+v, want incomplete with none marked stale", le)
	}
	w.cloud.unreadable = false
	w.mustReconcile()
	if p := w.machinesIn(ns)["206"].Status.Phase; p != v1alpha1.PhaseStale {
		t.Errorf("after a complete enumeration 206 is %s, want Stale", p)
	}
}

func TestReconcileCloudAccountListingFails(t *testing.T) {
	w := newSourcesWorld(t, nil, nil, machineSource(cloudKey, cloudSpec()))
	w.cloud.machines = []providers.InventoryMachine{cloudVM("201", "sov1-a", "fsn1", "net-a", "10.0.0.1")}
	w.mustReconcile()
	down := errors.New("the API is down")
	w.cloud.err = down
	if _, err := w.reconcile(); !errors.Is(err, down) {
		t.Fatalf("error %v, want the listing's", err)
	}
	ms := w.source()
	if condition(ms, v1alpha1.ConditionReady) != metav1.ConditionFalse || reasonOf(ms, v1alpha1.ConditionReady) != "EnumerationFailed" {
		t.Errorf("conditions %+v", ms.Status.Conditions)
	}
	if p := w.machinesIn(ns)["201"].Status.Phase; p != v1alpha1.PhaseActive {
		t.Errorf("201 is %s after a failed listing, want Active", p)
	}
}

func TestReconcileCloudAccountWithoutFacts(t *testing.T) {
	for _, c := range []struct {
		name, want string
		change     func(w *sourcesWorld) error
	}{
		{"the facts are gone", "read ConfigMap catalyst-infra/infrastructure-facts", func(w *sourcesWorld) error {
			return w.c.Delete(context.Background(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "infrastructure-facts"}})
		}},
		{"no network for the region", "no network for region hel", func(w *sourcesWorld) error {
			cm := &corev1.ConfigMap{}
			if err := w.c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "infrastructure-facts"}, cm); err != nil {
				return err
			}
			cm.Data["facts.auto.tfvars.json"] = strings.Replace(factsJSON, `"region_code":"fsn"`, `"region_code":"hel"`, 1)
			return w.c.Update(context.Background(), cm)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newSourcesWorld(t, nil, nil, machineSource(cloudKey, cloudSpec()))
			w.cloud.machines = []providers.InventoryMachine{cloudVM("201", "sov1-a", "fsn1", "net-a", "10.0.0.1")}
			if err := c.change(w); err != nil {
				t.Fatal(err)
			}
			if _, err := w.reconcile(); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error %v, want %q", err, c.want)
			}
			if w.cloud.calls != 0 || len(w.machinesIn(ns)) != 0 {
				t.Errorf("%d listings and %d Machines without a scope, want none", w.cloud.calls, len(w.machinesIn(ns)))
			}
		})
	}
}

func TestReconcileCloudAccountDeclaredReadFails(t *testing.T) {
	refuse := false
	funcs := &interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		lo := &client.ListOptions{}
		lo.ApplyOptions(opts)
		if refuse && lo.Namespace == "" && list.GetObjectKind().GroupVersionKind() == v1alpha1.MachineListKind {
			return errors.New("list refused")
		}
		return c.List(ctx, list, opts...)
	}}
	w := newSourcesWorld(t, funcs, nil, machineSource(cloudKey, cloudSpec()))
	in := cloudVM("201", "sov1-a", "fsn1", "net-a", "10.0.0.1")
	w.cloud.machines = []providers.InventoryMachine{in, cloudVM("202", "sov1-b", "fsn1", "net-a", "10.0.0.2")}
	w.mustReconcile()
	refuse, w.cloud.machines = true, []providers.InventoryMachine{in}
	if _, err := w.reconcile(); err == nil || !strings.Contains(err.Error(), "list the Machines of every namespace") {
		t.Fatalf("error %v, want the failed read of the declared machines", err)
	}
	if p := w.machinesIn(ns)["202"].Status.Phase; p != v1alpha1.PhaseActive {
		t.Errorf("202 is %s, want Active: a failed read marks nothing", p)
	}
	if r := reasonOf(w.source(), v1alpha1.ConditionReady); r != "EnumerationFailed" {
		t.Errorf("Ready reason %q", r)
	}
}

func TestReconcileCloudAccountQuarantine(t *testing.T) {
	w := newSourcesWorld(t, nil, nil, machineSource(cloudKey, cloudSpec()), machineSource(appsKey, declaredSpec()),
		virtualMachine("apps", "vm-a", "uid-a", "hetzner:309", "10.1.0.1"), virtualMachine("apps", "vm-b", "uid-b", "hetzner:309", "10.1.0.2"))
	a, b := cloudVM("301", "sov1-a", "fsn1", "net-a", "10.0.0.1"), cloudVM("302", "sov1-b", "fsn1", "net-a", "10.0.0.2")
	a.InstanceUUID, b.InstanceUUID = "iu-same", "iu-same"
	quarantined := func(namespace string, ids []string, want string) {
		t.Helper()
		got := w.machinesIn(namespace)
		for _, id := range ids {
			c := meta.FindStatusCondition(got[id].Status.Conditions, v1alpha1.ConditionQuarantined)
			switch {
			case want == "" && c != nil:
				t.Errorf("%s still quarantined: %+v", id, c)
			case want != "" && (c == nil || c.Status != metav1.ConditionTrue || c.Reason != want):
				t.Errorf("%s condition %+v, want %s", id, c, want)
			}
		}
	}
	// Servers made from one image share an instance uuid: the fingerprint is no
	// identity (rule 7).
	w.cloud.machines = []providers.InventoryMachine{a, b}
	w.mustReconcile()
	quarantined(ns, []string{"301", "302"}, "")
	b.PrivateIPs = []string{"10.0.0.1"}
	w.cloud.machines = []providers.InventoryMachine{a, b}
	w.mustReconcile()
	quarantined(ns, []string{"301", "302"}, v1alpha1.ReasonAddressConflict)
	// Two declared machines with one provider id are one identity twice (rule 8).
	w.reconcileKey(appsKey)
	quarantined("apps", []string{"uid-a", "uid-b"}, v1alpha1.ReasonDuplicateIdentity)
	vmB := newObject(source.VirtualMachineKind)
	if err := w.c.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "vm-b"}, vmB); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedField(vmB.Object, "hetzner:310", "status", "providerId"); err != nil {
		t.Fatal(err)
	}
	if err := w.c.Update(context.Background(), vmB); err != nil {
		t.Fatal(err)
	}
	w.reconcileKey(appsKey)
	quarantined("apps", []string{"uid-a", "uid-b"}, "")
}

// Rules 8 and 10 hold across sources: two sources of two namespaces whose
// Machines share a provider id quarantine both, and both are released.
func TestReconcileQuarantineAcrossSources(t *testing.T) {
	shopKey := types.NamespacedName{Namespace: "shop", Name: appsKey.Name}
	vmS := virtualMachine("shop", "vm-s", "uid-s", "hetzner:401", "10.2.0.1")
	w := newSourcesWorld(t, nil, nil, machineSource(appsKey, declaredSpec()), machineSource(shopKey, declaredSpec()),
		virtualMachine("apps", "vm-a", "uid-a", "hetzner:401", "10.1.0.1"), vmS)
	check := func(namespace, id, want string) {
		t.Helper()
		c := meta.FindStatusCondition(w.machinesIn(namespace)[id].Status.Conditions, v1alpha1.ConditionQuarantined)
		switch {
		case want == "" && c != nil:
			t.Errorf("%s/%s still quarantined: %+v", namespace, id, c)
		case want != "" && (c == nil || c.Reason != want || !strings.HasSuffix(c.Message, " and 1 of another namespace")):
			t.Errorf("%s/%s condition %+v, want %s naming no Machine of another namespace", namespace, id, c, want)
		}
	}
	// The source that runs second finds the doubled identity, records its own
	// Machine and runs the first source again.
	next := func(want types.NamespacedName) {
		t.Helper()
		if n := len(w.r.events); n != 1 {
			t.Fatalf("%d events, want the one of %s", n, want)
		}
		if e := <-w.r.events; e.Object.GetNamespace() != want.Namespace || e.Object.GetName() != want.Name {
			t.Fatalf("event for %s/%s, want %s", e.Object.GetNamespace(), e.Object.GetName(), want)
		}
		w.reconcileKey(want)
	}
	w.reconcileKey(appsKey)
	w.reconcileKey(shopKey)
	check("shop", "uid-s", v1alpha1.ReasonDuplicateIdentity)
	next(appsKey)
	check("apps", "uid-a", v1alpha1.ReasonDuplicateIdentity)
	if n := len(w.r.events); n != 0 {
		t.Fatalf("%d events, want none once both sources hold the finding", n)
	}
	if err := w.c.Get(context.Background(), types.NamespacedName{Namespace: "shop", Name: "vm-s"}, vmS); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedField(vmS.Object, "hetzner:402", "status", "providerId"); err != nil {
		t.Fatal(err)
	}
	if err := w.c.Update(context.Background(), vmS); err != nil {
		t.Fatal(err)
	}
	w.reconcileKey(shopKey)
	check("shop", "uid-s", "")
	next(appsKey)
	check("apps", "uid-a", "")
}

func TestReconcileCloudAccountLabelRules(t *testing.T) {
	spec := cloudSpec()
	spec["labelRules"] = []interface{}{
		map[string]interface{}{
			"match":  map[string]interface{}{"class": "virtual-machine"},
			"labels": map[string]interface{}{v1alpha1.LabelRing: "canary", "team": "ops", v1alpha1.LabelClass: "x"},
		},
		map[string]interface{}{
			"match":  map[string]interface{}{"displayNamePrefix": "sov1-db"},
			"labels": map[string]interface{}{"tier": "data"},
		},
	}
	w := newSourcesWorld(t, nil, nil, machineSource(cloudKey, spec))
	w.cloud.machines = []providers.InventoryMachine{cloudVM("401", "sov1-db-1", "fsn1", "net-a", "10.0.0.1"), cloudVM("402", "sov1-web-1", "fsn1", "net-a", "10.0.0.2")}
	w.mustReconcile()
	got := w.machinesIn(ns)
	for id, tier := range map[string]string{"401": "data", "402": ""} {
		l := got[id].Labels
		if l[v1alpha1.LabelRing] != "canary" || l["team"] != "ops" || l[v1alpha1.LabelClass] != "virtual-machine" || l["tier"] != tier {
			t.Errorf("%s labels %v, want ring canary, team ops over the tag, class kept, tier %q", id, l, tier)
		}
	}
}

func TestReconcileCloudAccountAdopted(t *testing.T) {
	w := newSourcesWorld(t, nil, nil, machineSource(cloudKey, cloudSpec()))
	w.cloud.machines = []providers.InventoryMachine{cloudVM("201", "sov1-a", "fsn1", "net-a", "10.0.0.1")}
	w.mustReconcile()
	u := newObject(v1alpha1.MachineKind)
	if err := w.c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: MachineName("cloud", "virtual-machine", "201")}, u); err != nil {
		t.Fatal(err)
	}
	u.SetAnnotations(map[string]string{v1alpha1.AnnotationAdopted: "true"})
	if err := w.c.Update(context.Background(), u); err != nil {
		t.Fatal(err)
	}
	w.mustReconcile()
	m := w.machinesIn(ns)["201"]
	if m.Status.Ownership != v1alpha1.OwnershipAdopted || m.Labels[v1alpha1.LabelOwnership] != "adopted" {
		t.Errorf("ownership %q label %q, want adopted", m.Status.Ownership, m.Labels[v1alpha1.LabelOwnership])
	}
}

func TestReconcileCloudAccountInterval(t *testing.T) {
	spec := cloudSpec()
	spec["interval"] = "15m"
	w := newSourcesWorld(t, nil, nil, machineSource(cloudKey, spec))
	if res := w.mustReconcile(); res.RequeueAfter != 15*time.Minute {
		t.Errorf("requeue after %s, want 15m", res.RequeueAfter)
	}
	noProvider := cloudSpec()
	delete(noProvider, "provider")
	badInterval := cloudSpec()
	badInterval["interval"] = "soon"
	for name, spec := range map[string]map[string]interface{}{"no provider": noProvider, "an interval that is no duration": badInterval} {
		t.Run(name, func(t *testing.T) {
			w := newSourcesWorld(t, nil, nil, machineSource(cloudKey, spec))
			res, err := w.reconcile()
			if err != nil || res != (ctrl.Result{}) {
				t.Fatalf("result %+v error %v, want neither", res, err)
			}
			ms := w.source()
			if condition(ms, v1alpha1.ConditionReady) != metav1.ConditionFalse || reasonOf(ms, v1alpha1.ConditionReady) != "InvalidSpec" || w.cloud.calls != 0 {
				t.Errorf("conditions %+v after %d listings, want InvalidSpec and none", ms.Status.Conditions, w.cloud.calls)
			}
		})
	}
}

func TestRefreshAskedPredicate(t *testing.T) {
	at := func(v string) client.Object {
		u := newObject(v1alpha1.MachineSourceKind)
		if v != "" {
			u.SetAnnotations(map[string]string{v1alpha1.AnnotationRefreshRequested: v})
		}
		return u
	}
	p := RefreshAsked()
	t1, t2 := "2026-12-01T09:00:00Z", "2026-12-01T10:00:00Z"
	for _, c := range []struct {
		name      string
		got, want bool
	}{
		{"create", p.Create(event.CreateEvent{Object: at(t1)}), false},
		{"delete", p.Delete(event.DeleteEvent{Object: at(t1)}), false},
		{"generic", p.Generic(event.GenericEvent{Object: at(t1)}), false},
		{"no old object", p.Update(event.UpdateEvent{ObjectNew: at(t1)}), false},
		{"no new object", p.Update(event.UpdateEvent{ObjectOld: at(t1)}), false},
		{"unchanged", p.Update(event.UpdateEvent{ObjectOld: at(t1), ObjectNew: at(t1)}), false},
		{"set", p.Update(event.UpdateEvent{ObjectOld: at(""), ObjectNew: at(t1)}), true},
		{"changed", p.Update(event.UpdateEvent{ObjectOld: at(t1), ObjectNew: at(t2)}), true},
		{"not a time", p.Update(event.UpdateEvent{ObjectOld: at(""), ObjectNew: at("now")}), false},
		{"removed", p.Update(event.UpdateEvent{ObjectOld: at(t1), ObjectNew: at("")}), false},
	} {
		if c.got != c.want {
			t.Errorf("%s: %v, want %v", c.name, c.got, c.want)
		}
	}
}

func TestCloudWatchEnqueuesPushedChanges(t *testing.T) {
	p := newPushingCloud()
	w := newSourcesWorld(t, nil, p, machineSource(cloudKey, cloudSpec()))
	w.mustReconcile()
	waitFor(t, p.started, "the watch to start")
	if w.starts != 1 {
		t.Fatalf("%d watches started, want 1", w.starts)
	}
	enqueued := func(want int) {
		t.Helper()
		if n := len(w.r.events); n != want {
			t.Fatalf("%d events, want %d", n, want)
		}
		for i := 0; i < want; i++ {
			e := <-w.r.events
			if e.Object.GetNamespace() != ns || e.Object.GetName() != "cloud" || e.Object.GetObjectKind().GroupVersionKind() != v1alpha1.MachineSourceKind {
				t.Errorf("event for %s %s/%s", e.Object.GetObjectKind().GroupVersionKind(), e.Object.GetNamespace(), e.Object.GetName())
			}
		}
	}
	p.push(false, cloudVM("501", "sov1-p", "fsn1", "net-a", "10.0.0.50"))
	enqueued(1)
	p.push(false, cloudVM("502", "sov1-q", "nbg1", "net-a", "10.0.0.51"))
	enqueued(0)
	p.push(true, cloudVM("501", "sov1-p", "fsn1", "net-a", "10.0.0.50"))
	enqueued(1)

	w.mustReconcile()
	if w.starts != 1 {
		t.Fatalf("%d watches started, want the same one for the same generation", w.starts)
	}
	w.bumpGeneration()
	w.mustReconcile()
	if w.starts != 2 {
		t.Fatalf("%d watches started, want a new one for a new generation", w.starts)
	}
	waitFor(t, p.ended, "the watch of the old generation to stop")
	waitFor(t, p.started, "the watch of the new generation to start")

	p.quit <- struct{}{}
	waitFor(t, p.ended, "the stream to end")
	w.watchDone()
	w.mustReconcile()
	if w.starts != 3 {
		t.Fatalf("%d watches started, want a new one after the stream ended", w.starts)
	}
	waitFor(t, p.started, "the watch to start again")
}

func TestCloudWatchStops(t *testing.T) {
	for _, c := range []struct {
		name   string
		change func(w *sourcesWorld)
	}{
		{"the type is no longer cloud-account", func(w *sourcesWorld) { w.setSpec([]string{"type"}, "nodes") }},
		{"the source is suspended", func(w *sourcesWorld) { w.setSpec([]string{"suspended"}, true) }},
		{"the spec is invalid", func(w *sourcesWorld) { w.setSpec([]string{"interval"}, "soon") }},
		{"the source is deleted", func(w *sourcesWorld) {
			if err := w.c.Delete(context.Background(), machineSource(cloudKey, nil)); err != nil {
				w.t.Fatal(err)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := newPushingCloud()
			w := newSourcesWorld(t, nil, p, machineSource(cloudKey, cloudSpec()))
			w.mustReconcile()
			waitFor(t, p.started, "the watch to start")
			c.change(w)
			if _, err := w.reconcile(); err != nil {
				t.Fatal(err)
			}
			if w.watching() {
				t.Error("the reconciler still holds the watch")
			}
			waitFor(t, p.ended, "the watch to stop")
		})
	}
}

func TestCloudWatchStartFailure(t *testing.T) {
	p := newPushingCloud()
	w := newSourcesWorld(t, nil, p, machineSource(cloudKey, cloudSpec()))
	w.cloud.machines = []providers.InventoryMachine{cloudVM("201", "sov1-a", "fsn1", "net-a", "10.0.0.1")}
	stopping := errors.New("the manager is stopping")
	w.startErr = stopping
	if _, err := w.reconcile(); !errors.Is(err, stopping) || !strings.Contains(err.Error(), "start the watch of the cloud account") {
		t.Fatalf("error %v, want the failed start", err)
	}
	if w.machinesIn(ns)["201"] == nil {
		t.Fatal("no Machine written before the start error is returned")
	}
	w.startErr = nil
	w.mustReconcile()
	if w.starts != 2 {
		t.Fatalf("%d starts, want the failed one tried again", w.starts)
	}
	waitFor(t, p.started, "the watch to start")
}

func TestCloudWatchNeedsAPushingPack(t *testing.T) {
	w := newSourcesWorld(t, nil, nil, machineSource(cloudKey, cloudSpec()))
	w.mustReconcile()
	if w.starts != 0 || w.watching() {
		t.Errorf("%d watches of a pack that pushes nothing, want none", w.starts)
	}
}

func keysOf(m map[string]*v1alpha1.Machine) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
