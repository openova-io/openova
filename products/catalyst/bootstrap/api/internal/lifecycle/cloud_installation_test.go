package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

const installationDoc = `apiVersion: catalyst.openova.io/v1alpha1
kind: CloudProfile
metadata:
  name: test-installation
spec:
  extends: huawei
  lifecycle: proven
  api: {domain: localhost, authURL: "", insecureTLS: true}
  regions:
    - {code: region-a, label: Region A, location: Test, zones: [region-a1], defaultZone: region-a1}
  compute:
    image: 00000000-0000-4000-8000-000000000001
    flavors:
      - {name: s7n.large.4, vcpu: 2, memoryGiB: 8, roles: [control-plane, worker]}
      - {name: m7n.large.8, vcpu: 2, memoryGiB: 16, roles: [control-plane, worker]}
      - {name: m7n.xlarge.8, vcpu: 4, memoryGiB: 32, roles: [control-plane, worker]}
      - {name: m7n.2xlarge.8, vcpu: 8, memoryGiB: 64, roles: [control-plane, worker]}
    defaults: {controlPlaneFlavor: m7n.xlarge.8, workerFlavor: m7n.2xlarge.8}
  network:
    apiCIDRs: ["192.0.2.0/24"]
`

// parentHolds makes docs the installation documents of the parent for one test.
func parentHolds(t *testing.T, docs ...string) {
	t.Helper()
	dir, list, read := provisioner.ProvidersDir, provisioner.ListInstallations, provisioner.ReadInstallation
	t.Cleanup(func() {
		provisioner.ProvidersDir, provisioner.ListInstallations, provisioner.ReadInstallation = dir, list, read
	})
	provisioner.ProvidersDir = filepath.Join("..", "..", "..", "..", "..", "..", "infra", "providers")
	provisioner.ListInstallations = func(context.Context) ([][]byte, error) {
		var out [][]byte
		for _, d := range docs {
			out = append(out, []byte(d))
		}
		return out, nil
	}
	provisioner.ReadInstallation = provisioner.InstallationByName(provisioner.ListInstallations)
}

const installationDep = "0123456789abcdef"

// region is one fake cluster: a server-side apply creates or replaces a
// ConfigMap, unless the region refuses it.
type region struct {
	*dynamicfake.FakeDynamicClient
	refuse atomic.Int32 // the next writes that fail
	writes atomic.Int32 // the writes that were tried
	lose   atomic.Bool  // a write is confirmed and not kept
}

func fakeRegion(t *testing.T, refuse int32) *region {
	t.Helper()
	r := &region{FakeDynamicClient: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())}
	r.refuse.Store(refuse)
	r.PrependReactor("patch", "configmaps", func(a k8stesting.Action) (bool, runtime.Object, error) {
		r.writes.Add(1)
		if r.refuse.Add(-1) >= 0 {
			return true, nil, errors.New("connection refused")
		}
		obj := &unstructured.Unstructured{}
		if err := json.Unmarshal(a.(k8stesting.PatchAction).GetPatch(), &obj.Object); err != nil {
			return true, nil, err
		}
		if !r.lose.Load() {
			r.put(t, obj)
		}
		return true, obj, nil
	})
	return r
}

// put stores obj in the region.
func (r *region) put(t *testing.T, obj *unstructured.Unstructured) {
	t.Helper()
	err := r.Tracker().Create(configMapsGVR, obj, obj.GetNamespace())
	if err != nil {
		err = r.Tracker().Update(configMapsGVR, obj, obj.GetNamespace())
	}
	if err != nil {
		t.Error(err)
	}
}

