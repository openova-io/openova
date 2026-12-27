package handler

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/helmwatch"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// TestInstallationDelivery_RestartGoesOn: the second region refuses its
// installation document at the hand-over. The record on disk names that region
// and the refusal, and after a restart of the parent the region gets the
// document and the record says that every region holds it (SEC-613).
func TestInstallationDelivery_RestartGoesOn(t *testing.T) {
	const depID = "0123456789abcdef"
	const second = depID + "-region-b-1"
	t.Setenv("SOVEREIGN_FQDN", "")
	factsState(t, depID)
	// Outside the directory of the parent, so that the other work of a restart
	// finds nothing to dial.
	kubeconfig := filepath.Join(t.TempDir(), depID+".yaml")
	if err := os.WriteFile(kubeconfig, []byte("not read\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := store.New(storeDirForBackgroundWriters(t))
	if err != nil {
		t.Fatal(err)
	}
	finished := time.Now().Add(-time.Hour).UTC()
	regions := []provisioner.RegionSpec{{Provider: "huawei", CloudRegion: "region-a"}, {Provider: "huawei", CloudRegion: "region-b"}}
	if err := st.Save(store.Record{
		ID: depID, Status: "ready", StartedAt: finished, FinishedAt: finished,
		Request: store.Redact(provisioner.Request{SovereignFQDN: "t99.example.test", Provider: "huawei", Regions: regions}),
		Result: &provisioner.Result{
			SovereignFQDN: "t99.example.test", KubeconfigPath: kubeconfig, Phase1Outcome: helmwatch.OutcomeReady,
			Phase1FinishedAt: &finished, HandoverFiredAt: &finished, HandoverCompletedAt: &finished,
		},
		// What the hand-over itself saves: owed, not looked at yet.
		Installation: &store.InstallationDelivery{Error: "not looked at"},
	}); err != nil {
		t.Fatal(err)
	}

	clusters := map[string]*dynamicfake.FakeDynamicClient{depID: factsRegion(t, "t99-region-a", "1"), second: factsRegion(t, "t99-region-b", "2")}
	var refuse atomic.Bool
	refuse.Store(true)
	clusters[second].PrependReactor("patch", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		return refuse.Load(), nil, errors.New("the region refuses the write")
	})
	// A parent that starts over the same disk.
	start := func() (*Handler, *Deployment) {
		h, _ := sov340Handler(t, t.TempDir())
		h.store, h.k8sCache = st, newK8sCacheWithClusters(t, clusters)
		h.restoreFromStore()
		return h, sov340Restored(t, h, depID)
	}
	// saved waits for a look on record that is complete, or is not.
	saved := func(complete bool) *store.InstallationDelivery {
		t.Helper()
		for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			rec, err := st.Load(depID)
			if err == nil && rec.Installation != nil && rec.Installation.Attempts > 0 && rec.Installation.Complete == complete {
				return rec.Installation
			}
			if time.Now().After(deadline) {
				t.Fatalf("the record says %+v (%v), want complete = %t", rec.Installation, err, complete)
			}
		}
	}

	before, dep := start()
	got := saved(false)
	if len(got.Regions) != 2 || !got.Regions[0].Held || got.Regions[1].Cluster != second || got.Regions[1].Held || got.Regions[1].Detail == "" {
		t.Fatalf("the record says %+v, want the second region named with its refusal", got.Regions)
	}
	sov340WantStanding(t, before, depID, lifecycle.InstallationLoopName)
	// The first parent stops: it no longer holds the record and writes nothing.
	before.deployments.Delete(depID)
	before.loops.Wake(dep.ID)
	sov340WaitStandingEmpty(t, before, depID)

	refuse.Store(false)
	after, dep := start()
	got = saved(true)
	if len(got.Regions) != 2 || !got.Regions[0].Held || !got.Regions[1].Held || got.Attempts != 2 {
		t.Errorf("the record says %+v after the restart, want both regions after two looks", got)
	}
	sov340WaitStandingEmpty(t, after, depID)
	if text, err := json.Marshal(dep.State()["installationDelivery"]); err != nil || !json.Valid(text) || string(text) == "null" {
		t.Errorf("the deployment's answer carries the delivery %s (%v)", text, err)
	}
	// Handed over with no delivery on record: the parent leaves it alone.
	older := &Deployment{ID: depID, Status: "ready", Request: dep.Request, Result: dep.Result}
	after.deployments.Store(depID, older)
	if installationDue(after, older) {
		t.Error("a restart goes to a handed-over Sovereign that has no delivery on record")
	}
	older.installation.Owe()
	if !installationDue(after, older) {
		t.Error("a restart forgets a delivery that the hand-over recorded")
	}
	gvr := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	for id, c := range clusters {
		if _, err := c.Tracker().Get(gvr, "catalyst-system", "cloud-installation-test-installation"); err != nil {
			t.Errorf("%s holds no installation document: %v", id, err)
		}
	}
}

// TestInstallationDelivery_HandoverRecordsIt: the save that records the
// hand-over also records that the document is still to be delivered, so a parent
// that stops right after it goes on when it starts again (SEC-613).
func TestInstallationDelivery_HandoverRecordsIt(t *testing.T) {
	st, err := store.New(storeDirForBackgroundWriters(t))
	if err != nil {
		t.Fatal(err)
	}
	h := NewWithPDM(silentLogger(), &fakePDM{})
	h.SetHandoverSigner(loadTestSigner(t))
	h.store = st
	dep := &Deployment{
		ID: "0123456789abcdef", Status: "ready", StartedAt: time.Now(),
		eventsCh: make(chan provisioner.Event, 256), done: make(chan struct{}),
		Request:    provisioner.Request{SovereignFQDN: "t99.example.test"},
		Result:     &provisioner.Result{SovereignFQDN: "t99.example.test"},
		OwnerEmail: "operator@example.test",
	}
	h.deployments.Store(dep.ID, dep)
	h.fireHandover(dep)
	rec, err := st.Load(dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Result == nil || rec.Result.HandoverCompletedAt == nil {
		t.Fatalf("the hand-over is not on record: %+v", rec.Result)
	}
	if rec.Installation == nil || rec.Installation.Complete || rec.Installation.Error == "" {
		t.Errorf("the record says %+v, want a delivery that is still owed", rec.Installation)
	}
}
