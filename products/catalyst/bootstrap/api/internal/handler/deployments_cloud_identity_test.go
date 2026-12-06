package handler

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/pdm"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// SOV-405: a create refuses mode minted on a pack that cannot mint and takes
// no cloudIdentity from a body; the deployment keeps the identity an event
// carries through events without one; a restart's error names a key not revoked.
func TestCloudIdentity_CreateRecordAndRestart(t *testing.T) {
	t.Setenv("CATALYST_EGRESS_CIDRS", "192.0.2.10/32")
	t.Setenv("DYNADOT_MANAGED_DOMAINS", "")
	t.Setenv("CATALYST_HARBOR_ROBOT_TOKEN", "harbor_TEST_PLACEHOLDER")
	pdm.ResetManagedDomains()
	h, _ := makeStoreHandler(t)
	for mode, want := range map[string]int{"minted": http.StatusBadRequest, "rotated": http.StatusBadRequest, "supplied": http.StatusCreated} {
		w := createOn(h, bytes.Replace(createBodyOf("k8s.acme.io"), []byte("{"), []byte(`{"cloudCredentialMode":"`+mode+`","cloudIdentity":{"identity":"forged","keyId":"forged"},`), 1))
		var resp struct{ ID, Field string }
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || w.Code != want || mode != "supplied" && resp.Field != "cloudCredentialMode" {
			t.Fatalf("mode %s: %d %s", mode, w.Code, w.Body)
		}
		if mode == "supplied" {
			waitForGoroutine(t, h, resp.ID)
			if rec, err := h.store.Load(resp.ID); err != nil || rec.Request.CloudIdentity != (provisioner.CloudIdentity{}) || rec.Request.CloudCredentialMode != mode {
				t.Errorf("the record holds mode %q, the identity of the body: %+v %v", rec.Request.CloudCredentialMode, rec.Request.CloudIdentity, err)
			}
		}
	}
	dep := makeDeployment(t, h, "sov0405")
	for i, ev := range []provisioner.Event{{CloudIdentity: provisioner.CloudIdentity{Identity: "sov-0405", KeyID: "k1"}}, {Phase: "tofu-apply"}, {CloudIdentity: provisioner.CloudIdentity{Identity: "sov-0405", KeyID: "k1", Revoked: true}}} {
		h.recordEventAndPersist(dep, ev)
		rec, err := h.store.Load("sov0405")
		named := strings.Contains(fromRecord(rec).Error, " The key k1 of the cloud identity sov-0405 minted for it was not revoked; the wipe of this deployment retires it.")
		if err != nil || named == (i == 2) || rec.Status != "provisioning" {
			t.Errorf("event %d: %v, error %q", i, err, fromRecord(rec).Error)
		}
	}
}
