package handler

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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
		recorded      bool
		err           error
		asked         bool
	}{
		{"revoked", "https://models.t1.example.org", false, nil, true},
		{"the revoke fails", "https://models.t1.example.org", false, errors.New("the gateway answered 503"), true},
		{"the offer went off before the wipe", "", true, nil, true},
		{"the offer went off and the revoke fails", "", true, errors.New("the registry moved"), true},
		{"the offer was never on", "", false, errors.New("the registry moved"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("CATALYST_TOFU_WORKDIR", root)
			t.Setenv("CATALYST_MODEL_GATEWAY_URL", tc.address)
			if tc.recorded {
				if err := errors.Join(os.Mkdir(filepath.Join(root, id), 0o700), os.WriteFile(filepath.Join(root, id, "tofu.auto.tfvars.json"), []byte(`{"model_upstream_key":"ovk_child"}`), 0o600)); err != nil {
					t.Fatal(err)
				}
			}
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
			t.Cleanup(func() { provisioner.SetModelKeyRevoker(nil) })
			setStub5193Result(&providers.WipeResult{TofuDestroyed: true, VerifiedZeroOrphans: true})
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
			if (asked > 0) != tc.asked {
				t.Errorf("asked %d times, want asked: %v", asked, tc.asked)
			}
			mu.Unlock()
			if status != "wiped" || report["tofuDestroyed"] != true {
				t.Fatalf("status %q, report %v: want wiped and the cloud destroyed whatever the revoke answers", status, report)
			}
			note, _ := report["modelKeyStanding"].(string)
			if tc.err == nil || !tc.asked {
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

			// Without the working directory the note alone says that a key was given.
			if err := os.RemoveAll(filepath.Join(root, id)); err != nil {
				t.Fatal(err)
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
	if w := callWipeDeployment(h, "aip623old00001", "", hetznerWipeBody); w.Code != 409 || !strings.Contains(w.Body.String(), "aip623new00001") {
		t.Fatalf("status %d: %s; want 409 naming the deployment that holds the name", w.Code, w.Body.String())
	}
}
