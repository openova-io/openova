package controller

import (
	"cmp"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"

	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
)

// orgWithTenantPublic builds a minimal Organization CR carrying a pool
// parentDomain so reconcileTenantDNS engages (the funnel-created shape).
func orgWithTenantPublic(parent, sub string) *orgapi.Organization {
	o := &orgapi.Organization{}
	o.Name = "f4179done"
	o.Spec.Slug = "f4179done"
	o.Spec.TenantPublic = orgapi.OrganizationTenantPublic{
		ParentDomain: parent,
		Subdomain:    sub,
	}
	return o
}

// captured records the single PATCH the reconciler issues so the test can
// assert URL + body byte-for-byte.
type capturedPatch struct {
	path   string
	apiKey string
	body   map[string]any
	// zone answers the GET before a change; "" is a zone without record sets.
	zone string
}

func newPDNSStub(t *testing.T, cap *capturedPatch) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, cmp.Or(cap.zone, `{"rrsets":[]}`))
			return
		}
		if r.Method != http.MethodPatch {
			t.Errorf("method: got %s, want PATCH", r.Method)
		}
		cap.path = r.URL.Path
		cap.apiKey = r.Header.Get("X-API-Key")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &cap.body)
		w.WriteHeader(http.StatusNoContent) // PowerDNS PATCH returns 204
	}))
}

