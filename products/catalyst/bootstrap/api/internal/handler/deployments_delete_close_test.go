// deployments_delete_close_test.go: the record of an installation whose cloud
// account nothing tells any more can be closed, and no other one (SOV-739).
package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// untoldState names a machine whose account the fake cloud cannot tell.
const untoldState = `{"version":4,"lineage":"l","resources":[{"mode":"managed","type":"machine","instances":[{"attributes":{"account":"untold"}}]}]}`

// adoptedInstallation is ownInstallation with a name of the pool, made and
// handed over.
func adoptedInstallation(t *testing.T, id, state string) (*Handler, *Deployment, string, *fakePDM) {
	t.Helper()
	h, dep, records := ownInstallation(t, id, state, nil)
	names := &fakePDM{}
	h.pdm = names
	at := time.Now().Add(-time.Hour)
	dep.mu.Lock()
	dep.Status, dep.AdoptedAt, dep.Request.SovereignDomainMode = "ready", &at, "pool"
	dep.Result = &provisioner.Result{SovereignFQDN: dep.Request.SovereignFQDN}
	dep.mu.Unlock()
	h.persistDeployment(dep)
	return h, dep, records, names
}

func closeRecord(h *Handler, id, confirmed string) (int, deleteDeploymentResponse) {
	r := adminRequest(http.MethodDelete, "/api/v1/deployments/"+id, nil)
	r.Header.Set(lifecycle.ConfirmFQDNHeader, confirmed)
	w := httptest.NewRecorder()
	routerForDelete(h).ServeHTTP(w, r)
	var out deleteDeploymentResponse
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func TestCloseRecord_OfAnAdoptedInstallationNobodyCanWipe(t *testing.T) {
	const other = `{"access_key":"b-secret"}`
	for _, c := range []struct {
		name, state string
		closes      bool
		says        string
	}{
		{"no state", "", true, "nothing was removed at the cloud"},
		{"an empty state", `{"version":4,"lineage":"l","resources":[]}`, true, "nothing was removed at the cloud"},
		{"a state without the file of variables", untoldState, true, "nothing was removed at the cloud"},
		{"the account is known, the platform has another access", ownState, false, "wipe the installation"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, dep, records, names := adoptedInstallation(t, "dep-adopted-gone", c.state)
			fqdn := dep.Request.SovereignFQDN
			if code, out := closeRecord(h, dep.ID, ""); code != http.StatusUnprocessableEntity || !recordStands(t, records, dep.ID) || !strings.Contains(out.Note, "nothing was deleted") {
				t.Fatalf("without the confirmation: %d %+v", code, out)
			}
			if code, _ := closeRecord(h, dep.ID, "another.example.com"); code != http.StatusUnprocessableEntity || !recordStands(t, records, dep.ID) {
				t.Fatalf("with another name: %d", code)
			}
			code, out := closeRecord(h, dep.ID, fqdn)
			if (code == http.StatusOK) != c.closes || recordStands(t, records, dep.ID) == c.closes || !strings.Contains(out.Note, c.says) {
				t.Fatalf("%d %+v, the record stands %v; want it closed %v with %q", code, out, recordStands(t, records, dep.ID), c.closes, c.says)
			}
			given := names.snapshotReleases()
			if (len(given) == 1) != c.closes || out.PDMReleased != c.closes || (c.closes && given[0].sub+"."+given[0].pool != fqdn) {
				t.Errorf("the name was given back %v, the answer says %v; want %v", given, out.PDMReleased, c.closes)
			}
			if standing, wipes := accountFake.counts(); standing != 3 || wipes != 0 {
				t.Errorf("%d of 3 objects and %d wipes: the closing touched the cloud", standing, wipes)
			}
			if c.closes {
				if code, _ := closeRecord(h, dep.ID, fqdn); code != http.StatusNotFound || len(names.snapshotReleases()) != 1 {
					t.Errorf("a second closing: %d, %d releases", code, len(names.snapshotReleases()))
				}
			} else if dep.Status != "ready" || dep.AdoptedAt == nil {
				t.Errorf("the refused closing changed the record: %q", dep.Status)
			}
		})
	}
	// The wipe of such an installation is refused with the step first, whatever access is given.
	t.Run("the refused wipe names the step first", func(t *testing.T) {
		h, dep, records, _ := adoptedInstallation(t, "dep-adopted-told", untoldState)
		for range 2 {
			w := callWipeDeploymentConfirm(h, dep.ID, dep.Request.SovereignFQDN, `{"credentials":`+other+`}`)
			var said struct{ Message string }
			_ = json.Unmarshal(w.Body.Bytes(), &said)
			step, why := strings.Index(said.Message, "DELETE /api/v1/deployments/"+dep.ID), strings.Index(said.Message, "another account")
			if w.Code != http.StatusBadRequest || step < 0 || why < step || !strings.Contains(said.Message, lifecycle.ConfirmFQDNHeader) || !recordStands(t, records, dep.ID) {
				t.Errorf("%d %s", w.Code, w.Body)
			}
		}
	})
}

