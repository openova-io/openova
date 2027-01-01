package handler

// zone_delegation_test.go — SOV-310, read by the requests to a fake PowerDNS of
// the parent: the wipe deletes the delegation of a pool and a non-pool Sovereign
// and nothing more for one never delegated; the start takes up an owed one.

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/pdm"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/powerdns"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// patchCall is one PATCH of the fake parent PowerDNS.
type patchCall struct {
	zone   string
	rrsets []powerdns.RRSet
}

// delegationZoneClient is the parent's PowerDNS as the handler and the
// delegation use it: it hosts the zones of hosted and records every PATCH.
type delegationZoneClient struct {
	mu      sync.Mutex
	hosted  map[string]bool
	patches []patchCall
}

func (c *delegationZoneClient) CreateZone(context.Context, powerdns.ZoneSpec) error { return nil }

func (c *delegationZoneClient) ZoneExists(_ context.Context, name string) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hosted[name], nil
}

func (c *delegationZoneClient) DeleteZone(_ context.Context, name string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.hosted, name)
	return nil
}

func (c *delegationZoneClient) PatchRRSets(_ context.Context, zone string, rrsets []powerdns.RRSet) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.patches = append(c.patches, patchCall{zone: zone, rrsets: append([]powerdns.RRSet(nil), rrsets...)})
	return nil
}

func (c *delegationZoneClient) calls() []patchCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]patchCall(nil), c.patches...)
}

// addressDeletes is the PATCH the wipe sends for the canonical records of
// fqdn into zone, as it did before SOV-310.
func addressDeletes(zone, fqdn string) patchCall {
	call := patchCall{zone: zone}
	for _, name := range sovereignParentZoneRecordNames(fqdn) {
		call.rrsets = append(call.rrsets, powerdns.RRSet{Name: name, Type: "A", ChangeType: "DELETE"})
	}
	return call
}

// delegationDeletes is the PATCH that deletes the NS set and the glue the
// delegation of fqdn wrote into zone.
func delegationDeletes(zone, fqdn string) patchCall {
	return patchCall{zone: zone, rrsets: []powerdns.RRSet{
		{Name: fqdn + ".", Type: "NS", ChangeType: "DELETE"},
		{Name: "ns1." + fqdn + ".", Type: "A", ChangeType: "DELETE"},
	}}
}

// wipeWithZones wipes dep through the stub provider with client as the
// parent's PowerDNS and returns the PATCH requests it sent.
func wipeWithZones(t *testing.T, dep *Deployment, client *delegationZoneClient) []patchCall {
	t.Helper()
	t.Setenv("CATALYST_TOFU_WORKDIR", t.TempDir())
	h := NewWithPDM(silentLogger(), &fakePDM{})
	h.SetPowerDNSZoneClient(client)
	h.deployments.Store(dep.ID, dep)
	w := callWipeDeployment(h, dep.ID, "", `{"credentials":{"token":"t"}}`)
	if w.Code != http.StatusAccepted {
		t.Fatalf("status=%d, want 202 — body=%s", w.Code, w.Body.String())
	}
	waitForWipeDone(t, dep, 30*time.Second)
	return client.calls()
}

// delegatedDeployment is a failed deployment of the stub provider whose zone
// the parent delegated (decision) to ns1.<fqdn> at 203.0.113.1.
func delegatedDeployment(id, fqdn, mode string, decision provisioner.ZoneDelegation) *Deployment {
	return &Deployment{ID: id, Status: "failed", StartedAt: time.Now().Add(-time.Hour),
		Request: provisioner.Request{SovereignFQDN: fqdn, SovereignDomainMode: mode, ZoneDelegation: decision,
			Regions: []provisioner.RegionSpec{{Provider: stubCLD111Name}}},
		Result: &provisioner.Result{SovereignFQDN: fqdn,
			NameServers: []provisioner.NameServer{{Name: "ns1." + fqdn + ".", Address: "203.0.113.1", Region: "a"}}}}
}

// A pool Sovereign whose delegation was completed: the wipe deletes the NS
// set and the glue from the zone the deployment keeps as written into, after
// the canonical records it already deleted.
func TestWipeDeletesTheDelegationOfAPoolSovereign(t *testing.T) {
	client := &delegationZoneClient{hosted: map[string]bool{"omani.works.": true}}
	dep := delegatedDeployment("wipe0310pool0000", "t310p.omani.works", "pool",
		provisioner.ZoneDelegation{Decision: provisioner.ZoneDelegated, WrittenInto: "omani.works."})
	got := wipeWithZones(t, dep, client)
	want := []patchCall{addressDeletes("omani.works", "t310p.omani.works"), delegationDeletes("omani.works.", "t310p.omani.works")}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("PATCH requests\n got %+v\nwant %+v", got, want)
	}
}