// document returns what the region holds; "" when nothing.
func (r *region) document(t *testing.T) string {
	t.Helper()
	obj, err := r.Tracker().Get(configMapsGVR, "catalyst-system", "cloud-installation-test-installation")
	if err != nil {
		return ""
	}
	u := obj.(*unstructured.Unstructured)
	data, _, _ := unstructured.NestedStringMap(u.Object, "data")
	if u.GetLabels()["catalyst.openova.io/cloud-installation"] != "true" || len(data) != 1 {
		t.Errorf("ConfigMap %v", u.Object)
	}
	return data["profile.yaml"]
}

// regionCache is a cluster cache whose regions can come later.
type regionCache struct {
	mu      sync.Mutex
	regions map[string]dynamic.Interface
}

func (c *regionCache) Clusters() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var ids []string
	for id := range c.regions {
		ids = append(ids, id)
	}
	return ids
}

func (c *regionCache) DynamicClientFor(id string) (dynamic.Interface, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.regions[id], nil
}

func (c *regionCache) add(id string, r dynamic.Interface) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.regions[id] = r
}

func pair(provider string) *provisioner.Request {
	return &provisioner.Request{Provider: provider, Regions: []provisioner.RegionSpec{{CloudRegion: "region-a"}, {CloudRegion: "region-b"}}}
}

// record is the parent's record as a restart finds it: JSON on a disk.
type record struct {
	mu    sync.Mutex
	saved []byte
	saves int
}

func (r *record) save(t *testing.T, s *InstallationState) func() {
	return func() {
		raw, err := json.Marshal(s.Get())
		if err != nil {
			t.Error(err)
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		r.saved, r.saves = raw, r.saves+1
	}
}

func (r *record) read(t *testing.T) *store.InstallationDelivery {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.saved == nil {
		return nil
	}
	out := &store.InstallationDelivery{}
	if err := json.Unmarshal(r.saved, out); err != nil {
		t.Fatal(err)
	}
	return out
}

// loopOver is the loop of one process over req and clusters; rec outlives it.
func loopOver(t *testing.T, req *provisioner.Request, clusters Clusters, rec *record, log io.Writer) InstallationLoop {
	t.Helper()
	state := &InstallationState{}
	state.Set(rec.read(t))
	return InstallationLoop{
		Loops: &Loops{}, Log: slog.New(slog.NewTextHandler(log, nil)), ID: installationDep, Interval: time.Millisecond,
		Request: func() *provisioner.Request { return req }, Clusters: clusters, State: state,
		Due: func() bool { return true }, HandedOver: func() bool { return false }, Save: rec.save(t, state),
	}
}

// within runs f and fails the test when it does not return.
func within(t *testing.T, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the loop did not end")
	}
}

// TestInstallationReachesARegionThatRefusedIt: the region that refuses the
// first writes is named with its reason in the record and in the log, gets the
// document later, and both regions hold the same one at the end. What follows
// the first look (the facts) does not wait for that region.
func TestInstallationReachesARegionThatRefusedIt(t *testing.T) {
	parentHolds(t, installationDoc)
	primary, secondary := fakeRegion(t, 0), fakeRegion(t, 2)
	cache := &regionCache{regions: map[string]dynamic.Interface{installationDep: primary, installationDep + "-region-b-1": secondary, "fedcba9876543210": fakeRegion(t, 0)}}
	var log strings.Builder
	rec := &record{}
	l := loopOver(t, pair("huawei"), cache, rec, &log)
	var first *store.InstallationDelivery
	within(t, func() {
		l.Run(func() { first = rec.read(t) })
	})
	want := []store.InstallationRegion{{Cluster: installationDep, Held: true},
		{Cluster: installationDep + "-region-b-1", Detail: "write cloud-installation-test-installation: connection refused"}}
	if first == nil || first.Complete || first.Attempts != 1 || !reflect.DeepEqual(first.Regions, want) {
		t.Errorf("the record after the first look: %+v", first)
	}
	if !strings.Contains(log.String(), "region="+installationDep+"-region-b-1 err=\"write cloud-installation-test-installation: connection refused\"") {
		t.Errorf("the log does not name the region and the reason:\n%s", log.String())
	}
	last := rec.read(t)
	if !last.Complete || last.Attempts != 3 || !last.Regions[0].Held || !last.Regions[1].Held || last.Regions[1].Detail != "" {
		t.Errorf("the record at the end: %+v", last)
	}
	if primary.document(t) != installationDoc || secondary.document(t) != installationDoc {
		t.Error("the regions do not hold the same document")
	}
	if primary.writes.Load() != 1 || secondary.writes.Load() != 3 {
		t.Errorf("%d and %d writes, want 1 and 3: a region that holds the document is left alone", primary.writes.Load(), secondary.writes.Load())
	}
	if len(l.Loops.Standing(installationDep)) != 0 {
		t.Error("the loop still stands")
	}
}

