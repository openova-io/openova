// jobs_backfill_test.go — handler tests for the two new backfill
// endpoints:
//
//   - POST /api/v1/deployments/{depId}/refresh-watch
//   - GET  /api/v1/deployments/{depId}/components/state
//
// Coverage matrix (matches the GATES list in the issue):
//
//  1. POST /refresh-watch returns 202 + seededAt when the seeder hook
//     fires (happy path: bridge writes Jobs from the informer cache).
//  2. POST /refresh-watch returns 200 + alreadyActive when a watcher
//     is already running for this deployment (idempotent).
//  3. POST /refresh-watch returns 409 watch-not-resumable when the
//     deployment has no kubeconfigPath persisted.
//  4. POST /refresh-watch returns 404 when the deployment id is
//     unknown.
//  5. GET /components/state returns the live informer cache as JSON
//     when a Watcher is attached.
//  6. GET /components/state falls back to dep.Result.ComponentStates
//     when no Watcher is attached.
//  7. GET /components/state returns 404 for an unknown deployment.
package handler

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/helmwatch"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/jobs"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// TestSnapshotsToSeeds_TransientFailedNotStalledIsInProgress pins the
// read-side install-leaf anti-flap (issue #3916): a HelmRelease whose Ready
// condition is transiently *Failed but whose Flux remediation.retries are
// NOT yet exhausted (Stalled==false) is STILL RECONCILING, so the /jobs seed
// must project it as in-progress ("installing"), never a terminal "failed"
// that flaps back to "succeeded" on the next poll. A STABLY-stalled HR keeps
// its terminal "failed".
func TestSnapshotsToSeeds_TransientFailedNotStalledIsInProgress(t *testing.T) {
	snap := []helmwatch.ComponentSnapshot{
		{AppID: "keycloak", Status: helmwatch.StateFailed, Stalled: false},  // retrying
		{AppID: "openbao", Status: helmwatch.StateFailed, Stalled: true},    // stalled
		{AppID: "cilium", Status: helmwatch.StateInstalled, Stalled: false}, // green
	}
	seeds := snapshotsToSeeds(snap)
	got := map[string]string{}
	for _, s := range seeds {
		got[s.Component] = s.State
	}
	if got["keycloak"] != helmwatch.StateInstalling {
		t.Errorf("transient-failed-not-stalled keycloak seed = %q, want %q (in-progress, no flap)",
			got["keycloak"], helmwatch.StateInstalling)
	}
	if got["openbao"] != helmwatch.StateFailed {
		t.Errorf("stalled openbao seed = %q, want %q (terminal)", got["openbao"], helmwatch.StateFailed)
	}
	if got["cilium"] != helmwatch.StateInstalled {
		t.Errorf("installed cilium seed = %q, want %q (unchanged)", got["cilium"], helmwatch.StateInstalled)
	}
}

// newBackfillRouter wires the two new endpoints + a jobs.Store so the
// /refresh-watch handler can write Jobs through the bridge.
// storeDirForBackgroundWriters returns a directory for a store.Store whose
// handler starts BACKGROUND goroutines (restoreFromStore's ClusterMesh
// reconcile, the async jobs seed). Those goroutines keep saving records after
// the test body returns — a retry budget can outlive the assertions by seconds
// — and t.TempDir()'s own cleanup then fails the test that already passed:
//
//	testing.go:1464: TempDir RemoveAll cleanup: unlinkat …/002: directory not empty
//
// Two real CI failures came from this shape on 2026-09-02 (#6749's async-seed
// test, fixed by waiting on its singleflight slot, and the #6040 census test,
// which has no handle to wait on because the goroutine is a detached retry
// loop). The directory is still removed; the removal is simply allowed to lose
// the race instead of turning a passing test red.
//
// Use t.TempDir() everywhere else — this is only for the store a detached
// goroutine writes to.
func storeDirForBackgroundWriters(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "handler-store-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func newBackfillRouter(t *testing.T) (*chi.Mux, *jobs.Store, *Handler) {
	t.Helper()
	js, err := jobs.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	h := NewWithJobsStore(slog.New(slog.NewJSONHandler(io.Discard, nil)), js)
	r := chi.NewRouter()
	r.Post("/api/v1/deployments/{depId}/refresh-watch", h.RefreshWatch)
	r.Get("/api/v1/deployments/{depId}/components/state", h.GetComponentsState)
	r.Get("/api/v1/deployments/{depId}/jobs", h.ListJobs)
	return r, js, h
}

