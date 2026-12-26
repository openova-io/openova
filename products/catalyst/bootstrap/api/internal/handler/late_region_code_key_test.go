package handler

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A region whose code differs from its cloud region reports in under its code.
// When it does so after the hand-over, the export must still find its file.
func TestLateRegionNamedByItsCodeReachesTheSovereign(t *testing.T) {
	h, dir, id, bearer := makePutFixture(t, "phase1-watching")
	t.Setenv("CATALYST_K8SCACHE_KUBECONFIGS_DIR", dir)
	t.Setenv("CATALYST_D16_EXPORT_FILE_WAIT_SECONDS", "15")
	t.Setenv("CATALYST_D16_EXPORT_FILE_POLL_SECONDS", "1")
	sovereign := &fakeChrootServer{}
	srv := httptest.NewServer(sovereign.handler())
	t.Cleanup(srv.Close)
	t.Cleanup(swapSecondaryKubeconfigForwardClient(func() *http.Client {
		return &http.Client{Timeout: 5 * time.Second, Transport: newRoundTripperToServer(srv)}
	}))
	h.k8sCache = newK8sCacheForUnreachableClusters(t)
	h.SetHandoverSigner(loadTestSigner(t))
	dep := setRegions(t, h, id, "fsn1", "hel1")
	dep.OwnerEmail = "owner@example.com"
	dep.Request.Regions[1].Code = "hel1-b"

	locked(dep, func() { dep.Status = "ready" })
	h.fireHandover(dep)
	// The export lists the directory at its start; the region comes after that.
	time.Sleep(1500 * time.Millisecond)

	raw, err := json.Marshal(map[string]string{"deploymentId": id, "regionKey": "hel1-b-1", "kubeconfigYaml": secondaryKubeconfigFixture})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/api/v1/sovereign/secondary-kubeconfig", bytes.NewReader(raw))
	r.Header.Set("Authorization", "Bearer "+bearer)
	w := httptest.NewRecorder()
	h.HandleSovereignSecondaryKubeconfig(w, r)
	if w.Code/100 != 2 {
		t.Fatalf("post of the late region: %d, want 2xx", w.Code)
	}
	if !waitForRegionPost(sovereign, "hel1-b-1", 10*time.Second) {
		t.Errorf("the Sovereign never got its late region; it got %v", sovereign.regionsPosted())
	}
}
