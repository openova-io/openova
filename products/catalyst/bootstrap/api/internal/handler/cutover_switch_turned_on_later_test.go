package handler

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TestCutoverStartsWhenTheHandoverSwitchIsTurnedOnLater: a Sovereign created with
// CATALYST_FIRE_CUTOVER_ON_HANDOVER=false is handed over and starts no cutover.
// The switch is read when the API starts, so setting it to true rolls the API: the
// new process, on the same recorded status, starts the cutover by itself.
func TestCutoverStartsWhenTheHandoverSwitchIsTurnedOnLater(t *testing.T) {
	warmup := cutoverReconcileWarmup
	cutoverReconcileWarmup = time.Millisecond
	t.Cleanup(func() { cutoverReconcileWarmup = warmup })
	t.Setenv("CATALYST_CUTOVER_RECONCILE_INTERVAL", "5ms")

	first, cluster := fakeHandlerWithCutover(t,
		makeCutoverStepCM("cutover-step-01-x", "x", 1, cutoverModeJob, minimalPodSpecYAML, ""),
		&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: cutoverStatusConfigMapName(), Namespace: cutoverTestNS},
			Data:       map[string]string{"cutoverComplete": "false", "cutoverStartedAt": ""},
		})
	bao, _ := newFakeOpenbao(t)
	fires := make(chan string, 100)
	// start wires a handler as one API process and runs its reconciler; stop ends it.
	start := func(h *Handler) (stop context.CancelFunc) {
		h.openbao = bao
		h.spawnCutoverEngineFn = func(_ context.Context, _ *cutoverDeps, source string) (cutoverSpawnResult, error) {
			select {
			case fires <- source:
			default:
			}
			return cutoverSpawnResult{outcome: cutoverSpawnStarted}, nil
		}
		ctx, cancel := context.WithCancel(context.Background())
		h.StartCutoverReconciler(ctx)
		return cancel
	}

	t.Setenv(envFireCutoverOnHandover, "false")
	stop := start(first)
	body, err := json.Marshal(tofuArchiveRequest{
		DeploymentID:  "dep-1",
		SovereignFQDN: "alpha.example.org",
		Files:         map[string]string{"terraform.tfstate": base64.StdEncoding.EncodeToString([]byte(`{"v":1}`))},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	first.ReceiveTofuArchive(rec, httptest.NewRequest(http.MethodPost, "/api/v1/handover/tofu-archive", bytes.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("hand-over = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	select {
	case source := <-fires:
		t.Fatalf("the switch is false and a cutover started, source %q", source)
	case <-time.After(100 * time.Millisecond): // 20 intervals
	}
	stop()

	t.Setenv(envFireCutoverOnHandover, "true")
	second, _ := fakeHandlerWithCutover(t)
	second.SetCutoverDepsFactory(func() (*cutoverDeps, error) {
		return &cutoverDeps{core: cluster, ns: cutoverTestNS}, nil
	})
	defer start(second)()
	select {
	case source := <-fires:
		if source != "reconcile" {
			t.Fatalf("source = %q, want reconcile", source)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the switch is true after the hand-over and no cutover started")
	}
}
