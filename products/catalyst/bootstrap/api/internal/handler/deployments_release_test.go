// SOV-510: POST /api/v1/deployments decides, once, which release the new
// Sovereign installs (provisioner.AdmitRelease, the last step of AdmitRequest).
// A refusal of the request is answered as a field error of releaseVersion whose
// message starts with the refusal's code and says why; nothing is created.
package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

func TestCreateDeployment_RefusesWhatTheReleaseCheckRefuses(t *testing.T) {
	before := provisioner.Releases
	t.Cleanup(func() { provisioner.Releases = before })
	// A parent installed from Git: it runs no release, and the request names none.
	provisioner.Releases = &provisioner.ReleaseSource{Running: func(context.Context) (string, error) { return "", nil }}
	w := postControlPlaneSourcesRequest(t, "192.0.2.10/32", []string{"198.51.100.0/28"})
	var got map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("answer is not a JSON object: %v: %s", err, w.Body.String())
	}
	if w.Code != http.StatusBadRequest || got["error"] != "invalid-field" || got["field"] != "releaseVersion" ||
		got["message"] != "release-not-named: this parent runs no release of its own (it was installed from Git): the request must name the release to install in releaseVersion" {
		t.Fatalf("status=%d body=%s; want 400 on releaseVersion: release-not-named and its sentence", w.Code, w.Body.String())
	}
}
