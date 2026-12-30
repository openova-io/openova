package handler

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/kubeconfigroute"
)

// A region that is still installing when the hand-over fires reports in while
// the export waits for it. Nothing else is admitted after the hand-over.
func TestLateRegionReportsInAfterTheHandover(t *testing.T) {
	h, dir, id, bearer := makePutFixture(t, "phase1-watching")
	t.Setenv("CATALYST_K8SCACHE_KUBECONFIGS_DIR", dir)
	t.Setenv("CATALYST_D16_EXPORT_FILE_WAIT_SECONDS", "60")
	t.Setenv("CATALYST_D16_EXPORT_FILE_POLL_SECONDS", "1")
	sovereign := &fakeChrootServer{}
	srv := httptest.NewServer(sovereign.handler())
	t.Cleanup(srv.Close)
	t.Cleanup(swapSecondaryKubeconfigForwardClient(func() *http.Client {
		return &http.Client{Timeout: 5 * time.Second, Transport: newRoundTripperToServer(srv)}
	}))
	h.k8sCache = newK8sCacheForUnreachableClusters(t)
	h.SetHandoverSigner(loadTestSigner(t))
	dep := setRegions(t, h, id, "fsn1", "hel1", "nbg1")
	dep.OwnerEmail = "owner@example.com"

	put := func(region string) int {
		r := putReq(t, id, bearer, []byte(validKubeconfigYAML))
		if region != "" {
			r = withRegion(r, region)
		}
		w := httptest.NewRecorder()
		h.PutKubeconfig(w, r)
		return w.Code
	}
	post := func(region string) int {
		raw, _ := json.Marshal(map[string]string{"deploymentId": id, "regionKey": region, "kubeconfigYaml": secondaryKubeconfigFixture})
		r := httptest.NewRequest(http.MethodPost, "/api/v1/sovereign/secondary-kubeconfig", bytes.NewReader(raw))
		r.Header.Set("Authorization", "Bearer "+bearer)
		w := httptest.NewRecorder()
		h.HandleSovereignSecondaryKubeconfig(w, r)
		return w.Code
	}
	if code := put("hel1-1"); code/100 != 2 {
		t.Fatalf("hel1-1 before the hand-over: %d", code)
	}
	early := filepath.Join(dir, id+"-hel1-1.yaml")
	past := time.Now().Add(-time.Minute)
	if err := os.Chtimes(early, past, past); err != nil {
		t.Fatal(err)
	}

	locked(dep, func() { dep.Status = "ready" })
	h.fireHandover(dep)

	for _, region := range []string{"", "fsn1", "fsn1-0", "hel1", "hel1-1", "hel1-2", "nbg1", "nbg1-0", "nbg1-1"} {
		if code := put(region); code != http.StatusForbidden {
			t.Errorf("put %q after the hand-over: %d, want 403", region, code)
		}
	}
	if code := post("hel1-1"); code != http.StatusForbidden {
		t.Errorf("post of a region that had reported in: %d, want 403", code)
	}
	w := httptest.NewRecorder()
	h.PutCloudInitLog(w, putReq(t, id, bearer, []byte("a log")))
	if w.Code != http.StatusForbidden {
		t.Errorf("the log after the hand-over: %d, want 403", w.Code)
	}

	// The late region: first the plain upload, then the full one.
	if code := put("nbg1-2"); code/100 != 2 {
		t.Errorf("put of the late region: %d, want 2xx", code)
	}
	if code := post("nbg1-2"); code/100 != 2 {
		t.Errorf("post of the late region: %d, want 2xx", code)
	}
	if _, err := os.Stat(filepath.Join(dir, id+"-nbg1-2.yaml")); err != nil {
		t.Errorf("the export waits for this file: %v", err)
	}
	if !waitForRegionPost(sovereign, "nbg1-2", 10*time.Second) {
		t.Error("the Sovereign never got its late region")
	}

	// The record read again inside the wait still knows the late region.
	if got := fromRecord(dep.toRecord()).kubeconfigBearerHash; got == "" {
		t.Error("a restart inside the wait lost the bearer of the late region")
	}

	// After the wait the bearer is gone for every region.
	dep.mu.Lock()
	old := time.Now().Add(-kubeconfigroute.FileWait() - time.Second)
	dep.Result.HandoverFiredAt = &old
	dep.mu.Unlock()
	if code := post("nbg1-2"); code != http.StatusForbidden {
		t.Errorf("post after the wait: %d, want 403", code)
	}
	if got := fromRecord(dep.toRecord()).kubeconfigBearerHash; got != "" {
		t.Error("a restart after the wait gave the bearer back")
	}
}
