package controller

// tenant_dns_local_test.go — SOV-330: on a Sovereign whose Organization names
// are local (CATALYST_ORG_DNS=local) the organization controller writes and
// deletes the names of a customer and of an internal Organization in the zone
// of its own PowerDNS that holds them, with the key of the mounted file, and
// no request reaches the parent's PowerDNS, whose stand-in fails the test on
// any request.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/go-logr/logr"

	"github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
)

// failingParent is the parent's PowerDNS: any request fails the test.
func failingParent(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("a request reached the parent's PowerDNS: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// keyedZoneServer is zoneServer that also refuses a request without the key.
func keyedZoneServer(t *testing.T, s *zoneServer, key string) *httptest.Server {
	t.Helper()
	inner := s.start(t)
	t.Cleanup(inner.Close)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != key {
			t.Errorf("request with key %q, want %q", r.Header.Get("X-API-Key"), key)
		}
		inner.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// localSwitch sets the one switch and points the Sovereign's own PowerDNS at
// url and its key file at a file holding key; key "" leaves the file out.
func localSwitch(t *testing.T, url, key string) {
	t.Helper()
	t.Setenv("CATALYST_ORG_DNS", "local")
	path := filepath.Join(t.TempDir(), "api-key")
	if key != "" {
		if err := os.WriteFile(path, []byte(key+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	savedURL, savedFile := localOrgDNSURL, localOrgDNSKeyFile
	localOrgDNSURL, localOrgDNSKeyFile = url, path
	t.Cleanup(func() { localOrgDNSURL, localOrgDNSKeyFile = savedURL, savedFile })
}

func customerOrg() *orgapi.Organization {
	o := &orgapi.Organization{}
	o.Name = "acme"
	o.Spec.Slug = "acme"
	o.Spec.Kind = "customer"
	o.Spec.SovereignRef = "hw307.omani.works"
	o.Spec.TenantPublic.ParentDomain = "omani.homes"
	return o
}

func TestReconcileTenantDNS_LocalNamesGoToTheSovereignsOwnPowerDNSOnly(t *testing.T) {
	s := &zoneServer{held: map[string]bool{"omani.homes.": true, "hw307.omani.works.": true}}
	localSwitch(t, keyedZoneServer(t, s, "k-local").URL, "k-local")
	r := &Reconciler{Log: logr.Discard(), PoolPowerDNSURL: failingParent(t).URL, PoolPowerDNSAPIKey: "k-central", TenantConsoleLBIPv4: "198.51.100.7"}
	ctx := context.Background()
	for _, org := range []*orgapi.Organization{customerOrg(), internalOrg()} {
		if _, err := r.reconcileTenantDNS(ctx, org); err != nil {
			t.Fatalf("reconcileTenantDNS %s: %v", org.Name, err)
		}
		if _, err := r.teardownTenantDNS(ctx, org); err != nil {
			t.Fatalf("teardownTenantDNS %s: %v", org.Name, err)
		}
	}
	if want := []string{"omani.homes.", "omani.homes.", "hw307.omani.works.", "hw307.omani.works."}; !reflect.DeepEqual(s.patches, want) {
		t.Fatalf("PATCHed zones %v, want %v", s.patches, want)
	}
	if len(s.gets) != 0 {
		t.Fatalf("zones asked %v: the zone of a local name is known, none is asked", s.gets)
	}
	// CTL-202: the six names of orgdns.Prefixes, written then deleted.
	six := func(label, parent string) []string {
		out := []string{}
		for _, p := range []string{"console", "*", "wordpress", "openclaw", "mail", "keycloak"} {
			out = append(out, p+"."+label+"."+parent+".")
		}
		return append(out, out...)
	}
	want := map[string][]string{
		"omani.homes.":       six("acme", "omani.homes"),
		"hw307.omani.works.": six("hw307-omani-works", "hw307.omani.works"),
	}
	if !reflect.DeepEqual(s.patchSet, want) {
		t.Fatalf("rrsets %v, want %v", s.patchSet, want)
	}
}

// Without the key's file the reconcile is retried and still reaches no
// parent; without the switch the same reconciler writes centrally, as before.
func TestReconcileTenantDNS_TheOneSwitchAloneMovesTheWriterOffTheParent(t *testing.T) {
	localSwitch(t, "http://powerdns.invalid:8081", "")
	r := &Reconciler{Log: logr.Discard(), PoolPowerDNSURL: failingParent(t).URL, PoolPowerDNSAPIKey: "k-central", TenantConsoleLBIPv4: "198.51.100.7"}
	if _, err := r.reconcileTenantDNS(context.Background(), customerOrg()); err == nil || !strings.Contains(err.Error(), "CATALYST_ORG_DNS=local") || !strings.Contains(err.Error(), "is not readable yet") {
		t.Fatalf("local switch without a key: %v, want the missing key named", err)
	}
	if _, err := r.teardownTenantDNS(context.Background(), customerOrg()); err == nil || !strings.Contains(err.Error(), "CATALYST_ORG_DNS=local") {
		t.Fatalf("local switch without a key, teardown: %v, want the missing key named", err)
	}
	t.Setenv("CATALYST_ORG_DNS", "")
	central := &zoneServer{held: map[string]bool{"omani.homes.": true}}
	r.PoolPowerDNSURL = keyedZoneServer(t, central, "k-central").URL
	if _, err := r.reconcileTenantDNS(context.Background(), customerOrg()); err != nil {
		t.Fatalf("central reconcileTenantDNS: %v", err)
	}
	if want := []string{"omani.homes."}; !reflect.DeepEqual(central.patches, want) {
		t.Fatalf("central PATCHed zones %v, want %v", central.patches, want)
	}
}

// CTL-202: the organization controller is the one writer of an Organization's
// names. This test replaces the engine's test of the same rule,
// TestTheEngineWritesOrganizationNamesIntoTheSovereignsOwnPowerDNS
// (products/catalyst/bootstrap/api/internal/handler), deleted with the engine's
// writer, and keeps its assertion: with the switch local, every name of the
// Organization is written (REPLACE) and then deleted (DELETE) in its pool zone
// of the Sovereign's own PowerDNS with the key of the mounted file, the six
// names the engine wrote, and no request reaches the parent's PowerDNS.
func TestDNSStep_WritesAndDeletesEveryNameInTheSovereignsOwnPowerDNS(t *testing.T) {
	var mu sync.Mutex
	var patches []string
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			RRSets []poolDNSRRSet `json:"rrsets"`
		}
		_ = json.Unmarshal(raw, &body)
		line := []string{r.Method, r.Header.Get("X-API-Key"), strings.TrimPrefix(r.URL.Path, "/api/v1/servers/localhost/zones/")}
		for _, rr := range body.RRSets {
			line = append(line, rr.ChangeType+":"+rr.Name)
		}
		mu.Lock()
		patches = append(patches, strings.Join(line, " "))
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(local.Close)
	localSwitch(t, local.URL, "k-local")
	r := &Reconciler{Log: logr.Discard(), PoolPowerDNSURL: failingParent(t).URL, PoolPowerDNSAPIKey: "k-central", TenantConsoleLBIPv4: "198.51.100.2"}
	cond, requeue := r.dnsStep(context.Background(), customerOrg())
	if requeue || cond.Type != "DNSReady" || cond.Status != "True" || cond.Reason != "RecordsWritten" {
		t.Fatalf("DNS step: %+v requeue=%v, want DNSReady=True RecordsWritten", cond, requeue)
	}
	if _, err := r.teardownTenantDNS(context.Background(), customerOrg()); err != nil {
		t.Fatalf("teardownTenantDNS: %v", err)
	}
	names := func(change string) string {
		out := []string{}
		for _, prefix := range []string{"console", "*", "wordpress", "openclaw", "mail", "keycloak"} {
			out = append(out, change+":"+prefix+".acme.omani.homes.")
		}
		return strings.Join(out, " ")
	}
	want := []string{
		"PATCH k-local omani.homes. " + names("REPLACE"),
		"PATCH k-local omani.homes. " + names("DELETE"),
	}
	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(patches, want) {
		t.Fatalf("requests to the Sovereign's PowerDNS\n got %q\nwant %q", patches, want)
	}
}
