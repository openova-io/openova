package handler

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// TestNew_HoldsRestoredWorkUntilStartRestored proves the construction order cmd/api's
// main relies on. New() restores the store but starts none of the restored deployments'
// work; main then sets its options on the Handler (here the fields the resumed Phase-1
// watch reads) and only StartRestored starts the work. When New() started the resumed
// watch itself, every such write after New() raced the watch's reads
// (phase1WatchConfigForDeployment, buildFluxProbeDynamicClient) under go test -race.
func TestNew_HoldsRestoredWorkUntilStartRestored(t *testing.T) {
	dir := t.TempDir()
	for _, name := range pvcDirEnvs {
		t.Setenv(name, filepath.Join(dir, name))
	}
	kcPath := filepath.Join(dir, "held.yaml")
	if err := os.WriteFile(kcPath, []byte("fake-kubeconfig: yaml"), 0o600); err != nil {
		t.Fatalf("write kubeconfig: %v", err)
	}
	st, err := store.New(filepath.Join(dir, "CATALYST_DEPLOYMENTS_DIR"))
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	if err := st.Save(store.Record{
		ID:        "held",
		Status:    "phase1-watching",
		StartedAt: time.Now().Add(-5 * time.Minute).UTC(),
		Request:   store.RedactedRequest{SovereignFQDN: "held.example", Region: "fsn1"},
		Result:    &provisioner.Result{SovereignFQDN: "held.example", KubeconfigPath: kcPath},
	}); err != nil {
		t.Fatalf("Save: %v", err)
	}

	h := New(silentLogger())

	// main's part: options written after New() returns.
	var built atomic.Int32
	fake := fakeDynamicFactoryFromObjects(
		makeHRWithReady("bp-keycloak", metav1.ConditionUnknown, "Progressing", "Reconciliation in progress"),
	)
	h.dynamicFactory = func(kubeconfig string) (dynamic.Interface, error) {
		if built.Add(1) == 1 && len(phase1WatchesLeft(0)) == 0 { // TestMain looks for a watch left behind by its name
			t.Error("phase1WatchesLeft does not see the running watch")
		}
		return fake(kubeconfig)
	}
	h.phase1WatchTimeout = 400 * time.Millisecond
	h.suppressPostHandoverHooks = true

	val, ok := h.deployments.Load("held")
	if !ok {
		t.Fatal("New() did not restore the record")
	}
	dep := val.(*Deployment)
	dep.mu.Lock()
	started, done := dep.phase1Started, dep.done
	dep.mu.Unlock()
	if started || built.Load() != 0 {
		t.Fatal("New() started the restored Phase-1 watch before StartRestored")
	}

	StartRestored(h)
	// The resumed watch closes done after its last write (markPhase1Done persists into
	// dir), so the test returns only after it, before t.TempDir is removed.
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the resumed Phase-1 watch did not end")
	}

	if built.Load() == 0 {
		t.Fatal("StartRestored did not start the restored Phase-1 watch")
	}
	dep.mu.Lock()
	defer dep.mu.Unlock()
	if dep.Result == nil || dep.Result.Phase1FinishedAt == nil {
		t.Errorf("the resumed watch did not finish: Status=%q", dep.Status)
	}
}
