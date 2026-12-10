package handler

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

// recordStatusPatches records the .data of every patch sent to the cutover
// status ConfigMap, in order.
func recordStatusPatches(t *testing.T, client *fake.Clientset) func() []map[string]string {
	t.Helper()
	var mu sync.Mutex
	var seen []map[string]string
	client.PrependReactor("patch", "configmaps", func(a clienttesting.Action) (bool, k8sruntime.Object, error) {
		pa, ok := a.(clienttesting.PatchAction)
		if !ok || pa.GetName() != cutoverStatusConfigMapName() {
			return false, nil, nil
		}
		var body struct {
			Data map[string]string `json:"data"`
		}
		if err := json.Unmarshal(pa.GetPatch(), &body); err != nil {
			t.Errorf("status patch is not JSON: %v", err)
			return false, nil, nil
		}
		mu.Lock()
		seen = append(seen, body.Data)
		mu.Unlock()
		return false, nil, nil
	})
	return func() []map[string]string {
		mu.Lock()
		defer mu.Unlock()
		return append([]map[string]string(nil), seen...)
	}
}

// checkCompleteCarriesIndependent fails when no patch set cutoverComplete
// "true", or when one set it without phase Independent in the same patch.
func checkCompleteCarriesIndependent(t *testing.T, patches []map[string]string) {
	t.Helper()
	completes := 0
	for i, p := range patches {
		if p["cutoverComplete"] != "true" {
			continue
		}
		completes++
		if p["phase"] != "Independent" {
			t.Errorf("patch %d sets cutoverComplete=true with phase=%q, want Independent in the same update", i, p["phase"])
		}
	}
	if completes == 0 {
		t.Fatalf("no status patch set cutoverComplete=true; patches=%v", patches)
	}
}

// TestPhaseIndependentWrittenWithCutoverComplete: the success tail of the
// engine writes phase Independent in the same status update that records
// cutoverComplete "true", and the phase replaces HandedOver.
func TestPhaseIndependentWrittenWithCutoverComplete(t *testing.T) {
	statusCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: cutoverStatusConfigMapName(), Namespace: cutoverTestNS},
		Data:       map[string]string{"cutoverComplete": "false", "registriesYamlActive": "v2", "phase": "HandedOver"},
	}
	h, client := fakeHandlerWithCutover(t, statusCM)
	installJobReactor(t, client, batchv1.JobComplete)
	ob, _ := newFakeOpenbao(t)
	h.openbao = ob
	patches := recordStatusPatches(t, client)

	steps := []cutoverStep{
		{stepName: "only-step", order: 1, mode: cutoverModeJob, podSpec: minimalPodSpec(t)},
	}
	h.runCutover(context.Background(), &cutoverDeps{core: client, ns: cutoverTestNS}, steps, false)

	checkCompleteCarriesIndependent(t, patches())
	cm, err := client.CoreV1().ConfigMaps(cutoverTestNS).Get(context.Background(),
		cutoverStatusConfigMapName(), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read status: %v", err)
	}
	if cm.Data["cutoverComplete"] != "true" || cm.Data["phase"] != "Independent" {
		t.Errorf("status cutoverComplete=%q phase=%q, want true and Independent", cm.Data["cutoverComplete"], cm.Data["phase"])
	}
}

// TestPhaseIndependentKeptOnTheSealBackfill: when a chart upgrade reverted
// the status ConfigMap but the durable seal exists, the backfill that writes
// cutoverComplete "true" back also writes phase Independent.
func TestPhaseIndependentKeptOnTheSealBackfill(t *testing.T) {
	revertedCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: cutoverStatusConfigMapName(), Namespace: cutoverTestNS},
		Data:       map[string]string{"cutoverComplete": "false"},
	}
	h, client := fakeHandlerWithCutover(t, revertedCM)
	ob, store := newFakeOpenbao(t)
	h.openbao = ob
	if err := h.sealCutoverComplete(context.Background(), "2026-01-01T00:00:00Z", "2026-01-01T01:00:00Z"); err != nil {
		t.Fatalf("seal: %v", err)
	}
	if !store.hasCutoverSeal() {
		t.Fatalf("the fake store holds no seal")
	}
	patches := recordStatusPatches(t, client)

	res, err := h.spawnCutoverEngine(context.Background(), &cutoverDeps{core: client, ns: cutoverTestNS}, "internal")
	if err != nil {
		t.Fatalf("spawnCutoverEngine: %v", err)
	}
	if res.outcome != cutoverSpawnAlreadyComplete {
		t.Fatalf("outcome = %v, want cutoverSpawnAlreadyComplete", res.outcome)
	}
	checkCompleteCarriesIndependent(t, patches())
}