// A non-pool Sovereign whose delegation was decided and not recorded as
// completed (the write may have landed before a restart): the wipe deletes the
// NS set and the glue from the closest zone of the parent above the Sovereign,
// the zone the write chooses.
func TestWipeDeletesTheDelegationOfANonPoolSovereign(t *testing.T) {
	client := &delegationZoneClient{hosted: map[string]bool{"omani.works.": true}}
	dep := delegatedDeployment("wipe0310byo00000", "t310b.omani.works", "",
		provisioner.ZoneDelegation{Decision: provisioner.ZoneDelegated})
	got := wipeWithZones(t, dep, client)
	want := []patchCall{addressDeletes("omani.works", "t310b.omani.works"), delegationDeletes("omani.works.", "t310b.omani.works")}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("PATCH requests\n got %+v\nwant %+v", got, want)
	}
}

// A Sovereign whose zone was never delegated — created before the decision
// existed, or decided for the central path — gets exactly the requests of a
// wipe before SOV-310: the canonical records, no NS set, no glue.
func TestWipeOfASovereignNeverDelegatedSendsTheRequestsOfBefore(t *testing.T) {
	for name, decision := range map[string]provisioner.ZoneDelegation{
		"created before": {},
		"central path":   {Decision: "the Sovereign has 2 regions: only a Sovereign of one region is delegated, each region's PowerDNS has its own database"},
	} {
		client := &delegationZoneClient{hosted: map[string]bool{"omani.works.": true}}
		dep := delegatedDeployment("wipe0310none"+strings.ReplaceAll(name[:4], " ", "0"), "t310n.omani.works", "pool", decision)
		got := wipeWithZones(t, dep, client)
		if want := []patchCall{addressDeletes("omani.works", "t310n.omani.works")}; !reflect.DeepEqual(got, want) {
			t.Errorf("%s: PATCH requests\n got %+v\nwant %+v", name, got, want)
		}
	}
}