// TestInstallationSurvivesARestart: the process ends while a region still
// refuses; the next one reads the record and goes on.
func TestInstallationSurvivesARestart(t *testing.T) {
	parentHolds(t, installationDoc)
	primary, secondary := fakeRegion(t, 0), fakeRegion(t, 1000)
	cache := &regionCache{regions: map[string]dynamic.Interface{installationDep: primary, installationDep + "-region-b-1": secondary}}
	rec := &record{}
	before := loopOver(t, pair("huawei"), cache, rec, io.Discard)
	before.Due = func() bool { return rec.read(t) == nil } // the process ends after its first look
	within(t, func() { before.Run(nil) })
	if got := rec.read(t); got == nil || got.Complete || secondary.document(t) != "" {
		t.Fatalf("before the restart: %+v", got)
	}
	secondary.refuse.Store(1)
	after := loopOver(t, pair("huawei"), cache, rec, io.Discard)
	if after.State.Settled() {
		t.Fatal("the record says complete")
	}
	within(t, func() { after.Run(nil) })
	if got := rec.read(t); !got.Complete || got.Attempts != 3 || secondary.document(t) != installationDoc || primary.writes.Load() != 1 {
		t.Errorf("after the restart: %+v, %d writes to the primary", got, primary.writes.Load())
	}
}

// TestInstallationNamesARegionTheCacheDoesNotHold: a region of the request
// that the cache does not list is not left out; it gets the document once the
// cache lists it.
func TestInstallationNamesARegionTheCacheDoesNotHold(t *testing.T) {
	parentHolds(t, installationDoc)
	late := fakeRegion(t, 0)
	cache := &regionCache{regions: map[string]dynamic.Interface{installationDep: fakeRegion(t, 0)}}
	rec := &record{}
	l := loopOver(t, pair("huawei"), cache, rec, io.Discard)
	within(t, func() {
		l.Run(func() {
			got := rec.read(t)
			if got.Complete || len(got.Regions) != 2 || got.Regions[1].Cluster != installationDep+"-region-b-1" || !strings.Contains(got.Regions[1].Detail, "cache does not hold") {
				t.Errorf("the record: %+v", got)
			}
			cache.add(installationDep+"-region-b-1", late)
		})
	})
	if !rec.read(t).Complete || late.document(t) != installationDoc {
		t.Error("the late region does not hold the document")
	}
}