// statusPhase reads cutoverComplete and phase of the status ConfigMap.
func statusPhase(t *testing.T, client *fake.Clientset) (string, string) {
	t.Helper()
	cm, err := client.CoreV1().ConfigMaps(cutoverTestNS).Get(context.Background(),
		cutoverStatusConfigMapName(), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read status: %v", err)
	}
	return cm.Data["cutoverComplete"], cm.Data["phase"]
}

// TestPhaseIndependentKeptOnTheResumeSealBackfill: on start, when a chart
// upgrade reverted the status ConfigMap but the durable seal exists, the
// resume backfill that writes cutoverComplete "true" back also writes phase
// Independent in the same update.
func TestPhaseIndependentKeptOnTheResumeSealBackfill(t *testing.T) {
	revertedCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: cutoverStatusConfigMapName(), Namespace: cutoverTestNS},
		Data:       map[string]string{"cutoverComplete": "false", "cutoverStartedAt": ""},
	}
	h, client := fakeHandlerWithCutover(t, revertedCM)
	ob, store := newFakeOpenbao(t)
	h.openbao = ob
	store.seedCutoverSeal("2026-01-01T00:00:00Z", "2026-01-01T01:00:00Z")
	patches := recordStatusPatches(t, client)

	h.ResumeInterruptedCutover(context.Background())

	checkCompleteCarriesIndependent(t, patches())
	if complete, phase := statusPhase(t, client); complete != "true" || phase != "Independent" {
		t.Errorf("status cutoverComplete=%q phase=%q, want true and Independent", complete, phase)
	}
}

// TestPhaseIndependentBackfilledOnStartForAFinishedCutover: a Sovereign whose
// cutover finished before the engine wrote the phase (cutoverComplete "true",
// no phase) gets phase Independent on start, sealed or not, and a second start
// writes nothing more.
func TestPhaseIndependentBackfilledOnStartForAFinishedCutover(t *testing.T) {
	for _, sealed := range []bool{false, true} {
		finishedCM := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: cutoverStatusConfigMapName(), Namespace: cutoverTestNS},
			Data:       map[string]string{"cutoverComplete": "true", "cutoverStartedAt": "2026-01-01T00:00:00Z"},
		}
		h, client := fakeHandlerWithCutover(t, finishedCM)
		if sealed {
			ob, store := newFakeOpenbao(t)
			h.openbao = ob
			store.seedCutoverSeal("2026-01-01T00:00:00Z", "2026-01-01T01:00:00Z")
		}
		patches := recordStatusPatches(t, client)

		h.ResumeInterruptedCutover(context.Background())
		if complete, phase := statusPhase(t, client); complete != "true" || phase != "Independent" {
			t.Errorf("sealed=%v: status cutoverComplete=%q phase=%q, want true and Independent", sealed, complete, phase)
		}
		first := len(patches())
		if first != 1 {
			t.Errorf("sealed=%v: first start sent %d status patches, want 1: %v", sealed, first, patches())
		}

		h.ResumeInterruptedCutover(context.Background())
		if again := len(patches()) - first; again != 0 {
			t.Errorf("sealed=%v: second start sent %d status patches, want 0 (the backfill runs once)", sealed, again)
		}
	}
}

// TestPhaseIndependentNeverWithoutCutoverComplete: a status without
// cutoverComplete "true" (never started, or not finished) is not given the
// phase on start.
func TestPhaseIndependentNeverWithoutCutoverComplete(t *testing.T) {
	for _, data := range []map[string]string{
		{"cutoverComplete": "false", "cutoverStartedAt": ""},
		{"cutoverStartedAt": ""},
	} {
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: cutoverStatusConfigMapName(), Namespace: cutoverTestNS},
			Data:       data,
		}
		h, client := fakeHandlerWithCutover(t, cm)
		patches := recordStatusPatches(t, client)

		h.ResumeInterruptedCutover(context.Background())

		for i, p := range patches() {
			if _, ok := p["phase"]; ok {
				t.Errorf("status %v: patch %d writes phase %q, want no phase without cutoverComplete true", data, i, p["phase"])
			}
		}
		if _, phase := statusPhase(t, client); phase != "" {
			t.Errorf("status %v: phase = %q after start, want none", data, phase)
		}
	}
}