func TestCloseRecord_OnlyASovereignAdmin(t *testing.T) {
	h, dep, records, _ := adoptedInstallation(t, "dep-adopted-owner", "")
	dep.OwnerEmail = "one@example.com"
	r := httptest.NewRequest(http.MethodDelete, "/api/v1/deployments/"+dep.ID, nil)
	r.Header.Set(lifecycle.ConfirmFQDNHeader, dep.Request.SovereignFQDN)
	w := httptest.NewRecorder()
	routerForDelete(h).ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), auth.ClaimsKey, &auth.Claims{Email: dep.OwnerEmail, Tier: "viewer"})))
	if w.Code == http.StatusOK || !recordStands(t, records, dep.ID) {
		t.Errorf("the owner closed it: %d %s", w.Code, w.Body)
	}
}

// Two closings at once: one closes, the name is given back once.
func TestCloseRecord_TwoAtOnce(t *testing.T) {
	h, dep, records, names := adoptedInstallation(t, "dep-adopted-twice", "")
	var wg sync.WaitGroup
	codes := make([]int, 4)
	for i := range codes {
		wg.Go(func() { codes[i], _ = closeRecord(h, dep.ID, dep.Request.SovereignFQDN) })
	}
	wg.Wait()
	done := 0
	for _, c := range codes {
		if c == http.StatusOK {
			done++
		} else if c != http.StatusConflict && c != http.StatusNotFound {
			t.Errorf("one of the calls answered %d", c)
		}
	}
	if done != 1 || len(names.snapshotReleases()) != 1 || recordStands(t, records, dep.ID) {
		t.Errorf("%v, %d releases; want one that closed and one release", codes, len(names.snapshotReleases()))
	}
}

// What the process wrote last before it stopped is enough for the next one.
func TestCloseRecord_AfterARestartTheNameStillGoesBack(t *testing.T) {
	h, dep, records, names := adoptedInstallation(t, "dep-adopted-restart", "")
	stopped := make(chan string, 1)
	names.release = func(_ context.Context, _, _ string) error {
		st, err := store.New(records)
		if err != nil {
			return err
		}
		rec, err := st.Load(dep.ID)
		if err != nil {
			stopped <- "the record is gone before the name is free"
			return nil
		}
		if !destroyedTerminalStatus(rec.Status) || !rec.DisksLeft {
			stopped <- "status " + rec.Status
			return nil
		}
		stopped <- ""
		return nil
	}
	if code, out := closeRecord(h, dep.ID, dep.Request.SovereignFQDN); code != http.StatusOK {
		t.Fatalf("%d %+v", code, out)
	}
	if why := <-stopped; why != "" {
		t.Errorf("a stop at the release would lose the name: %s", why)
	}
}

// A parent neither closes nor wipes its own installation, also where only its
// address tells which one that is.
func TestCloseRecord_TheParentsOwnIsRefused(t *testing.T) {
	for _, how := range []string{"by its own id", "by its address"} {
		t.Run(how, func(t *testing.T) {
			h, dep, records, names := adoptedInstallation(t, "0a1b2c3d4e5f6a7b", "")
			if how == "by its own id" {
				t.Setenv("CATALYST_SELF_DEPLOYMENT_ID", dep.ID)
				t.Setenv("SOVEREIGN_FQDN", dep.Request.SovereignFQDN)
			} else {
				t.Setenv("CATALYST_API_PUBLIC_URL", "https://console."+dep.Request.SovereignFQDN)
			}
			if code, out := closeRecord(h, dep.ID, dep.Request.SovereignFQDN); code != http.StatusUnprocessableEntity || !strings.Contains(out.Note, "nothing was deleted") {
				t.Errorf("the closing: %d %+v", code, out)
			}
			w := callWipeDeploymentConfirm(h, dep.ID, dep.Request.SovereignFQDN, `{"credentials":{"access_key":"OWN-VALUE"}}`)
			if w.Code < 400 {
				t.Errorf("the wipe: %d %s", w.Code, w.Body)
			}
			if _, wipes := accountFake.counts(); wipes != 0 || !recordStands(t, records, dep.ID) || len(names.snapshotReleases()) != 0 {
				t.Errorf("%d wipes, the record stands %v", wipes, recordStands(t, records, dep.ID))
			}
		})
	}
}

// A wipe that names another region of the account than the recorded one would
// look where the installation never was.
func TestWipe_AnotherRegionIsRefused(t *testing.T) {
	h, dep, _ := ownInstallation(t, "dep-region", ownState, nil)
	w := callWipeDeployment(h, dep.ID, "", `{"credentials":{"access_key":"OWN-VALUE","region":"rb"}}`)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "region") || !strings.Contains(w.Body.String(), "installed in") {
		t.Errorf("another region: %d %s", w.Code, w.Body)
	}
	if standing, wipes := accountFake.counts(); standing != 3 || wipes != 0 {
		t.Errorf("%d of 3 objects, %d wipes", standing, wipes)
	}
	if w := callWipeDeployment(h, dep.ID, "", `{"credentials":{"access_key":"OWN-VALUE","region":"ra"}}`); w.Code != http.StatusAccepted {
		t.Fatalf("the recorded region: %d %s", w.Code, w.Body)
	}
	waitForWipeDone(t, dep, time.Minute)
}