// TestReconcileInstallation: one look, by what the clouds require and what the
// regions hold.
func TestReconcileInstallation(t *testing.T) {
	second := strings.Replace(installationDoc, "name: test-installation", "name: second-installation", 1)
	old := strings.Replace(installationDoc, "location: Test", "location: Old", 1)
	mixed := &provisioner.Request{Provider: "aws", Regions: []provisioner.RegionSpec{
		{Provider: "aws", CloudRegion: "region-a"}, {Provider: "huawei", CloudRegion: "region-b"}}}
	byRegion := &provisioner.Request{Regions: []provisioner.RegionSpec{{Provider: "huawei", CloudRegion: "region-a"}, {Provider: "huawei", CloudRegion: "region-b"}}}
	for _, row := range []struct {
		name     string
		req      *provisioner.Request
		stored   string
		docs     []string
		holds    string // what the second region holds before
		own      bool
		readBack bool // the parent read its document back there at an earlier look
		complete bool
		differs  bool
		err      bool
		written  int32
		at       string // what the second region holds after
	}{
		{name: "both regions get it", req: pair("huawei"), docs: []string{installationDoc}, complete: true, written: 1, at: installationDoc},
		{name: "one region", req: &provisioner.Request{Provider: "huawei"}, docs: []string{installationDoc}, complete: true, written: 1, at: installationDoc},
		{name: "the right document is left alone", req: pair("huawei"), docs: []string{installationDoc}, holds: installationDoc, complete: true, at: installationDoc},
		{name: "an older version is replaced before the hand-over", req: pair("huawei"), docs: []string{installationDoc}, holds: old, complete: true, written: 1, at: installationDoc},
		{name: "after it too, until the parent's was read back there once", req: pair("huawei"), docs: []string{installationDoc}, holds: old, own: true, complete: true, written: 1, at: installationDoc},
		{name: "then the installation's own version stays", req: pair("huawei"), docs: []string{installationDoc}, holds: old, own: true, readBack: true, differs: true, at: old},
		{name: "before the hand-over it does not", req: pair("huawei"), docs: []string{installationDoc}, holds: old, readBack: true, complete: true, written: 1, at: installationDoc},
		{name: "a missing one is written after it too", req: pair("huawei"), docs: []string{installationDoc}, own: true, complete: true, written: 1, at: installationDoc},
		{name: "home on another cloud", req: mixed, docs: []string{installationDoc}, complete: true, written: 1, at: installationDoc},
		{name: "a record without a provider", req: byRegion, docs: []string{installationDoc}, complete: true, written: 1, at: installationDoc},
		{name: "the clouds require none", req: pair("hetzner"), complete: true},
		{name: "no document on the parent", req: pair("huawei"), err: true},
		{name: "two documents and a record that names none", req: pair("huawei"), docs: []string{installationDoc, second}, err: true},
		{name: "the record names an absent one", req: pair("huawei"), stored: "gone", docs: []string{installationDoc}, err: true},
	} {
		t.Run(row.name, func(t *testing.T) {
			parentHolds(t, row.docs...)
			primary, secondary := fakeRegion(t, 0), fakeRegion(t, 0)
			if row.holds != "" {
				secondary.put(t, &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap",
					"metadata": map[string]any{"name": "cloud-installation-test-installation", "namespace": "catalyst-system",
						"labels": map[string]any{"catalyst.openova.io/cloud-installation": "true"}}, "data": map[string]any{"profile.yaml": row.holds}}})
			}
			var last *store.InstallationDelivery
			if row.readBack {
				last = &store.InstallationDelivery{Delivered: map[string][]string{installationDep + "-region-b-1": {"cloud-installation-test-installation"}}}
			}
			req := *row.req
			req.Installation = row.stored
			got := reconcileInstallation(context.Background(), &req, installationDep,
				&regionCache{regions: map[string]dynamic.Interface{installationDep: primary, installationDep + "-region-b-1": secondary}}, row.own, last)
			if got.Complete != row.complete || got.Differs != row.differs || (got.Error != "") != row.err || secondary.writes.Load() != row.written || secondary.document(t) != row.at {
				t.Errorf("%+v; %d writes; the region holds %q", got, secondary.writes.Load(), secondary.document(t))
			}
		})
	}
}

