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
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/latehandover"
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
	// A parent that starts over the same disk, in the order of cmd/api: the
	// records are restored first, the cluster cache comes later, and only then
	// does the work of the restore begin.
	start := func(cache bool) (*Handler, *Deployment) {
		h, _ := sov340Handler(t, t.TempDir())
		h.store = st
		h.restored.Hold()
		h.restoreFromStore()
		if cache {
			h.k8sCache = newK8sCacheWithClusters(t, clusters)
		}
		StartRestored(h)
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

	// A parent without a cluster cache delivers nothing and forgets nothing.
	blind, dep := start(false)
	sov340WaitStandingEmpty(t, blind, depID)
	latehandover.ResumeInstallation(installationLoop(blind, dep))
	if rec, err := st.Load(depID); err != nil || rec.Installation == nil || rec.Installation.Settled() || rec.Installation.Attempts != 0 {
		t.Errorf("a parent without a cluster cache left the record at %+v (%v)", rec.Installation, err)
	}
	blind.deployments.Delete(depID)

	before, dep := start(true)
	got := saved(false)
	if len(got.Regions) != 2 || !got.Regions[0].Held || got.Regions[1].Cluster != second || got.Regions[1].Held || got.Regions[1].Detail == "" {
		t.Fatalf("the record says %+v, want the second region named with its refusal", got.Regions)
	}
	sov340WantStanding(t, before, depID, lifecycle.InstallationLoopName)
	// The first parent stops: it no longer holds the record and writes nothing.
	before.deployments.Delete(depID)
	before.Loops.Wake(dep.ID)
	sov340WaitStandingEmpty(t, before, depID)

	refuse.Store(false)
	after, dep := start(true)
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
	older.Result = &provisioner.Result{KubeconfigPath: dep.Result.KubeconfigPath}
	older.Status = "failed"
	if installationDue(after, older) {
		t.Error("a restart delivers to an installation that never came up")
	}
	older.Status, older.Result = "ready", dep.Result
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

// TestInstallationDelivery_DueEnds: the loop is over once the installation is
// wiped or released, its record or the way into its cluster is gone, or this
// process is that installation itself (SEC-613).
func TestInstallationDelivery_DueEnds(t *testing.T) {
	now := time.Now()
	for name, end := range map[string]func(t *testing.T, h *Handler, dep *Deployment){
		"":                     func(*testing.T, *Handler, *Deployment) {},
		"a wipe was asked for": func(_ *testing.T, _ *Handler, dep *Deployment) { dep.wipeAskedAt = &now },
		"a wipe runs":          func(_ *testing.T, _ *Handler, dep *Deployment) { dep.wipeInFlight = true },
		"wiping":               func(_ *testing.T, _ *Handler, dep *Deployment) { dep.Status = "wiping" },
		"wiped":                func(_ *testing.T, _ *Handler, dep *Deployment) { dep.Status = "wiped" },
		"released":             func(_ *testing.T, _ *Handler, dep *Deployment) { dep.Status = lifecycle.StatusReleased },
		"the record is gone":   func(_ *testing.T, h *Handler, dep *Deployment) { h.deployments.Delete(dep.ID) },
		"the record is another one": func(_ *testing.T, h *Handler, dep *Deployment) {
			h.deployments.Store(dep.ID, &Deployment{ID: dep.ID, Status: "ready"})
		},
		"the kubeconfig is gone": func(t *testing.T, _ *Handler, dep *Deployment) {
			if err := os.Remove(dep.Result.KubeconfigPath); err != nil {
				t.Fatal(err)
			}
		},
		"this is the installation itself": func(t *testing.T, _ *Handler, dep *Deployment) {
			t.Setenv("SOVEREIGN_FQDN", dep.Request.SovereignFQDN)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("SOVEREIGN_FQDN", "")
			h, _ := sov340Handler(t, t.TempDir())
			kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
			if err := os.WriteFile(kubeconfig, []byte("not read\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			dep := &Deployment{ID: "0123456789abcdef", Status: "ready", Request: provisioner.Request{SovereignFQDN: "t99.example.test"},
				Result: &provisioner.Result{SovereignFQDN: "t99.example.test", KubeconfigPath: kubeconfig, HandoverFiredAt: &now}}
			h.deployments.Store(dep.ID, dep)
			end(t, h, dep)
			if got, want := installationLoop(h, dep).Due(), name == ""; got != want {
				t.Errorf("due = %t, want %t", got, want)
			}
		})
	}
}
