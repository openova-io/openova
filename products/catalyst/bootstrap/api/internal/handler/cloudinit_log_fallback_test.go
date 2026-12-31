package handler

import (
	"net/http"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/firstbootlog"
)

// TestPutCloudInitLogReportsAFallback: a first boot that took an install file
// from the internet is a warning in the deployment's events, once per node and
// file however often the node uploads its log; a boot without one reports nothing.
func TestPutCloudInitLogReportsAFallback(t *testing.T) {
	h, _, id, bearer := cloudInitLogFixture(t)
	val, _ := h.deployments.Load(id)
	dep := val.(*Deployment)

	const clean = "Setting up jq\noci_fetch is written\n"
	const k3s = clean + "oci_fetch: k3s-install:v1.35.10-k3s1 not at the origin (403), fallback https: https://get.k3s.io\n"
	const both = k3s + "[ 12.3] cloud-init: oci_fetch: flux-install:v2.8.8 not at the origin (404), fallback https: https://example.test/install.yaml\n"
	for _, up := range []struct{ node, body string }{{"cp-1", clean}, {"cp-1", k3s}, {"cp-1", both}, {"cp-1", both}, {"cp-2", k3s}} {
		if rec := putCloudInitLog(t, h, id, bearer, up.node, up.body); rec.Code != http.StatusNoContent {
			t.Fatalf("upload of %s: %d %s", up.node, rec.Code, rec.Body)
		}
	}

	var got []string
	for _, ev := range dep.snapshotEvents() {
		if ev.Level != "warn" || ev.Phase != firstbootlog.Phase {
			t.Errorf("event %+v, want a warning of the phase %s", ev, firstbootlog.Phase)
		}
		got = append(got, ev.Message)
	}
	want := []string{
		"First boot of node cp-1: k3s-install:v1.35.10-k3s1 was not at the origin registry (403), so the node took it from the internet",
		"First boot of node cp-1: flux-install:v2.8.8 was not at the origin registry (404), so the node took it from the internet",
		"First boot of node cp-2: k3s-install:v1.35.10-k3s1 was not at the origin registry (403), so the node took it from the internet",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("events:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