// TestReconcileInstallationReadsBack: a write that is confirmed and not kept,
// and a client that cannot be built, are regions without the document.
func TestReconcileInstallationReadsBack(t *testing.T) {
	parentHolds(t, installationDoc)
	r := fakeRegion(t, 0)
	r.lose.Store(true)
	req := &provisioner.Request{Provider: "huawei"}
	got := reconcileInstallation(context.Background(), req, installationDep, &regionCache{regions: map[string]dynamic.Interface{installationDep: r}}, false, nil)
	if got.Complete || len(got.Regions) != 1 || !strings.Contains(got.Regions[0].Detail, "read cloud-installation-test-installation back") {
		t.Errorf("a lost write: %+v", got)
	}
	got = reconcileInstallation(context.Background(), req, installationDep, &fakeClusters{ids: []string{installationDep}, broken: map[string]bool{installationDep: true}}, false, nil)
	if got.Complete || len(got.Regions) != 1 || got.Regions[0].Detail != "not registered" {
		t.Errorf("a broken client: %+v", got)
	}
	if got = reconcileInstallation(context.Background(), req, installationDep, &fakeClusters{}, false, nil); got.Complete || len(got.Regions) != 1 || got.Regions[0].Held {
		t.Errorf("an empty cache: %+v", got)
	}
}

// TestInstallationLoopEndsWithItsRecord: a loop that waits ends when the
// record is no longer due and somebody wakes it, and does not write the record
// again; a second start of the same loop only runs what follows.
func TestInstallationLoopEndsWithItsRecord(t *testing.T) {
	parentHolds(t, installationDoc)
	rec := &record{}
	l := loopOver(t, pair("huawei"), &regionCache{regions: map[string]dynamic.Interface{installationDep: fakeRegion(t, 1000)}}, rec, io.Discard)
	l.Interval = time.Hour
	var gone atomic.Bool
	l.Due = func() bool { return !gone.Load() }
	within(t, func() {
		l.Run(func() {
			ran := false
			if l.Run(func() { ran = true }); !ran {
				t.Error("the second start did not run what follows")
			}
			gone.Store(true)
			l.Loops.Wake(installationDep)
		})
	})
	if rec.saves != 1 {
		t.Errorf("the record was written %d times, want once", rec.saves)
	}
}

// TestBackoff: the pause doubles, stays at its limit, and is spread by at most
// a fifth.
func TestBackoff(t *testing.T) {
	for failures, want := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 5 * time.Minute, 5 * time.Minute} {
		for range 50 {
			if got := Backoff(time.Minute, 5*time.Minute, failures); got < want || got > want+want/5 {
				t.Fatalf("after %d failures: %s, want %s to a fifth more", failures, got, want)
			}
		}
	}
}

const secondRegion = installationDep + "-region-b-1"

// ownDoc is a version that the installation made of its document.
var ownDoc = strings.Replace(installationDoc, "location: Test", "location: Own", 1)

// installationMap is the ConfigMap of the document with any label and data.
func installationMap(labels, data map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": "cloud-installation-test-installation", "namespace": "catalyst-system", "labels": labels}, "data": data}}
}

// unusable are the copies that the Sovereign itself could not read.
func unusable() map[string]*unstructured.Unstructured {
	label := map[string]any{"catalyst.openova.io/cloud-installation": "true"}
	return map[string]*unstructured.Unstructured{
		"no label":             installationMap(map[string]any{}, map[string]any{"profile.yaml": ownDoc}),
		"garbled":              installationMap(label, map[string]any{"profile.yaml": "::"}),
		"empty text":           installationMap(label, map[string]any{"profile.yaml": ""}),
		"no data":              installationMap(label, map[string]any{}),
		"another installation": installationMap(label, map[string]any{"profile.yaml": strings.Replace(ownDoc, "name: test-installation", "name: other-installation", 1)}),
	}
}

// handedOverPair is the loop of a parent whose hand-over is on record.
func handedOverPair(t *testing.T, rec *record, log io.Writer) (l InstallationLoop, primary, secondary *region) {
	t.Helper()
	parentHolds(t, installationDoc)
	primary, secondary = fakeRegion(t, 0), fakeRegion(t, 0)
	l = loopOver(t, pair("huawei"), &regionCache{regions: map[string]dynamic.Interface{installationDep: primary, secondRegion: secondary}}, rec, log)
	l.HandedOver = func() bool { return true }
	return l, primary, secondary
}

