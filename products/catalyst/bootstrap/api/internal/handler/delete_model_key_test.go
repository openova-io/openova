package handler

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/removal"
)

// The record-only delete is the one step that closes the record of an
// installation whose account nothing tells, so it is the step that takes up a
// model key which the first wipe could not end: it asks for the key's end, keeps
// the record while the key may live, and closes it once the key is ended. A
// record that no wipe was asked for ends its key the same way.
func TestDelete_EndsTheModelKeyBeforeItClosesTheRecord(t *testing.T) {
	bounds := provisioner.SetModelKeyEndBounds(provisioner.ModelKeyEndBounds{Total: 300 * time.Millisecond, First: 20 * time.Millisecond})
	t.Cleanup(func() { provisioner.SetModelKeyEndBounds(*bounds) })
	for _, wiped := range []bool{true, false} {
		t.Run(map[bool]string{true: "after the first wipe", false: "without a wipe"}[wiped], func(t *testing.T) {
			var mu sync.Mutex
			lives, asked := true, 0
			provisioner.SetModelKeyRevoker(func(context.Context, string, string) error {
				mu.Lock()
				defer mu.Unlock()
				asked++
				if lives {
					return errors.New("the gateway answered 503")
				}
				return nil
			})
			t.Cleanup(func() { provisioner.SetModelKeyRevoker(noModelKey) })
			tries := func() int {
				mu.Lock()
				defer mu.Unlock()
				n := asked
				asked = 0
				return n
			}
			h, dep, records := ownInstallation(t, "dep-unknown-key", "", nil)
			dep.Result = &provisioner.Result{SovereignFQDN: dep.Request.SovereignFQDN}
			if wiped {
				if w := callWipeDeployment(h, dep.ID, "", `{"credentials":{"access_key":"b-secret"}}`); w.Code != http.StatusAccepted {
					t.Fatalf("the first wipe answered %d: %s", w.Code, w.Body)
				}
				waitForWipeDone(t, dep, 60*time.Second)
			}
			tries()

			w := callDelete(h, dep.ID)
			if _, held := h.deployments.Load(dep.ID); w.Code != http.StatusConflict || !held || !recordStands(t, records, dep.ID) {
				t.Fatalf("the delete answered %d: %s; the key lives, want 409 and the record kept", w.Code, w.Body)
			}
			if tries() == 0 {
				t.Error("the delete did not ask for the key's end")
			}
			if !strings.Contains(w.Body.String(), "sovereign-"+dep.ID) || !strings.Contains(w.Body.String(), "nothing was deleted") {
				t.Errorf("the refusal does not name the key: %s", w.Body)
			}

			mu.Lock()
			lives = false
			mu.Unlock()
			if w := callDelete(h, dep.ID); w.Code != http.StatusOK || recordStands(t, records, dep.ID) {
				t.Errorf("the delete answered %d: %s; the key can be ended, want the record closed", w.Code, w.Body)
			}
			if tries() == 0 {
				t.Error("the record was closed and the key's end was not asked for")
			}
		})
	}
}

// While another process removes the record, the delete ends no key: that removal
// may still need the record as it is.
func TestDelete_EndsNoModelKeyWhileAnotherProcessRemovesTheRecord(t *testing.T) {
	asked := 0
	provisioner.SetModelKeyRevoker(func(context.Context, string, string) error { asked++; return nil })
	t.Cleanup(func() { provisioner.SetModelKeyRevoker(noModelKey) })
	h, dep, records := ownInstallation(t, "dep-removed-elsewhere", "", nil)
	release, err := removal.Lock(h.store, dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if w := callDelete(h, dep.ID); w.Code != http.StatusConflict || asked != 0 || !recordStands(t, records, dep.ID) {
		t.Errorf("the delete answered %d: %s, key asked to end %d times; want 409, 0 and the record kept", w.Code, w.Body, asked)
	}
	release()
	if w := callDelete(h, dep.ID); w.Code != http.StatusOK || asked == 0 || recordStands(t, records, dep.ID) {
		t.Errorf("after that removal the delete answered %d: %s, key asked to end %d times; want 200 and the record closed", w.Code, w.Body, asked)
	}
}

// A Sovereign that may still stand keeps its model key when its record goes.
func TestDelete_AStandingSovereignKeepsItsModelKey(t *testing.T) {
	asked := false
	provisioner.SetModelKeyRevoker(func(context.Context, string, string) error { asked = true; return nil })
	t.Cleanup(func() { provisioner.SetModelKeyRevoker(noModelKey) })
	h, dep, _ := ownInstallation(t, "dep-stands", ownState, nil)
	dep.Status = "ready"
	if w := callDelete(h, dep.ID); w.Code != http.StatusOK || asked {
		t.Errorf("the delete answered %d, key asked to end %v; want 200 and the key left alone", w.Code, asked)
	}
}
