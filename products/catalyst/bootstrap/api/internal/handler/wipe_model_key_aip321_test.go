package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// AIP-321, AIP-623: the wipe of a deployment asks first for the end of the
// virtual key this Sovereign's model gateway gave the Sovereign wiped. A key
// that could not be ended holds nothing up: the cloud is destroyed, the wipe
// ends wiped, and its record stays, on disk too, with a note that names the
// key's id. The janitor asks again and reaps the record once the key is ended.
func TestWipeRevokesTheModelKey(t *testing.T) {
	const id = "aip321wipe0001"
	bounds := provisioner.SetModelKeyEndBounds(provisioner.ModelKeyEndBounds{Total: 300 * time.Millisecond, First: 20 * time.Millisecond})
	t.Cleanup(func() { provisioner.SetModelKeyEndBounds(*bounds) })
	for _, tc := range []struct {
		name, address string
		err           error
	}{
		{"revoked", "https://models.t1.example.org", nil},
		{"the revoke fails", "https://models.t1.example.org", errors.New("the gateway answered 503")},
		{"the offer is off", "", nil},
		{"the offer is off and the revoke fails", "", errors.New("the registry moved")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("CATALYST_TOFU_WORKDIR", root)
			t.Setenv("CATALYST_MODEL_GATEWAY_URL", tc.address)
			var mu sync.Mutex
			answer, asked := tc.err, 0
			provisioner.SetModelKeyRevoker(func(_ context.Context, fqdn, deploymentID string) error {
				mu.Lock()
				defer mu.Unlock()
				asked++
				if fqdn != "child.t1.example.org" || deploymentID != id {
					t.Errorf("asked for the key of %s %s", fqdn, deploymentID)
				}
				return answer
			})
			t.Cleanup(func() { provisioner.SetModelKeyRevoker(noModelKey) })
			setStub5193Result(&providers.WipeResult{TofuDestroyed: true, VerifiedZeroOrphans: true, KindsRead: []string{"servers"}})
			t.Cleanup(func() { setStub5193Result(nil) })

			st, err := store.New(storeDirForBackgroundWriters(t))
			if err != nil {
				t.Fatal(err)
			}
			h := NewWithStoreAndKubeconfigsDir(silentLogger(), &fakePDM{}, st, t.TempDir())
			dep := &Deployment{
				ID:        id,
				Status:    "failed",
				StartedAt: time.Now().Add(-45 * time.Minute),
				reapAfter: time.Millisecond, // a record without a note leaves the memory at once
				Request: provisioner.Request{
					SovereignFQDN:       "child.t1.example.org",
					DeploymentID:        id,
					SovereignDomainMode: "byo",
					Regions:             []provisioner.RegionSpec{{Provider: stub5193ProviderName, CloudRegion: "test"}},
				},
			}
			h.deployments.Store(dep.ID, dep)
			h.persistDeployment(dep)
			if w := callWipeDeployment(h, dep.ID, "", hetznerWipeBody); w.Code != 202 {
				t.Fatalf("wipe status=%d, want 202: %s", w.Code, w.Body.String())
			}
			waitForWipeDone(t, dep, 60*time.Second)

			report := reportOf(t, dep)
			dep.mu.Lock()
			status, said := dep.Status, dep.Error
			dep.mu.Unlock()
			mu.Lock()
			if asked == 0 {
				t.Error("the revoke was not asked")
			}
			mu.Unlock()
			if status != "wiped" || report["tofuDestroyed"] != true {
				t.Fatalf("status %q, report %v: want wiped and the cloud destroyed whatever the revoke answers", status, report)
			}
			note, _ := report["modelKeyStanding"].(string)
			if tc.err == nil {
				if note != "" || strings.Contains(said, "model key") {
					t.Fatalf("no key stands, but the wipe says %q, %q", note, said)
				}
				return
			}
			for _, want := range []string{"sovereign-" + id, "may still be valid: revoke it at the gateway", tc.err.Error()} {
				if !strings.Contains(note, want) || !strings.Contains(said, want) {
					t.Errorf("report %q and record error %q, want both to say %q", note, said, want)
				}
			}
			time.Sleep(50 * time.Millisecond) // longer than reapAfter
			rec, err := st.Load(id)
			if _, held := h.deployments.Load(id); err != nil || !held || rec.Request.ModelKeyStanding != note || strings.Contains(rec.Error, "ovk_") {
				t.Fatalf("held %v, stored note %q, %v: want the record with its note", held, rec.Request.ModelKeyStanding, err)
			}
			if got := rec.Request.ToProvisionerRequest().ModelKeyStanding; got != note {
				t.Errorf("after a restart the note is %q", got)
			}

			// The note outlives what a person or the janitor asks for while the key stands.
			del := deleteRecordOnly(h, id)
			if del.Code != http.StatusConflict || !strings.Contains(del.Body.String(), "sovereign-"+id) {
				t.Fatalf("record-only delete while the key stands = %d %s, want 409 with the note", del.Code, del.Body)
			}
			if err := h.reapDeployment(id, "wiped-bookkeeping", root); err == nil || !strings.Contains(err.Error(), "sovereign-"+id) {
				t.Fatalf("reap while the key stands = %v, want it refused with the note", err)
			}
			if _, err := st.Load(id); err != nil {
				t.Fatalf("the record is gone while the key stands: %v", err)
			}
			mu.Lock()
			answer = nil
			mu.Unlock()
			if err := h.reapDeployment(id, "wiped-bookkeeping", root); err != nil {
				t.Fatalf("reap once the key is ended = %v", err)
			}
			if _, err := st.Load(id); err == nil {
				t.Fatal("the record outlived the key")
			}
		})
	}
}