// NET-186: a deployment the parent CREATES from now on serves port 53 on the
// edge pool only (Request.DNSEdgeOnly, written as the module's dns_edge_only),
// whatever the body says; a deployment created before keeps its record
// without the switch, so its DNS stays where its glue points.
func TestCreateDeploymentSetsTheDNSEdgeOnlySwitch(t *testing.T) {
	t.Setenv("CATALYST_EGRESS_CIDRS", "192.0.2.10/32")
	t.Setenv("DYNADOT_MANAGED_DOMAINS", "omani.works")
	t.Setenv("CATALYST_HARBOR_ROBOT_TOKEN", "harbor_TEST_PLACEHOLDER")
	t.Setenv(provisioner.EnvNotificationPublicURL, "https://notification.example.org")
	operatorCredentialFiles(t, "huawei", huaweiOperator)
	pdm.ResetManagedDomains()
	h := NewWithPDM(slog.Default(), &fakePDM{})
	body, err := json.Marshal(map[string]any{
		"provider": "huawei", "installation": "test-installation",
		"sovereignFQDN": "hcs.example.om", "sovereignDomainMode": "byo", "sovereignSubdomain": "hcs",
		"region": "me-east-215", "orgName": "Example HCS Customer", "bcpTopology": "single-region",
		"orgEmail": "ops@example.om", "sshPublicKey": "ssh-ed25519 AAAA test",
		"objectStorageRegion": "me-east-215", "objectStorageAccessKey": "TESTAK1234567890",
		"objectStorageSecretKey": "TESTSKABCDEFGHIJKLMNOPQRSTUVWXYZ1234567890",
		"dnsEdgeOnly":            false,
	})
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	h.CreateDeployment(w, adminRequest(http.MethodPost, "/api/v1/deployments", bytes.NewReader(body)))
	if w.Code != http.StatusCreated {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	val, ok := h.deployments.Load(resp.ID)
	if !ok {
		t.Fatalf("deployment %s missing", resp.ID)
	}
	if dep := val.(*Deployment); !dep.Request.DNSEdgeOnly {
		t.Error("a deployment created now has Request.DNSEdgeOnly false: its module would keep port 53 on the control-plane nodes")
	} else if dep.Request.MailMode != "local" {
		t.Errorf("the record's mail mode is %q, want the one the create decided: a retry would decide it again (ADR-0044)", dep.Request.MailMode)
	}
	var installed provisioner.Request
	if err := json.Unmarshal([]byte(`{"sovereignFQDN":"t1.omani.works"}`), &installed); err != nil || installed.DNSEdgeOnly {
		t.Errorf("a record written before the switch existed reads DNSEdgeOnly %t, %v; want false", installed.DNSEdgeOnly, err)
	}
}

// endDelegations ends the delegations of the test's Sovereigns with the test.
// They are the process's, not the handler's, and one that waits for a PowerDNS
// client starts with the client of whichever test wires the next one.
func endDelegations(t *testing.T, fqdns ...string) {
	t.Helper()
	t.Cleanup(func() {
		for _, fqdn := range fqdns {
			provisioner.StopDelegation(fqdn)
		}
	})
}

// At its start the parent takes up every delegation decided and not
// completed, with the same write, once its PowerDNS client is wired (main.go
// builds the handler, whose restoreFromStore takes them up, and wires the
// client after), and keeps the zone it wrote into in the record; a completed
// delegation, a deployment created before the decision existed and a wiped one
// get no request.
func TestRestoreTakesUpADelegationDecidedAndNotCompleted(t *testing.T) {
	saved := provisioner.DelegationProbe
	provisioner.DelegationProbe = func(context.Context, string, string, string) error { return nil }
	t.Cleanup(func() { provisioner.DelegationProbe = saved })
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	endDelegations(t, "towed.omani.works", "tdone.omani.works", "tbfor.omani.works", "twipd.omani.works")
	owed := provisioner.ZoneDelegation{Decision: provisioner.ZoneDelegated}
	for id, c := range map[string]struct {
		fqdn, status string
		decision     provisioner.ZoneDelegation
	}{
		"take0310owed0000": {"towed.omani.works", "ready", owed},
		"take0310done0000": {"tdone.omani.works", "ready", provisioner.ZoneDelegation{Decision: provisioner.ZoneDelegated, WrittenInto: "omani.works.", WrittenAddresses: "ns1.tdone.omani.works.=203.0.113.1"}},
		"take0310bfor0000": {"tbfor.omani.works", "ready", provisioner.ZoneDelegation{}},
		"take0310wipd0000": {"twipd.omani.works", "wiped", owed},
	} {
		dep := delegatedDeployment(id, c.fqdn, "pool", c.decision)
		dep.Status = c.status
		if err := st.Save(dep.toRecord()); err != nil {
			t.Fatal(err)
		}
	}
	// Ended before the store's folder is removed, whatever the test saw of it.
	t.Cleanup(func() { provisioner.StopDelegation("towed.omani.works") })
	h := NewWithStore(silentLogger(), &fakePDM{}, st)
	h.suppressPostHandoverHooks = true
	client := &delegationZoneClient{hosted: map[string]bool{"omani.works.": true}}
	h.SetPowerDNSZoneClient(client)
	var rec store.Record
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if rec, err = st.Load("take0310owed0000"); err == nil && rec.Request.ZoneDelegation.Completed() {
			break
		}
	}
	if rec.Request.ZoneDelegation != (provisioner.ZoneDelegation{Decision: provisioner.ZoneDelegated, WrittenInto: "omani.works.", WrittenAddresses: "ns1.towed.omani.works.=203.0.113.1"}) {
		t.Fatalf("the record keeps %+v, want the decision completed into omani.works. with the glue written", rec.Request.ZoneDelegation)
	}
	want := []patchCall{{zone: "omani.works.", rrsets: []powerdns.RRSet{
		{Name: "towed.omani.works.", Type: "NS", TTL: provisioner.DelegationTTL, ChangeType: "REPLACE", Records: []powerdns.Record{{Content: "ns1.towed.omani.works."}}},
		{Name: "ns1.towed.omani.works.", Type: "A", TTL: provisioner.DelegationTTL, ChangeType: "REPLACE", Records: []powerdns.Record{{Content: "203.0.113.1"}}},
	}}}
	if got := client.calls(); !reflect.DeepEqual(got, want) {
		t.Fatalf("PATCH requests\n got %+v\nwant %+v", got, want)
	}
}
