package handler

// organization_dns_local_test.go — SOV-330: on a Sovereign whose Organization
// names are local (CATALYST_ORG_DNS=local) the engine writes and deletes every
// name of an Organization in its own PowerDNS with the key of the mounted
// file, and no request reaches the parent's PowerDNS, whose stand-in fails the
// test on any request; and the Sovereign tops up no pool domain of its own.

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgnames"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// pdnsRecorder is a PowerDNS that records every PATCH as
// "<key> <zone> <changetype> <name>..." and answers 204.
type pdnsRecorder struct {
	mu      sync.Mutex
	patches []string
}

func (s *pdnsRecorder) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			RRSets []pdnsRRSet `json:"rrsets"`
		}
		_ = json.Unmarshal(raw, &body)
		line := []string{r.Method, r.Header.Get("X-API-Key"), strings.TrimPrefix(r.URL.Path, "/api/v1/servers/localhost/zones/")}
		for _, rr := range body.RRSets {
			line = append(line, rr.ChangeType+":"+rr.Name)
		}
		s.mu.Lock()
		s.patches = append(s.patches, strings.Join(line, " "))
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	return srv
}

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
	savedURL, savedFile := orgnames.LocalPowerDNSURL, orgnames.LocalKeyFile
	orgnames.LocalPowerDNSURL, orgnames.LocalKeyFile = url, path
	t.Cleanup(func() { orgnames.LocalPowerDNSURL, orgnames.LocalKeyFile = savedURL, savedFile })
}

func TestTheEngineWritesOrganizationNamesIntoTheSovereignsOwnPowerDNS(t *testing.T) {
	local := &pdnsRecorder{}
	localSwitch(t, local.server(t).URL, "k-local")
	p := DefaultOrganizationDNSProvisioner{PoolWriter: NewPowerDNSWriter(failingParent(t).URL, "k-central")}
	if err := p.ProvisionFreeSubdomain(context.Background(), "acme", "omani.homes", "198.51.100.1", "198.51.100.2"); err != nil {
		t.Fatalf("ProvisionFreeSubdomain: %v", err)
	}
	if err := p.DeprovisionFreeSubdomain(context.Background(), "acme", "omani.homes"); err != nil {
		t.Fatalf("DeprovisionFreeSubdomain: %v", err)
	}
	names := func(change string) string {
		out := []string{}
		for _, prefix := range theFreeSubdomainPrefixes {
			out = append(out, change+":"+prefix+".acme.omani.homes.")
		}
		return strings.Join(out, " ")
	}
	want := []string{
		"PATCH k-local omani.homes. " + names("REPLACE"),
		"PATCH k-local omani.homes. " + names("DELETE"),
	}
	if !reflect.DeepEqual(local.patches, want) {
		t.Fatalf("requests to the Sovereign's PowerDNS\n got %q\nwant %q", local.patches, want)
	}
}

// The switch alone decides: without it the same provisioner writes centrally,
// as before; with it and no key the write fails and still reaches no parent.
func TestTheOneSwitchAloneMovesTheEngineOffTheParent(t *testing.T) {
	central := &pdnsRecorder{}
	t.Setenv("CATALYST_ORG_DNS", "")
	p := DefaultOrganizationDNSProvisioner{PoolWriter: NewPowerDNSWriter(central.server(t).URL, "k-central")}
	if err := p.ProvisionFreeSubdomain(context.Background(), "acme", "omani.homes", "198.51.100.1", ""); err != nil {
		t.Fatalf("central ProvisionFreeSubdomain: %v", err)
	}
	if len(central.patches) != 1 || !strings.HasPrefix(central.patches[0], "PATCH k-central omani.homes. ") {
		t.Fatalf("central requests %q", central.patches)
	}
	localSwitch(t, "http://powerdns.invalid:8081", "")
	p.PoolWriter = NewPowerDNSWriter(failingParent(t).URL, "k-central")
	err := p.ProvisionFreeSubdomain(context.Background(), "acme", "omani.homes", "198.51.100.1", "")
	if err == nil || !strings.Contains(err.Error(), "CATALYST_ORG_DNS=local") || !strings.Contains(err.Error(), "is not readable yet") {
		t.Fatalf("local switch without a key: %v, want the missing key named", err)
	}
}

// A Sovereign whose Organization names are local serves exactly the pool
// domains its parent gave it: the seed tops up none; one whose names are
// central is topped up with its served set, or, recorded before that set
// existed, with every canonical pool domain as before.
func TestChrootSeedTopsUpNoPoolDomainOfASovereignWithLocalOrganizationNames(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "t330.omani.works")
	h := &Handler{log: slog.Default()}
	given := []provisioner.ParentDomain{{Name: "omani.works", Role: provisioner.ParentDomainRolePrimary}, {Name: "omani.homes", Role: provisioner.ParentDomainRoleOrgPool}}
	dep := &Deployment{ID: "seed0330local000", Request: provisioner.Request{SovereignFQDN: "t330.omani.works",
		ParentDomains: append([]provisioner.ParentDomain(nil), given...), OrgNames: provisioner.OrgNames{Local: true, PoolZones: []string{"omani.homes"}}}}
	if added := h.chrootEnsureOrgPoolSeed(dep); added != 0 || !reflect.DeepEqual(dep.Request.ParentDomains, given) {
		t.Fatalf("local names: %d added, parent domains %+v, want none added and %+v", added, dep.Request.ParentDomains, given)
	}
	pools := func() []string {
		out := []string{}
		for _, pd := range dep.Request.ParentDomains {
			if pd.Role == provisioner.ParentDomainRoleOrgPool {
				out = append(out, pd.Name)
			}
		}
		return out
	}
	dep.Request.OrgNames = provisioner.OrgNames{PoolZones: []string{"omani.homes", "omani.rest"}}
	if added, want := h.chrootEnsureOrgPoolSeed(dep), []string{"omani.homes", "omani.rest"}; added != 1 || !reflect.DeepEqual(pools(), want) {
		t.Fatalf("central names with a served set: %d added, org-pool entries %q, want omani.rest alone added and %q", added, pools(), want)
	}
	dep.Request.OrgNames = provisioner.OrgNames{}
	if added, want := h.chrootEnsureOrgPoolSeed(dep), []string{"omani.homes", "omani.rest", "omani.trade", "omani.works"}; added != 2 || !reflect.DeepEqual(pools(), want) {
		t.Fatalf("central names recorded before the served set: %d added, org-pool entries %q, want the 2 canonical pool domains missing added and %q", added, pools(), want)
	}
}