// AIP-623: the wipe of a kept wiped record is refused once another deployment
// runs under its name, whose DNS records and allocation it would take.
func TestWipeRefusesAWipedRecordWhoseNameIsHeldAgain(t *testing.T) {
	t.Setenv("CATALYST_TOFU_WORKDIR", t.TempDir())
	h := NewWithPDM(silentLogger(), &fakePDM{})
	for id, status := range map[string]string{"aip623old00001": "wiped", "aip623new00001": "ready"} {
		h.deployments.Store(id, &Deployment{ID: id, Status: status, Request: provisioner.Request{
			SovereignFQDN: "child.t1.example.org", DeploymentID: id, SovereignDomainMode: "byo",
			Regions: []provisioner.RegionSpec{{Provider: stub5193ProviderName, CloudRegion: "test"}},
		}})
	}
	w := callWipeDeployment(h, "aip623old00001", "", hetznerWipeBody)
	if w.Code != 409 || !strings.Contains(w.Body.String(), "aip623new00001") || strings.Contains(w.Body.String(), "delete the record") {
		t.Fatalf("status %d: %s; want 409 naming the deployment that holds the name, and no advice to delete the record", w.Code, w.Body.String())
	}
}

// deleteRecordOnly is DELETE /api/v1/deployments/{id}.
func deleteRecordOnly(h *Handler, id string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	routerForDelete(h).ServeHTTP(w, adminRequest(http.MethodDelete, "/api/v1/deployments/"+id, nil))
	return w
}

// AIP-623: a Sovereign that stands keeps its key: the reap of its record as a
// ghost asks for no revoke. The reap of a wiped or failed one does.
func TestReapEndsTheKeyOfAWipedOrFailedDeploymentOnly(t *testing.T) {
	bounds := provisioner.SetModelKeyEndBounds(provisioner.ModelKeyEndBounds{Total: 300 * time.Millisecond, First: 20 * time.Millisecond})
	t.Cleanup(func() { provisioner.SetModelKeyEndBounds(*bounds) })
	const id = "aip623ghost0001"
	for status, want := range map[string]bool{"ready": false, "handover-complete": false, "adopted": false, "wiped": true, "failed": true} {
		t.Run(status, func(t *testing.T) {
			t.Setenv("CATALYST_JANITOR_DESTRUCTIVE", "true")
			asked := false
			provisioner.SetModelKeyRevoker(func(context.Context, string, string) error { asked = true; return nil })
			t.Cleanup(func() { provisioner.SetModelKeyRevoker(noModelKey) })
			h := NewWithPDM(silentLogger(), &fakePDM{})
			h.deployments.Store(id, &Deployment{ID: id, Status: status, Request: provisioner.Request{SovereignFQDN: "child.t1.example.org", DeploymentID: id}})
			if err := h.reapDeployment(id, "ghost-record-infra-gone", t.TempDir()); err != nil {
				t.Fatal(err)
			}
			if _, held := h.deployments.Load(id); held || asked != want {
				t.Errorf("record held %v, revoke asked %v; want it reaped and asked %v", held, asked, want)
			}
		})
	}
}