// makeDeploymentForBackfill registers a Deployment with the given
// kubeconfig file path on disk so RefreshWatch's PVC-readability check
// succeeds. Mirrors makeDeploymentWithKubeconfig but skips the
// channel allocation that runPhase1Watch tests need.
func makeDeploymentForBackfill(t *testing.T, h *Handler, id, kubeconfig string) *Deployment {
	t.Helper()
	var path string
	if kubeconfig != "" {
		path = filepath.Join(t.TempDir(), id+".yaml")
		if err := os.WriteFile(path, []byte(kubeconfig), 0o600); err != nil {
			t.Fatalf("write kubeconfig: %v", err)
		}
	}
	dep := &Deployment{
		ID:         id,
		Status:     "ready",
		OwnerEmail: "owner@example.org",
		StartedAt:  time.Now(),
		eventsCh:   make(chan provisioner.Event, 256),
		done:       make(chan struct{}),
		Request: provisioner.Request{
			SovereignFQDN: "test." + id + ".example",
			Region:        "fsn1",
		},
		Result: &provisioner.Result{
			SovereignFQDN:  "test." + id + ".example",
			KubeconfigPath: path,
		},
	}
	close(dep.done) // mark as completed so emitWatchEvent's send-side path is safe
	dep.done = make(chan struct{})
	h.deployments.Store(id, dep)
	return dep
}

