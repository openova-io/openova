package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/pdm"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// CTL-634: the key of a released Sovereign is refused to the next one until
// its owner reports it as decommissioned, and is taken after it. A report of
// somebody else, one of another Sovereign and one that is not saved change
// nothing.
func TestCreateTakesTheKeyOfADecommissionedSovereignAfterTheReport(t *testing.T) {
	t.Setenv("CATALYST_EGRESS_CIDRS", "192.0.2.10/32")
	t.Setenv("DYNADOT_MANAGED_DOMAINS", "")
	t.Setenv("CATALYST_HARBOR_ROBOT_TOKEN", "harbor_TEST_PLACEHOLDER")
	pdm.ResetManagedDomains()
	operatorCredentialFiles(t, "hetzner", nil)
	f := newRelFixture(t)
	alone := false
	f.dep.Request.Provider, f.dep.Request.CloudCredentialShared = "hetzner", &alone
	f.dep.Request.Regions = []provisioner.RegionSpec{{Provider: "hetzner", CloudRegion: "fsn1"}}
	f.h.persistDeployment(f.dep)

	create := func(fqdn string) (int, string) {
		t.Helper()
		w := createOn(f.h, bytes.Replace(createBodyOf(fqdn), []byte(`"tok"`), []byte(`"`+relCred+`"`), 1))
		var resp struct{ ID string }
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if resp.ID != "" {
			waitForGoroutine(t, f.h, resp.ID)
		}
		return w.Code, w.Body.String()
	}
	taken := func(when string) {
		t.Helper()
		if code, raw := create("next.acme.io"); code != http.StatusConflict || !strings.Contains(raw, "cloud-key-in-use") {
			t.Fatalf("%s: the key is not refused: %d %s", when, code, raw)
		}
	}
	reportOf := func(fqdn, email string) *httptest.ResponseRecorder {
		r := f.router()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/deployments/"+relID+"/decommissioned", strings.NewReader("{}"))
		req.Header.Set(lifecycle.ConfirmFQDNHeader, fqdn)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, &auth.Claims{Email: email})))
		return w
	}
	report := func(email string) *httptest.ResponseRecorder { return reportOf(relFQDN, email) }

	taken("before the release")
	if got := report("owner@example.org"); got.Code != http.StatusConflict {
		t.Fatalf("a report before the release: %d %s", got.Code, got.Body)
	}
	if got := call(f.router(), http.MethodPost, "/api/v1/handover/finalise/"+relID, f.send(t), releaseBody(7)); got.Code != http.StatusOK {
		t.Fatalf("the release: %d %s", got.Code, got.Body)
	}
	old, err := f.st.Load(relID)
	if err != nil || old.Request.CloudCredentialFingerprint["hetzner"] == "" {
		t.Fatalf("the tombstone: %+v %v", old, err)
	}
	taken("after the release")
	// The lifecycle script compares this field with the FQDN it was given before
	// it destroys anything.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/deployments/"+relID, nil)
	read := httptest.NewRecorder()
	f.router().ServeHTTP(read, req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, &auth.Claims{Email: "owner@example.org"})))
	var record struct{ SovereignFQDN string }
	if err := json.Unmarshal(read.Body.Bytes(), &record); err != nil || record.SovereignFQDN != relFQDN {
		t.Fatalf("the released record does not name its Sovereign: %d %s", read.Code, read.Body)
	}
	if _, raw := create("next.acme.io"); !strings.Contains(raw, "/api/v1/deployments/{id}/decommissioned") {
		t.Errorf("the refusal does not name the way to free the key: %s", raw)
	}
	if got := report("stranger@example.org"); got.Code != http.StatusNotFound {
		t.Fatalf("a stranger: %d %s", got.Code, got.Body)
	}
	taken("after a stranger's report")
	if got := reportOf("other.omani.works", "owner@example.org"); got.Code != http.StatusPreconditionFailed {
		t.Fatalf("the report of another Sovereign under this id: %d %s", got.Code, got.Body)
	}
	taken("after the report of another Sovereign")

	// A directory where the record's file is: no save succeeds, also not as root.
	file, aside := filepath.Join(f.st.Dir(), relID+".json"), filepath.Join(t.TempDir(), "record")
	if err := errors.Join(os.Rename(file, aside), os.MkdirAll(filepath.Join(file, "x"), 0o700)); err != nil {
		t.Fatal(err)
	}
	if got := report("owner@example.org"); got.Code != http.StatusInternalServerError {
		t.Fatalf("a report that is not saved: %d %s", got.Code, got.Body)
	}
	taken("after a report that is not saved")
	if err := errors.Join(os.RemoveAll(file), os.Rename(aside, file)); err != nil {
		t.Fatal(err)
	}

	if got := report("owner@example.org"); got.Code != http.StatusOK {
		t.Fatalf("the owner's report: %d %s", got.Code, got.Body)
	}
	if code, raw := create("next.acme.io"); code != http.StatusCreated {
		t.Errorf("the key after the report: %d %s", code, raw)
	}
	fresh, err := store.New(f.st.Dir())
	if err != nil {
		t.Fatal(err)
	}
	rec, err := fresh.Load(relID)
	if err != nil || rec.Custody.CredentialFreedAt == nil || len(rec.Request.CloudCredentialFingerprint) != 0 || !lifecycle.IsTombstone(rec) {
		t.Fatalf("the record a restarted parent reads: %+v %v", rec, err)
	}
	if err := f.st.Save(old); err == nil {
		t.Error("a late save took the key again")
	}
}