// TestInstallationHandOverWritesOverWhatIsNotTheirs: the first look of the
// hand-over runs with the hand-over on record already. A region that holds an
// older or a broken copy then gets the parent's document; "complete" is not
// said of a region that holds another one.
func TestInstallationHandOverWritesOverWhatIsNotTheirs(t *testing.T) {
	held := unusable()
	held["an older version"] = installationMap(map[string]any{"catalyst.openova.io/cloud-installation": "true"}, map[string]any{"profile.yaml": ownDoc})
	for name, cm := range held {
		t.Run(name, func(t *testing.T) {
			rec := &record{}
			l, _, secondary := handedOverPair(t, rec, io.Discard)
			secondary.put(t, cm)
			l.State.Owe()
			within(t, func() { l.Run(nil) })
			if got := rec.read(t); !got.Complete || got.Differs || got.Attempts != 1 || secondary.writes.Load() != 1 || secondary.document(t) != installationDoc {
				t.Errorf("%+v; %d writes; the region holds %q", got, secondary.writes.Load(), secondary.document(t))
			}
		})
	}
}

// TestInstallationKeepsTheirOwnVersion: a region got the document, the other
// one is still owed. The installation then changes the document of the first on
// purpose. The parent does not write over it, not after a restart and not after
// looks that reached nothing, and the record says that the regions differ.
func TestInstallationKeepsTheirOwnVersion(t *testing.T) {
	rec := &record{}
	one, primary, secondary := handedOverPair(t, rec, io.Discard)
	secondary.refuse.Store(1000)
	one.Due = func() bool { return rec.read(t) == nil } // the process ends after its first look
	within(t, func() { one.Run(nil) })
	if got := rec.read(t); got.Settled() || !got.Regions[0].Held || got.Regions[1].Held {
		t.Fatalf("the first look: %+v", got)
	}
	label := map[string]any{"catalyst.openova.io/cloud-installation": "true"}
	primary.put(t, installationMap(label, map[string]any{"profile.yaml": ownDoc}))

	// Looks that see nothing: no document on the parent, then no region.
	read := provisioner.ReadInstallation
	provisioner.ReadInstallation = func(context.Context, string) ([]byte, error) { return nil, errors.New("not now") }
	two := loopOver(t, pair("huawei"), one.Clusters, rec, io.Discard)
	two.HandedOver = one.HandedOver
	two.look()
	provisioner.ReadInstallation = read
	two.Clusters = &regionCache{regions: map[string]dynamic.Interface{}}
	two.look()
	if got := rec.read(t); got.Attempts != 3 || got.Settled() {
		t.Fatalf("the looks that see nothing: %+v", got)
	}

	secondary.refuse.Store(0)
	var log strings.Builder
	three := loopOver(t, pair("huawei"), one.Clusters, rec, &log)
	three.HandedOver = one.HandedOver
	within(t, func() { three.Run(nil) })
	got := rec.read(t)
	if got.Complete || !got.Differs || !got.Settled() || !got.Regions[0].Held || got.Regions[0].Detail != "keeps its own version of cloud-installation-test-installation" || !got.Regions[1].Held {
		t.Errorf("the record at the end: %+v", got)
	}
	if primary.document(t) != ownDoc || primary.writes.Load() != 1 || secondary.document(t) != installationDoc {
		t.Errorf("%d writes to the primary, which holds %q", primary.writes.Load(), primary.document(t))
	}
	if !strings.Contains(log.String(), "keeps its own version; the parent does not write over it") {
		t.Errorf("the log does not say that the regions differ:\n%s", log.String())
	}
	if len(three.Loops.Standing(installationDep)) != 0 {
		t.Error("the loop still stands")
	}
}