// failingPowerDNS is a PowerDNS that fails the test on any request.
func failingPowerDNS(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("a request reached a PowerDNS: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// refusingDoer is the reconciler's HTTP seam failing the test on any request.
type refusingDoer struct{ t *testing.T }

func (d refusingDoer) Do(req *http.Request) (*http.Response, error) {
	d.t.Errorf("the reconciler sent a request: %s %s", req.Method, req.URL)
	return nil, io.ErrUnexpectedEOF
}

// TestReconcileTenantDNS_WritesConsoleAndWildcard is the #4236 close-gate unit:
// a funnel-created Org with a pool parentDomain MUST upsert console.<slug>.<pool>
// + *.<slug>.<pool> A-records pointing at the console-ELB IP, via PATCH REPLACE
// against the zone of the Sovereign's own PowerDNS, with the key of the mounted
// file.
func TestReconcileTenantDNS_WritesConsoleAndWildcard(t *testing.T) {
	var cap capturedPatch
	srv := newPDNSStub(t, &cap)
	defer srv.Close()
	localSwitch(t, srv.URL, "local-key")

	r := &Reconciler{
		Log:                 logr.Discard(),
		TenantConsoleLBIPv4: "212.72.24.33",
	}

	changed, err := r.reconcileTenantDNS(context.Background(), orgWithTenantPublic("omani.works", "f4179done"))
	if err != nil {
		t.Fatalf("reconcileTenantDNS: %v", err)
	}
	if !changed {
		t.Fatalf("expected changed=true (records written)")
	}

	// Zone targeted is the POOL parent (omani.works.), not the Sovereign FQDN.
	if want := "/api/v1/servers/localhost/zones/omani.works."; cap.path != want {
		t.Errorf("PATCH path: got %q, want %q", cap.path, want)
	}
	if cap.apiKey != "local-key" {
		t.Errorf("X-API-Key: got %q, want local-key", cap.apiKey)
	}

	rrsets, _ := cap.body["rrsets"].([]any)
	if len(rrsets) != 6 {
		t.Fatalf("rrsets: got %d, want 6 (console, wildcard and the four Application hosts)", len(rrsets))
	}
	names := map[string]map[string]any{}
	for _, rs := range rrsets {
		m := rs.(map[string]any)
		names[m["name"].(string)] = m
	}
	for _, wantName := range []string{"console.f4179done.omani.works.", "*.f4179done.omani.works.", "wordpress.f4179done.omani.works.", "openclaw.f4179done.omani.works.", "mail.f4179done.omani.works.", "keycloak.f4179done.omani.works."} {
		m, ok := names[wantName]
		if !ok {
			t.Fatalf("missing rrset %q (have %v)", wantName, keysOf(names))
		}
		if m["type"] != "A" {
			t.Errorf("%s type: got %v, want A", wantName, m["type"])
		}
		if m["changetype"] != "REPLACE" {
			t.Errorf("%s changetype: got %v, want REPLACE (idempotent upsert)", wantName, m["changetype"])
		}
		recs := m["records"].([]any)
		if len(recs) != 1 || recs[0].(map[string]any)["content"] != "212.72.24.33" {
			t.Errorf("%s records: got %v, want [212.72.24.33]", wantName, recs)
		}
	}
}

// TestReconcileTenantDNS_FallsBackToPrimaryLB locks the single-LB / pre-#4053
// path: with no dedicated console IP, the primary LB IP targets the records so
// they still resolve.
func TestReconcileTenantDNS_FallsBackToPrimaryLB(t *testing.T) {
	var cap capturedPatch
	srv := newPDNSStub(t, &cap)
	defer srv.Close()
	localSwitch(t, srv.URL, "k")

	r := &Reconciler{
		Log:                 logr.Discard(),
		TenantPrimaryLBIPv4: "77.42.11.95", // console IP empty → fallback
	}
	if _, err := r.reconcileTenantDNS(context.Background(), orgWithTenantPublic("omani.works", "acme")); err != nil {
		t.Fatalf("reconcileTenantDNS: %v", err)
	}
	rrsets, _ := cap.body["rrsets"].([]any)
	if len(rrsets) == 0 {
		t.Fatalf("expected rrsets written via fallback IP")
	}
	got := rrsets[0].(map[string]any)["records"].([]any)[0].(map[string]any)["content"]
	if got != "77.42.11.95" {
		t.Errorf("fallback target: got %v, want 77.42.11.95", got)
	}
}

// TestReconcileTenantDNS_NoOpPaths covers the skips of a local switch: empty
// parentDomain (legacy Org) and no IP. None of these write or error — they
// must NOT wedge the Org reconcile.
func TestReconcileTenantDNS_NoOpPaths(t *testing.T) {
	localSwitch(t, failingPowerDNS(t).URL, "k")
	cases := []struct {
		name string
		r    *Reconciler
		org  *orgapi.Organization
	}{
		{
			name: "empty parentDomain (legacy single-domain Org)",
			r:    &Reconciler{Log: logr.Discard(), TenantConsoleLBIPv4: "1.2.3.4"},
			org:  orgWithTenantPublic("", ""),
		},
		{
			name: "no console IP",
			r:    &Reconciler{Log: logr.Discard()},
			org:  orgWithTenantPublic("omani.works", "acme"),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			changed, err := tc.r.reconcileTenantDNS(context.Background(), tc.org)
			if err != nil {
				t.Errorf("expected nil err (no-op, not a wedge), got %v", err)
			}
			if changed {
				t.Errorf("expected changed=false (no write)")
			}
		})
	}
}

// TestReconcileTenantDNS_NotLocalRefusesAndSendsNothing locks SOV-311: the
// Sovereign holds no key to the parent's PowerDNS, so where the names are not
// local (CATALYST_ORG_DNS unset or "central") the DNS step refuses with
// PowerDNSNotConfigured, is not retried, and sends no request at all, even
// with a console address configured and the key of its own PowerDNS readable.
// The condition and the teardown's log say that names an older controller
// wrote into the parent's zone stay there and are the parent's to remove, and
// the teardown completes without deleting anything.
func TestReconcileTenantDNS_NotLocalRefusesAndSendsNothing(t *testing.T) {
	const stay = "names an older controller wrote into the parent's zone stay there and are the parent's to remove"
	for _, mode := range []string{"", "central"} {
		t.Run("CATALYST_ORG_DNS="+mode, func(t *testing.T) {
			localSwitch(t, failingPowerDNS(t).URL, "k-local")
			t.Setenv("CATALYST_ORG_DNS", mode)
			var logged []string
			log := funcr.New(func(prefix, args string) { logged = append(logged, args) }, funcr.Options{})
			r := &Reconciler{Log: log, TenantConsoleLBIPv4: "212.72.24.33", PoolPowerDNSHTTPClient: refusingDoer{t}}
			ctx := context.Background()
			org := orgWithTenantPublic("omani.works", "acme")

			cond, err := r.tenantDNS(ctx, org)
			if err != nil {
				t.Fatalf("tenantDNS: %v, want no error (only a change of the switch cures it)", err)
			}
			if cond.Type != "DNSReady" || cond.Status != "False" || cond.Reason != "PowerDNSNotConfigured" ||
				!strings.Contains(cond.Message, "holds no key to the parent's PowerDNS") || !strings.Contains(cond.Message, stay) {
				t.Fatalf("condition %+v, want DNSReady=False PowerDNSNotConfigured naming the missing key and that %s", cond, stay)
			}
			if changed, err := r.reconcileTenantDNS(ctx, org); changed || err != nil {
				t.Fatalf("reconcileTenantDNS: changed=%v err=%v, want false, nil", changed, err)
			}
			if cond, requeue := r.dnsStep(ctx, org); requeue || cond.Reason != "PowerDNSNotConfigured" {
				t.Fatalf("dnsStep: %+v requeue=%v, want PowerDNSNotConfigured without a retry", cond, requeue)
			}
			logged = nil
			if changed, err := r.teardownTenantDNS(ctx, org); changed || err != nil {
				t.Fatalf("teardownTenantDNS: changed=%v err=%v, want false, nil (the teardown completes)", changed, err)
			}
			if len(logged) != 1 || !strings.Contains(logged[0], stay) || strings.Contains(logged[0], "none was written") {
				t.Fatalf("teardown logged %q, want one line saying that %s", logged, stay)
			}
		})
	}
}

// TestReconcileTenantDNS_PatchErrorSurfaces locks that a PowerDNS non-2xx is
// surfaced as an error so the caller requeues (rather than silently dropping the
// record).
func TestReconcileTenantDNS_PatchErrorSurfaces(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"error":"zone not found"}`))
	}))
	defer srv.Close()
	localSwitch(t, srv.URL, "k")

	r := &Reconciler{
		Log:                 logr.Discard(),
		TenantConsoleLBIPv4: "212.72.24.33",
	}
	_, err := r.reconcileTenantDNS(context.Background(), orgWithTenantPublic("omani.works", "acme"))
	if err == nil || !strings.Contains(err.Error(), "422") {
		t.Fatalf("expected HTTP 422 surfaced as error, got %v", err)
	}
}