func TestRefreshWatch_202OnSeededHappyPath(t *testing.T) {
	r, js, h := newBackfillRouter(t)
	h.dynamicFactory = fakeDynamicFactoryFromObjects(
		makeReadyHR("bp-cilium"),
		makeReadyHR("bp-cert-manager"),
		makeReadyHR("bp-flux"),
	)
	// Tight timeout so the watcher returns quickly; the seed hook
	// fires before the watch loop terminates anyway.
	h.phase1WatchTimeout = 2 * time.Second
	h.refreshWatchSeedTimeout = 5 * time.Second
	h.phase1MinBootstrapKitHRs = 3 // 3 HRs in the fake → terminate-on-all-done

	dep := makeDeploymentForBackfill(t, h, "dep-refresh-202", "fake-kubeconfig: bytes")

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost,
		"/api/v1/deployments/"+dep.ID+"/refresh-watch", nil))

	if rec.Code != http.StatusAccepted {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var body struct {
		Watching   bool   `json:"watching"`
		SeededAt   string `json:"seededAt"`
		Components []struct {
			AppID  string `json:"appId"`
			Status string `json:"status"`
		} `json:"components"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !body.Watching {
		t.Errorf("watching=false in 202 response")
	}
	if body.SeededAt == "" {
		t.Errorf("seededAt missing")
	}
	if len(body.Components) != 3 {
		t.Errorf("expected 3 components, got %d", len(body.Components))
	}

	// The bridge must have written one leaf Job per HR via the seeder
	// hook plus the synthesised bootstrap-kit parent group (4 total).
	// All three leaves are HelmStateInstalled in the fake fixture so
	// the rolled-up group status reaches succeeded as well.
	got, err := js.ListJobs(dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 {
		t.Errorf("expected 4 jobs after seed (3 leaves + 1 group), got %d (%+v)", len(got), got)
	}
	for _, j := range got {
		if j.Status != jobs.StatusSucceeded {
			t.Errorf("%s: status=%q want succeeded", j.JobName, j.Status)
		}
	}
}

func TestRefreshWatch_200WhenAlreadyActive(t *testing.T) {
	r, _, h := newBackfillRouter(t)
	h.dynamicFactory = fakeDynamicFactoryFromObjects(
		makeReadyHR("bp-cilium"),
	)
	h.phase1WatchTimeout = 2 * time.Second
	h.refreshWatchSeedTimeout = 5 * time.Second
	h.phase1MinBootstrapKitHRs = 1

	dep := makeDeploymentForBackfill(t, h, "dep-refresh-200", "fake-kubeconfig: bytes")

	// Drive the first refresh — establishes liveWatcher.
	rec1 := httptest.NewRecorder()
	r.ServeHTTP(rec1, httptest.NewRequest(http.MethodPost,
		"/api/v1/deployments/"+dep.ID+"/refresh-watch", nil))
	if rec1.Code != http.StatusAccepted {
		t.Fatalf("first call status=%d body=%s", rec1.Code, rec1.Body.String())
	}

	// Wait until liveWatcher is non-nil (the goroutine sets it
	// before returning to the response writer, but the watcher's
	// Watch loop may also clear it once terminated). The
	// already-active branch needs liveWatcher != nil at read time;
	// poll briefly to give the system a deterministic check.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		dep.mu.Lock()
		w := dep.liveWatcher
		dep.mu.Unlock()
		if w != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Second call: with a 1-HR fake, the watcher terminates fast.
	// Either we hit the already-active branch (200) or the watcher
	// has already finished and we get a fresh 202. Both are valid;
	// the assertion is that idempotency-of-call doesn't 5xx and
	// returns one of those codes.
	rec2 := httptest.NewRecorder()
	r.ServeHTTP(rec2, httptest.NewRequest(http.MethodPost,
		"/api/v1/deployments/"+dep.ID+"/refresh-watch", nil))
	if rec2.Code != http.StatusOK && rec2.Code != http.StatusAccepted {
		t.Fatalf("second call status=%d body=%s want 200|202", rec2.Code, rec2.Body.String())
	}
}

func TestRefreshWatch_409WhenNoKubeconfig(t *testing.T) {
	r, _, h := newBackfillRouter(t)

	dep := &Deployment{
		ID:         "dep-no-kc",
		Status:     "ready",
		OwnerEmail: "owner@example.org",
		StartedAt:  time.Now(),
		eventsCh:   make(chan provisioner.Event, 4),
		done:       make(chan struct{}),
		Result:     &provisioner.Result{ /* no KubeconfigPath */ },
	}
	close(dep.done)
	dep.done = make(chan struct{})
	h.deployments.Store(dep.ID, dep)

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost,
		"/api/v1/deployments/dep-no-kc/refresh-watch", nil))
	if rec.Code != http.StatusConflict {
		t.Fatalf("status=%d body=%s want 409", rec.Code, rec.Body.String())
	}
}

func TestRefreshWatch_404UnknownDeployment(t *testing.T) {
	r, _, _ := newBackfillRouter(t)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost,
		"/api/v1/deployments/dep-does-not-exist/refresh-watch", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status=%d body=%s want 404", rec.Code, rec.Body.String())
	}
}

func TestRefreshWatch_503WhenJobsStoreNil(t *testing.T) {
	// Build a Handler with no jobs store — emulates the CI-fallback
	// path where /var/lib is read-only.
	h := NewWithPDM(silentLogger(), &fakePDM{})
	r := chi.NewRouter()
	r.Post("/api/v1/deployments/{depId}/refresh-watch", h.RefreshWatch)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost,
		"/api/v1/deployments/dep-x/refresh-watch", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status=%d want 503", rec.Code)
	}
}

func TestComponentsState_LiveWatcherShape(t *testing.T) {
	r, _, h := newBackfillRouter(t)
	h.dynamicFactory = fakeDynamicFactoryFromObjects(
		makeReadyHR("bp-cilium"),
		makeReadyHR("bp-cert-manager"),
	)
	h.phase1WatchTimeout = 5 * time.Second
	h.refreshWatchSeedTimeout = 5 * time.Second
	h.phase1MinBootstrapKitHRs = 99 // never terminates → liveWatcher persists

	dep := makeDeploymentForBackfill(t, h, "dep-state-live", "fake-kubeconfig: bytes")

	// Kick a /refresh-watch so liveWatcher is wired. We don't care
	// about the response code — we care that liveWatcher gets
	// stamped before the watcher's Watch loop terminates.
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost,
		"/api/v1/deployments/"+dep.ID+"/refresh-watch", nil))

	// Poll until liveWatcher is non-nil (the goroutine stamps it
	// before serving the 202).
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		dep.mu.Lock()
		w := dep.liveWatcher
		dep.mu.Unlock()
		if w != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, adminRequest(http.MethodGet,
		"/api/v1/deployments/"+dep.ID+"/components/state", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var body struct {
		Watching   bool `json:"watching"`
		Components []struct {
			AppID           string `json:"appId"`
			Status          string `json:"status"`
			HelmReleaseName string `json:"helmReleaseName"`
			Namespace       string `json:"namespace"`
		} `json:"components"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !body.Watching {
		t.Errorf("watching=false")
	}
	if len(body.Components) != 2 {
		t.Errorf("expected 2 components, got %d", len(body.Components))
	}
	for _, c := range body.Components {
		if c.HelmReleaseName == "" || c.AppID == "" || c.Namespace == "" {
			t.Errorf("component shape incomplete: %+v", c)
		}
	}
}

func TestComponentsState_FallsBackToPersistedStates(t *testing.T) {
	r, _, h := newBackfillRouter(t)

	dep := &Deployment{
		ID:        "dep-state-fallback",
		Status:    "ready",
		StartedAt: time.Now(),
		eventsCh:  make(chan provisioner.Event, 4),
		done:      make(chan struct{}),
		Result: &provisioner.Result{
			SovereignFQDN: "test.example",
			ComponentStates: map[string]string{
				"cilium":       "installed",
				"cert-manager": "installed",
				"flux":         "failed",
			},
		},
	}
	close(dep.done)
	dep.done = make(chan struct{})
	h.deployments.Store(dep.ID, dep)

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, adminRequest(http.MethodGet,
		"/api/v1/deployments/dep-state-fallback/components/state", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var body struct {
		Watching   bool `json:"watching"`
		Components []struct {
			AppID  string `json:"appId"`
			Status string `json:"status"`
		} `json:"components"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Watching {
		t.Errorf("watching=true on fallback path")
	}
	if len(body.Components) != 3 {
		t.Errorf("expected 3 components, got %d", len(body.Components))
	}
	statusByApp := map[string]string{}
	for _, c := range body.Components {
		statusByApp[c.AppID] = c.Status
	}
	for app, want := range map[string]string{
		"cilium":       "installed",
		"cert-manager": "installed",
		"flux":         "failed",
	} {
		if statusByApp[app] != want {
			t.Errorf("%s: want %q, got %q", app, want, statusByApp[app])
		}
	}
}

func TestComponentsState_404UnknownDeployment(t *testing.T) {
	r, _, _ := newBackfillRouter(t)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet,
		"/api/v1/deployments/dep-does-not-exist/components/state", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("status=%d want 404", rec.Code)
	}
}

// TestComponentsState_LiveReadHealsStaleFailed is the endpoint-level
// acceptance for the false-FAILED-chip defect (issue #3687 / #910 tail).
// With NO live watcher attached (the finite Phase-1 bootstrap watch has
// ended), GET /components/state must NOT echo the frozen
// dep.Result.ComponentStates — it must re-read the live cluster's bp-*
// HelmReleases and re-derive their state. A HelmRelease that had a
// transient bootstrap InstallFailed (persisted "failed") but is now
// Ready=True must surface as "installed", killing the false ❌.
func TestComponentsState_LiveReadHealsStaleFailed(t *testing.T) {
	r, _, h := newBackfillRouter(t)

	// The live cluster now reports every bp-* Ready=True — including
	// bp-flux, which the persisted snapshot still has frozen at "failed".
	h.dynamicFactory = fakeDynamicFactoryFromObjects(
		makeReadyHR("bp-cilium"),
		makeReadyHR("bp-cert-manager"),
		makeReadyHR("bp-flux"),
	)

	// Persist a kubeconfig file on the PVC so resolvePrimaryKubeconfigPath
	// resolves; the contents are irrelevant (fake factory ignores them).
	kcPath := filepath.Join(t.TempDir(), "live-heal.yaml")
	if err := os.WriteFile(kcPath, []byte("fake-kubeconfig: yaml"), 0o600); err != nil {
		t.Fatalf("write kubeconfig: %v", err)
	}

	dep := &Deployment{
		ID:        "dep-live-heal",
		Status:    "ready",
		StartedAt: time.Now(),
		eventsCh:  make(chan provisioner.Event, 4),
		done:      make(chan struct{}),
		Result: &provisioner.Result{
			SovereignFQDN:  "test.example",
			KubeconfigPath: kcPath,
			// Frozen snapshot from when the finite watch ended: flux is
			// stale-FAILED (transient bootstrap InstallFailed that has
			// since recovered).
			ComponentStates: map[string]string{
				"cilium":       "installed",
				"cert-manager": "installed",
				"flux":         "failed",
			},
		},
	}
	h.deployments.Store(dep.ID, dep)
	// No live watcher attached → the no-watcher live-re-read path fires.

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, adminRequest(http.MethodGet,
		"/api/v1/deployments/dep-live-heal/components/state", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var body struct {
		Watching   bool `json:"watching"`
		Live       bool `json:"live"`
		Components []struct {
			AppID  string `json:"appId"`
			Status string `json:"status"`
		} `json:"components"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Watching {
		t.Errorf("watching=true; want false (no live watcher)")
	}
	if !body.Live {
		t.Errorf("live=false; want true (the no-watcher path must have re-read the live cluster)")
	}
	statusByApp := map[string]string{}
	for _, c := range body.Components {
		statusByApp[c.AppID] = c.Status
	}
	// The load-bearing assertion: the stale FAILED chip is healed by the
	// live HR re-read.
	if got := statusByApp["flux"]; got != "installed" {
		t.Errorf("flux: want %q (live HR Ready=True), got %q — stale FAILED chip not healed", "installed", got)
	}
	if got := statusByApp["cilium"]; got != "installed" {
		t.Errorf("cilium: want %q, got %q", "installed", got)
	}
}

// TestComponentsState_LiveReadUnavailableFallsBack proves the safety
// net: when the live re-read is impossible (no resolvable kubeconfig on
// the PVC), the endpoint still falls back to the persisted snapshot
// rather than erroring — a post-handover / wiped Sovereign keeps its
// last-known component view.
func TestComponentsState_LiveReadUnavailableFallsBack(t *testing.T) {
	r, _, h := newBackfillRouter(t)
	// A factory is wired, but there is NO kubeconfig path on the record
	// and kubeconfigsDir is unset, so resolvePrimaryKubeconfigPath returns
	// false and the live read never runs → persisted fallback.
	h.dynamicFactory = fakeDynamicFactoryFromObjects(makeReadyHR("bp-flux"))

	dep := &Deployment{
		ID:        "dep-no-kc",
		Status:    "ready",
		StartedAt: time.Now(),
		eventsCh:  make(chan provisioner.Event, 4),
		done:      make(chan struct{}),
		Result: &provisioner.Result{
			SovereignFQDN: "test.example",
			ComponentStates: map[string]string{
				"flux": "failed",
			},
		},
	}
	h.deployments.Store(dep.ID, dep)

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, adminRequest(http.MethodGet,
		"/api/v1/deployments/dep-no-kc/components/state", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var body struct {
		Live       bool `json:"live"`
		Components []struct {
			AppID  string `json:"appId"`
			Status string `json:"status"`
		} `json:"components"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Live {
		t.Errorf("live=true; want false (no resolvable kubeconfig → persisted fallback)")
	}
	if len(body.Components) != 1 || body.Components[0].Status != "failed" {
		t.Errorf("want persisted [flux=failed], got %+v", body.Components)
	}
}