// TestInstallationNamesACopyThatCannotBeUsed: a region got the document once
// and holds something now that the Sovereign cannot read. That is not held, the
// record says why, and the parent does not write over it.
func TestInstallationNamesACopyThatCannotBeUsed(t *testing.T) {
	for name, cm := range unusable() {
		t.Run(name, func(t *testing.T) {
			rec := &record{}
			l, _, secondary := handedOverPair(t, rec, io.Discard)
			if l.look(); !rec.read(t).Complete {
				t.Fatalf("the first look: %+v", rec.read(t))
			}
			secondary.put(t, cm)
			if l.look() {
				t.Error("nothing is owed any more")
			}
			got := rec.read(t)
			if got.Settled() || got.Regions[1].Held || !strings.Contains(got.Regions[1].Detail, "is not written over") || secondary.writes.Load() != 1 {
				t.Errorf("%+v; %d writes", got, secondary.writes.Load())
			}
		})
	}
}

// TestInstallationDoesNotSaveAReleasedRecord: the installation releases the
// parent while a look runs. That look does not write the record again.
func TestInstallationDoesNotSaveAReleasedRecord(t *testing.T) {
	rec := &record{}
	l, _, _ := handedOverPair(t, rec, io.Discard)
	var gone atomic.Bool
	l.Due = func() bool { return !gone.Load() }
	l.HandedOver = func() bool { gone.Store(true); return true }
	within(t, func() { l.Run(nil) })
	if rec.saves != 0 {
		t.Errorf("the record was written %d times after its release", rec.saves)
	}
}

// TestInstallationLooksLessOftenWithTime: a region that stays out of reach is
// not asked every minute for ever: each pause is twice the last one, up to an
// hour, and at most a fifth more.
func TestInstallationLooksLessOftenWithTime(t *testing.T) {
	parentHolds(t, installationDoc)
	synctest.Test(t, func(t *testing.T) {
		l := loopOver(t, pair("huawei"), &regionCache{regions: map[string]dynamic.Interface{installationDep: fakeRegion(t, 1000)}}, &record{}, io.Discard)
		l.Interval = 0
		var looks []time.Time
		l.Save = func() { looks = append(looks, time.Now()) }
		l.Due = func() bool { return len(looks) < 9 }
		l.Run(nil)
		for i, minutes := range []time.Duration{1, 2, 4, 8, 16, 32, 60, 60} {
			want := minutes * time.Minute
			if got := looks[i+1].Sub(looks[i]); got < want || got > want+want/5 {
				t.Errorf("pause %d: %s, want %s to a fifth more", i+1, got, want)
			}
		}
	})
}

// TestInstallationRemembersEachDocument: a region keeps its own version of one
// document and gets a second one for the first time. Both stay remembered, so
// that a later look does not write over the first.
func TestInstallationRemembersEachDocument(t *testing.T) {
	parentHolds(t, installationDoc)
	labels := map[string]any{"catalyst.openova.io/cloud-installation": "true"}
	first := installationMap(labels, map[string]any{"profile.yaml": installationDoc})
	second := first.DeepCopy()
	second.SetName("cloud-installation-second")
	r := fakeRegion(t, 0)
	r.put(t, installationMap(labels, map[string]any{"profile.yaml": ownDoc}))
	own, delivered, err := holdInstallation(context.Background(), &regionCache{regions: map[string]dynamic.Interface{installationDep: r}}, installationDep,
		[]*unstructured.Unstructured{first, second}, true, []string{first.GetName()})
	if err != nil || !reflect.DeepEqual(own, []string{first.GetName()}) || !reflect.DeepEqual(delivered, []string{first.GetName(), second.GetName()}) {
		t.Errorf("own %v, delivered %v, %v", own, delivered, err)
	}
	if got := r.document(t); got != ownDoc {
		t.Errorf("the parent wrote over the region's own version:\n%s", got)
	}
}
