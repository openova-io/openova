package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/openova-io/openova/core/services/billing/store"
)

// SEC-620: every call billing makes to an internal route of the organizations
// service carries billing's service-account token, read anew at each call (the
// kubelet renews the file). Without the file the call still goes out, without
// the header, and the organizations service decides.
func TestTenantCalls_CarryBillingsServiceAccountToken(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"subdomain":"acme","status":"active","organizations":[]}`))
	}))
	defer srv.Close()

	file := filepath.Join(t.TempDir(), "token")
	h := &Handler{TenantURL: srv.URL, TenantTokenFile: file}
	callAll := func(want string) {
		t.Helper()
		got = nil
		if _, err := h.launchTenant(context.Background(), &store.Order{ID: "o1", TenantID: "t1"}); err != nil {
			t.Fatalf("launchTenant: %v", err)
		}
		h.lookupTenantAppConfigs("t1")
		if a, err := h.fetchTenantAddress(context.Background(), "t1", nil); err != nil || a.Subdomain != "acme" {
			t.Fatalf("address = %+v, %v", a, err)
		}
		if owned, err := h.ownedOrganizations(context.Background(), "u1"); err != nil || len(owned) != 0 {
			t.Fatalf("ownedOrganizations = %v, %v", owned, err)
		}
		if deleted, err := h.isDeleted(context.Background(), srv.URL+"/tenant/internal/tenants/t2/subdomain"); err != nil || deleted {
			t.Fatalf("isDeleted = %v, %v", deleted, err)
		}
		paths := []string{
			"POST /tenant/internal/tenants/t1/launch ",
			"GET /tenant/internal/tenants/t1/app-configs ",
			"GET /tenant/internal/tenants/t1/subdomain ",
			"GET /internal/users/u1/organizations ",
			"GET /tenant/internal/tenants/t2/subdomain ",
		}
		if len(got) != len(paths) {
			t.Fatalf("calls = %q", got)
		}
		for i, p := range paths {
			if got[i] != p+want {
				t.Errorf("call %d = %q, want %q", i, got[i], p+want)
			}
		}
	}

	callAll("")
	for _, token := range []string{"first", "renewed"} {
		if err := os.WriteFile(file, []byte(token+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		callAll("Bearer " + token)
	}
}
