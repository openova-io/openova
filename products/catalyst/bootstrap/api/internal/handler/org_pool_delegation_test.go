package handler

// org_pool_delegation_test.go — SOV-330, read by the requests the parent sends to a fake pool-domain manager: who holds an Organization pool domain at
// create, its delegation at T1 and at a parent's start, its give-back at the wipe, and the Day-2 add of a parent domain on a Sovereign that is not a parent.

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/pdm"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// nsPDM is the pool-domain manager that also sets name servers at a registrar; it records every such request as "registrar domain token ns,ns"
// with " glue" appended when the request carries a glue address.
type nsPDM struct {
	fakePDM
	mu   sync.Mutex
	sets []string
}

func (p *nsPDM) SetNameServers(_ context.Context, registrar, domain, token string, nameServers []string, glueIP string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sets = append(p.sets, strings.TrimSpace(registrar+" "+domain+" "+token+" "+strings.Join(nameServers, ",")+" "+glueIP))
	return nil
}

func (p *nsPDM) got() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.sets...)
}

// parentZones is the parent's PowerDNS of zone_delegation_test.go that also names the name servers of the zones it holds.
type parentZones struct {
	*delegationZoneClient
	ns map[string][]string
}

func (c parentZones) ZoneNameServers(_ context.Context, zone string) ([]string, error) {
	return c.ns[zone], nil
}

// poolDeployment is a delegated deployment of the stub provider with the decision names and the pool domain omani.homes.
func poolDeployment(id, fqdn string, names provisioner.OrgNames) *Deployment {
	dep := delegatedDeployment(id, fqdn, "pool", provisioner.ZoneDelegation{Decision: provisioner.ZoneDelegated, WrittenInto: "omani.works."})
	dep.Request.OrgNames = names
	dep.Request.ParentDomains = []provisioner.ParentDomain{{Name: "omani.works", Role: provisioner.ParentDomainRolePrimary}, {Name: "omani.homes", Role: provisioner.ParentDomainRoleOrgPool, RegistrarKind: "dynadot"}}
	return dep
}

// local is a local decision given zone, delegated at the registrar or not.
func local(zone string, delegated bool) provisioner.OrgNames {
	names := provisioner.OrgNames{Local: true, PoolZones: []string{zone}}
	if delegated {
		names.Delegated = []string{zone}
	}
	return names
}

// stored keeps dep on h with the status status.
func stored(h *Handler, status string, dep *Deployment) *Deployment {
	dep.Status = status
	h.deployments.Store(dep.ID, dep)
	return dep
}

// poolHandler is a parent (keeping its records in st when given) with the Dynadot credential key:secret, the pool-domain manager p and the PowerDNS
// client, holding omani.works. and naming ns1/ns2.parent.test for omani.homes.
func poolHandler(t *testing.T, p *nsPDM, st ...*store.Store) (*Handler, *delegationZoneClient) {
	t.Helper()
	t.Setenv("DYNADOT_API_KEY", "key")
	t.Setenv("DYNADOT_API_SECRET", "secret")
	t.Setenv("POOL_DOMAIN_MANAGER_URL", "http://pool-domain-manager.parent.test")
	t.Setenv("CATALYST_TOFU_WORKDIR", t.TempDir())
	h := NewWithPDM(silentLogger(), p)
	if len(st) > 0 {
		h = NewWithStore(silentLogger(), p, st[0])
	}
	client := &delegationZoneClient{hosted: map[string]bool{"omani.works.": true}}
	h.SetPowerDNSZoneClient(parentZones{client, map[string][]string{"omani.homes": {"ns1.parent.test", "ns2.parent.test"}}})
	return h, client
}

// wipeOnce runs the wipe of dep on h to its end, again when it already ran.
func wipeOnce(t *testing.T, h *Handler, dep *Deployment) {
	t.Helper()
	dep.mu.Lock()
	dep.lastWipeReport = nil
	dep.mu.Unlock()
	if w := callWipeDeployment(h, dep.ID, "", `{"credentials":{"token":"t"}}`); w.Code != http.StatusAccepted {
		t.Fatalf("the wipe of %s: status=%d, want 202 — body=%s", dep.ID, w.Code, w.Body.String())
	}
	waitForWipeDone(t, dep, 30*time.Second)
}

// The wipe of a Sovereign whose Organization names are local gives its pool domain back to the parent's name servers at the registrar, after the
// requests SOV-310 sends (the canonical records, the NS set and the glue), and forgets it, so the wipe run again sends nothing.
func TestWipeGivesTheOrganizationPoolDomainBackToTheParent(t *testing.T) {
	p := &nsPDM{}
	h, client := poolHandler(t, p)
	dep := stored(h, "failed", poolDeployment("wipe0330pool0000", "t330.omani.works", local("omani.homes", true)))
	s5Seed(t, filepath.Join(os.Getenv("CATALYST_TOFU_WORKDIR"), dep.ID), ownState) // it was installed, so its state is there
	wipeOnce(t, h, dep)
	if got, want := p.got(), []string{"dynadot omani.homes key:secret ns1.parent.test,ns2.parent.test"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("registrar requests %q, want %q", got, want)
	}
	if got, want := client.calls(), []patchCall{addressDeletes("omani.works", "t330.omani.works"), addressDeletes("omani.homes", "t330.omani.works"), delegationDeletes("omani.works.", "t330.omani.works")}; !reflect.DeepEqual(got, want) {
		t.Fatalf("PATCH requests\n got %+v\nwant %+v", got, want)
	}
	if names := keptOrgNames(dep); len(names.Delegated) != 0 {
		t.Fatalf("the record keeps %q as delegated after the give-back, want none", names.Delegated)
	}
	wipeOnce(t, h, dep)
	if got := p.got(); len(got) != 1 {
		t.Fatalf("registrar requests after the wipe run again %q, want the first one alone", got)
	}
}

// A Sovereign whose Organization names are central — its DNS_MODE not
// delegated, or created before the decision existed — gets no registrar
// request at its wipe.
func TestWipeOfASovereignWithCentralOrganizationNamesSendsNoRegistrarRequest(t *testing.T) {
	p := &nsPDM{}
	h, _ := poolHandler(t, p)
	wipeOnce(t, h, stored(h, "failed", poolDeployment("wipe0330cntr0000", "t330c.omani.works", provisioner.OrgNames{})))
	if got := p.got(); len(got) != 0 {
		t.Fatalf("registrar requests %q, want none", got)
	}
}

// The wipe of a Sovereign whose pool domain another Sovereign now holds locally sends no registrar request for it, which is theirs, and only forgets
// it: the record on disk keeps nothing delegated.
func TestTheWipeOnlyForgetsAPoolDomainAnotherSovereignNowHoldsLocally(t *testing.T) {
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := &nsPDM{}
	h, _ := poolHandler(t, p, st)
	holder := stored(h, "ready", poolDeployment("hold0330back0000", "t330n.omani.works", local("omani.homes", true)))
	dep := stored(h, "failed", poolDeployment("wipe0330agan0000", "t330o.omani.works", local("omani.homes", true)))
	wipeOnce(t, h, dep)
	if got := p.got(); len(got) != 0 {
		t.Fatalf("registrar requests %q, want none: omani.homes is held by %s", got, holder.ID)
	}
	if rec, err := st.Load(dep.ID); err != nil || len(rec.Request.OrgNames.Delegated) != 0 {
		t.Fatalf("the record on disk after the wipe: %v, want nothing delegated", err)
	}
}

// The review's case: the wipe of L, given omani.trade whole, fails to give it back (the parent's zone names no name server yet) and L is marked wiped. It
// is not released, so the create of t3.omani.trade is refused with the wipe of L to run again; run again, the wipe sets omani.trade back to the parent's
// name servers, and t3.omani.trade is then created.
func TestAWipeWhoseGiveBackFailedHoldsThePoolDomainUntilItRunsAgain(t *testing.T) {
	t.Setenv("DYNADOT_API_KEY", "key")
	t.Setenv("DYNADOT_API_SECRET", "secret")
	t.Setenv("POOL_DOMAIN_MANAGER_URL", "http://pool-domain-manager.parent.test")
	p := &nsPDM{}
	h := createHandler(t, p)
	client := &delegationZoneClient{hosted: map[string]bool{"omani.works.": true}}
	h.SetPowerDNSZoneClient(parentZones{client, map[string][]string{}})
	l := stored(h, "failed", poolDeployment("wipe0330fail0000", "t330l.omani.works", local("omani.trade", true)))
	l.reapAfter = time.Millisecond
	s5Seed(t, filepath.Join(os.Getenv("CATALYST_TOFU_WORKDIR"), l.ID), ownState) // it was installed, so its state is there
	wipeOnce(t, h, l)
	time.Sleep(100 * time.Millisecond) // a reap of the wiped record, had it started, is done
	if _, held := h.deployments.Load(l.ID); !held || !reflect.DeepEqual(keptOrgNames(l).Delegated, []string{"omani.trade"}) {
		t.Fatalf("L after a failed give-back: kept %t with %q delegated, want kept with omani.trade", held, keptOrgNames(l).Delegated)
	}
	if w := createOn(h, createBodyOf("t3.omani.trade", "omani.trade", "primary")); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "run the wipe of wipe0330fail0000 again") {
		t.Fatalf("t3.omani.trade beside L: status=%d body=%s, want 409 naming the wipe of L to run again", w.Code, w.Body.String())
	}
	h.SetPowerDNSZoneClient(parentZones{client, map[string][]string{"omani.trade": {"ns1.parent.test"}}})
	wipeOnce(t, h, l)
	if got, want := p.got(), []string{"dynadot omani.trade key:secret ns1.parent.test"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("registrar requests %q, want %q", got, want)
	}
	for deadline := time.Now().Add(10 * time.Second); count(h) > 0 && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
	}
	if w := createOn(h, createBodyOf("t3.omani.trade", "omani.trade", "primary")); w.Code != http.StatusCreated {
		t.Fatalf("t3.omani.trade once L is released and reaped: status=%d body=%s", w.Code, w.Body.String())
	}
}

// waitForPoolDelegated waits until read keeps exactly zone as delegated.
func waitForPoolDelegated(t *testing.T, read func() []string, zone string) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if reflect.DeepEqual(read(), []string{zone}) {
			return
		}
	}
	t.Fatalf("the decision keeps %q as delegated, want [%s]", read(), zone)
}

// answering makes every name server answer at once for the rest of the test.
func answering(t *testing.T) {
	answer := provisioner.DelegationProbe
	provisioner.DelegationProbe = func(context.Context, string, string, string) error { return nil }
	t.Cleanup(func() { provisioner.DelegationProbe = answer })
}

// At T1 (the delegation the parent starts after the Phase-0 records) the parent sets the registrar's name servers of the pool domain to the names of
// the Sovereign's name servers and keeps it as delegated.
func TestStartDelegationGivesTheOrganizationPoolDomainToTheSovereign(t *testing.T) {
	answering(t)
	p := &nsPDM{}
	h, _ := poolHandler(t, p)
	dep := poolDeployment("t1st0330pool0000", "t330t.omani.works", local("omani.homes", false))
	dep.Request.ZoneDelegation.WrittenInto = ""
	startDelegation(h, dep, dep.Result)
	waitForPoolDelegated(t, func() []string { return keptOrgNames(dep).Delegated }, "omani.homes")
	if got, want := p.got(), []string{"dynadot omani.homes key:secret ns1.t330t.omani.works 203.0.113.1"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("registrar requests %q, want %q", got, want)
	}
	provisioner.StopDelegation("t330t.omani.works")
}

// At its start the parent takes up a pool domain decided and not delegated, even when the delegation of the Sovereign's own zone is completed, also for
// the slim record of a handed-over Sovereign, and keeps it in the record; a delegated, a central and a wiped one get no request.
func TestRestoreTakesUpAnOrganizationPoolDomainNotDelegated(t *testing.T) {
	answering(t)
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := &nsPDM{}
	poolHandler(t, p)
	endDelegations(t, "towed.omani.works", "tdone.omani.works", "tcntr.omani.works", "twipd.omani.works", "tadpt.omani.works")
	for id, c := range map[string]struct {
		status string
		names  provisioner.OrgNames
	}{
		"pool0330owed0000": {"ready", local("omani.homes", false)},
		"pool0330done0000": {"ready", local("omani.homes", true)},
		"pool0330cntr0000": {"ready", provisioner.OrgNames{}},
		"pool0330wipd0000": {"wiped", local("omani.homes", false)},
	} {
		dep := poolDeployment(id, "t"+id[8:12]+".omani.works", c.names)
		dep.Status = c.status
		if err := st.Save(dep.toRecord()); err != nil {
			t.Fatal(err)
		}
	}
	slim := poolDeployment("pool0330adpt0000", "tadpt.omani.works", local("omani.homes", false)).SlimForHandover(time.Now())
	if err := st.Save(slim.toRecord()); err != nil {
		t.Fatal(err)
	}
	// The restore also starts the delegations of the Sovereigns' own zones, which wait for a PowerDNS client this handler never gets: left behind,
	// they start in the next test that wires one, and its client gets their requests.
	t.Cleanup(func() {
		for _, zone := range []string{"omani.homes", "towed.omani.works", "tdone.omani.works", "tcntr.omani.works", "tadpt.omani.works"} {
			provisioner.StopDelegation(zone)
		}
	})
	h := NewWithStore(silentLogger(), p, st)
	h.suppressPostHandoverHooks = true
	for _, id := range []string{"pool0330owed0000", "pool0330adpt0000"} {
		waitForPoolDelegated(t, func() []string {
			rec, err := st.Load(id)
			if err != nil {
				return nil
			}
			return rec.Request.OrgNames.Delegated
		}, "omani.homes")
	}
	got := p.got()
	slices.Sort(got)
	if want := []string{"dynadot omani.homes key:secret ns1.tadpt.omani.works 203.0.113.1", "dynadot omani.homes key:secret ns1.towed.omani.works 203.0.113.1"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("registrar requests %q, want %q", got, want)
	}
}

// Only a parent runs the registrar step of a pool domain: a Sovereign without the pool-domain manager, and a parent for the record of its own Sovereign
// (one a child imported at the handover), start nothing; a parent starts it for a child's record (here it says that no registrar is wired).
func TestOnlyAParentRunsTheRegistrarStepOfAPoolDomain(t *testing.T) {
	h := NewWithPDM(silentLogger(), &fakePDM{})
	noClient := "error: the Organization pool domains omani.homes are not delegated: the parent has no client of the pool-domain manager that sets name servers; no Organization name under them resolves"
	for _, c := range []struct{ url, own, want string }{{"", "", ""}, {"http://pool-domain-manager.parent.test", "t330k.omani.works", ""}, {"http://pool-domain-manager.parent.test", "", noClient}} {
		t.Setenv("POOL_DOMAIN_MANAGER_URL", c.url)
		t.Setenv("SOVEREIGN_FQDN", c.own)
		dep := poolDeployment("take0330chld0000", "t330k.omani.works", local("omani.homes", false))
		h.deployments.Store(dep.ID, dep)
		startPoolZoneDelegation(h, dep, dep.Result)
		got := ""
		for _, ev := range dep.eventsBuf {
			got += ev.Level + ": " + ev.Message
		}
		if got != c.want {
			t.Errorf("manager %q, own Sovereign %q: events %q, want %q", c.url, c.own, got, c.want)
		}
	}
}

// createBodyOf is a create request of a BYO Sovereign fqdn of one region with the parent domains given as name and role pairs; createBody names the
// primary acme.io and the pool domain omani.homes.
func createBodyOf(fqdn string, nameRole ...string) []byte {
	domains := []map[string]string{}
	for i := 0; i+1 < len(nameRole); i += 2 {
		domains = append(domains, map[string]string{"name": nameRole[i], "role": nameRole[i+1]})
	}
	body, _ := json.Marshal(map[string]any{
		"sovereignFQDN": fqdn, "sovereignDomainMode": "byo", "sovereignPoolDomain": "acme.io", "sovereignSubdomain": strings.Split(fqdn, ".")[0],
		"parentDomains": domains, "provider": "hetzner", "credentials": map[string]string{"hcloud_token": "tok", "hcloud_project_id": "proj"},
		"region": "fsn1", "orgName": "Acme", "bcpTopology": "single-region", "orgEmail": "ops@acme.io",
		"sshPublicKey": "ssh-ed25519 AAAA test", "objectStorageRegion": "fsn1",
		"objectStorageAccessKey": "TESTACCESSKEY1234567", "objectStorageSecretKey": "TESTSECRETKEY1234567890123456789012345678",
	})
	return body
}

func createBody(fqdn string) []byte {
	return createBodyOf(fqdn, "acme.io", "primary", "omani.homes", "org-pool")
}

// createOn posts the create body to h.
func createOn(h *Handler, body []byte) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.CreateDeployment(w, adminRequest(http.MethodPost, "/api/v1/deployments", bytes.NewReader(body)))
	return w
}

// createHandler is a parent with the pool-domain manager fake whose creates end before any network call.
//
// An accepted create starts its provisioning in the background (runProvisioning), and that run stages the tofu module
// under CATALYST_TOFU_WORKDIR, a TempDir of t, until it ends. A test that returned with the run still writing there met
// "TempDir RemoveAll cleanup: ... directory not empty" on a loaded machine (6 December). The cleanup registered here runs
// before the TempDirs are removed (cleanups run last-registered first) and waits for every run h started to end.
func createHandler(t *testing.T, fake pdmClient) *Handler {
	t.Helper()
	t.Setenv("CATALYST_EGRESS_CIDRS", "192.0.2.10/32")
	t.Setenv("CATALYST_HARBOR_ROBOT_TOKEN", "harbor_TEST_PLACEHOLDER")
	t.Setenv("CATALYST_TOFU_WORKDIR", t.TempDir())
	t.Setenv("PATH", t.TempDir()) // no tofu: the provisioning a create starts ends before any network call
	pdm.ResetManagedDomains()
	h := NewWithPDM(slog.Default(), fake)
	t.Cleanup(func() { waitForProvisioningRuns(t, h) })
	return h
}

// waitForProvisioningRuns waits until every provisioning run h started has ended: runProvisioning closes dep.done after
// its last write. 60 s is only an upper limit that ends a hung run; a run with no tofu on PATH ends in milliseconds.
func waitForProvisioningRuns(t *testing.T, h *Handler) {
	t.Helper()
	deadline := time.After(60 * time.Second)
	h.deployments.Range(func(_, v any) bool {
		dep, ok := v.(*Deployment)
		if !ok {
			return true
		}
		dep.mu.Lock()
		done := dep.done
		dep.mu.Unlock()
		if done == nil {
			return true // a record the test stored itself: no run
		}
		select {
		case <-done:
			return true
		case <-deadline:
			t.Errorf("the provisioning run of %s did not end within 60s of the test's end", dep.ID)
			return false
		}
	})
}

// refused fails t unless w is the 409 org-pool-domain-taken naming zone.
func refused(t *testing.T, what string, w *httptest.ResponseRecorder, zone string) {
	t.Helper()
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"error":"org-pool-domain-taken"`) || !strings.Contains(w.Body.String(), "the domain "+zone+" ") {
		t.Fatalf("%s: status=%d body=%s, want 409 org-pool-domain-taken naming %s", what, w.Code, w.Body.String(), zone)
	}
}

// count is the number of deployments h holds.
func count(h *Handler) (n int) {
	h.deployments.Range(func(_, _ any) bool { n++; return true })
	return n
}

// A create given an Organization pool domain another Sovereign holds locally is refused before anything starts; once that one is wiped and released the
// create passes and keeps its decision: local names with that pool domain.
func TestCreateDeploymentGivesAnOrganizationPoolDomainToOneSovereignAtATime(t *testing.T) {
	h := createHandler(t, &fakePDM{})
	holder := stored(h, "ready", poolDeployment("hold0330pool0000", "t330h.omani.works", local("omani.homes", false)))
	refused(t, "create beside the holder", createOn(h, createBody("k9s.acme.io")), "omani.homes")
	if n := count(h); n != 1 {
		t.Fatalf("%d deployments after the refusal, want the holder only", n)
	}
	holder.mu.Lock()
	holder.Status = "wiped"
	holder.mu.Unlock()
	dep := createAccepted(t, h, createBody("k8s.acme.io"))
	if names := keptOrgNames(dep); !reflect.DeepEqual(names, local("omani.homes", false)) {
		t.Fatalf("the created deployment keeps %+v, want local names with the pool zone omani.homes", names)
	}
}

// A local create is refused a pool domain another deployment uses centrally or holds locally, compared as zones: omani.works while the Sovereign
// t330p.omani.works lives (its own domain lies under it), omani.rest while a central Sovereign serves it, omani.homes while it is that Sovereign's apps
// pool, and an own domain in a pool domain another Sovereign holds locally.
func TestCreateDeploymentRefusesAPoolDomainHeldLocallyOrUsedCentrally(t *testing.T) {
	h := createHandler(t, &fakePDM{})
	stored(h, "ready", poolDeployment("hold0330prim0000", "t330p.omani.works", provisioner.OrgNames{Local: true}))
	refused(t, "a pool domain above another's own domain", createOn(h, createBodyOf("k9s.acme.io", "acme.io", "primary", "omani.works", "org-pool")), "omani.works")
	stored(h, "ready", poolDeployment("hold0330cntr0001", "k1.b.io", provisioner.OrgNames{PoolZones: []string{"omani.rest"}}))
	refused(t, "a pool domain another serves centrally", createOn(h, createBodyOf("k9s.acme.io", "acme.io", "primary", "omani.rest", "org-pool")), "omani.rest")
	refused(t, "the apps pool of a central Sovereign, outside its served set", createOn(h, createBody("k9s.acme.io")), "omani.homes")
	stored(h, "ready", poolDeployment("hold0330pool0001", "t330q.omani.works", local("omani.homes", false)))
	refused(t, "an own domain in another's pool domain", createOn(h, createBodyOf("k9s.omani.homes", "omani.homes", "primary")), "omani.homes")
	if n := count(h); n != 3 {
		t.Fatalf("%d deployments after the refusals, want the three that hold the domains", n)
	}
}

// A deployment recorded before the decision existed serves every pool domain the parent seeds from the central zone: while it lives no Sovereign is given
// one of them; a create that names none passes, and once it is wiped the pool domain is given.
func TestCreateDeploymentRefusesALocalPoolDomainWhileAnOlderDeploymentLives(t *testing.T) {
	h := createHandler(t, &fakePDM{})
	older := stored(h, "ready", poolDeployment("hold0330oldr0000", "t330r.omani.works", provisioner.OrgNames{}))
	refused(t, "beside an older deployment", createOn(h, createBodyOf("k7.acme.io", "acme.io", "primary", "omani.rest", "org-pool")), "omani.rest")
	createAccepted(t, h, createBodyOf("k8.acme.io", "acme.io", "primary"))
	older.mu.Lock()
	older.Status = "wiped"
	older.mu.Unlock()
	createAccepted(t, h, createBodyOf("k7.acme.io", "acme.io", "primary", "omani.rest", "org-pool"))
}

// centralDNS makes the creates that follow ones whose DNS_MODE is upstream-managed: the parent's DNS keeps the zone, so the Organization names are
// central (contract C5); nil gives the document's own mode back.
func centralDNS(t *testing.T, on bool) {
	t.Helper()
	provisioner.DNSModeOf = nil
	if on {
		provisioner.DNSModeOf = func(provisioner.Request) string { return "upstream-managed" }
	}
	t.Cleanup(func() { provisioner.DNSModeOf = nil })
}

// A central create (DNS_MODE upstream-managed) beside a Sovereign that holds the seeded pool domain omani.trade locally is not refused: it keeps as its
// served set the other seeded pool domains. One whose apps pool (its first org-pool entry) is omani.trade is refused: its names would go to a zone
// delegated away.
func TestACentralCreateBesideALocalHolderServesTheOtherSeededPoolDomains(t *testing.T) {
	setHuaweiOperatorConfig(t, "me-east-215")
	centralDNS(t, true)
	h := createHandler(t, &fakePDM{})
	stored(h, "ready", poolDeployment("hold0330trad0000", "t330t.omani.works", local("omani.trade", false)))
	var body map[string]any
	_ = json.Unmarshal(wizardHuaweiBody("m7n.xlarge.8", "m7n.2xlarge.8"), &body)
	body["parentDomains"] = []map[string]string{{"name": "example.om", "role": "primary"}, {"name": "omani.trade", "role": "org-pool"}}
	raw, _ := json.Marshal(body)
	refused(t, "a central create whose apps pool another holds locally", createOn(h, raw), "omani.trade")
	dep := createAccepted(t, h, wizardHuaweiBody("m7n.xlarge.8", "m7n.2xlarge.8"))
	if names, want := keptOrgNames(dep), (provisioner.OrgNames{PoolZones: []string{"omani.homes", "omani.rest", "omani.works"}}); !reflect.DeepEqual(names, want) {
		t.Fatalf("the central deployment keeps %+v, want %+v", names, want)
	}
}

// A handover keeps the decision on the parent's slim record, with the registrar of each pool domain: the Sovereign still holds its pool domain,
// so another create given it is refused; a delegation run still waiting at the handover writes into the slim record.
func TestAHandoverKeepsTheDecisionThatHoldsThePoolDomain(t *testing.T) {
	t.Setenv("DYNADOT_API_KEY", "key")
	t.Setenv("DYNADOT_API_SECRET", "secret")
	t.Setenv("POOL_DOMAIN_MANAGER_URL", "http://pool-domain-manager.parent.test")
	h, gate, answer := createHandler(t, &nsPDM{}), make(chan struct{}), provisioner.DelegationProbe
	provisioner.DelegationProbe = func(context.Context, string, string, string) error { <-gate; return nil }
	t.Cleanup(func() { provisioner.DelegationProbe = answer })
	dep := stored(h, "ready", poolDeployment("hand0330over0000", "t330v.omani.works", local("omani.homes", false)))
	startPoolZoneDelegation(h, dep, dep.Result)
	slim := dep.SlimForHandover(time.Now())
	if !reflect.DeepEqual(slim.Request.OrgNames, dep.Request.OrgNames) || !reflect.DeepEqual(slim.Request.ParentDomains, dep.Request.ParentDomains[1:]) ||
		slim.Result == nil || !reflect.DeepEqual(slim.Result.NameServers, dep.Result.NameServers) {
		t.Fatalf("the slim record keeps %+v, %+v and %+v, want the decision, the pool domain's entry and the name servers", slim.Request.OrgNames, slim.Request.ParentDomains, slim.Result)
	}
	h.deployments.Store(slim.ID, slim)
	refused(t, "a create given the handed-over Sovereign's pool domain", createOn(h, createBody("k9s.acme.io")), "omani.homes")
	close(gate)
	waitForPoolDelegated(t, func() []string { return keptOrgNames(slim).Delegated }, "omani.homes")
}

// Two creates that name one Organization pool domain at the same time: the reservation at the pool-domain manager, slow here, lies between the check
// of each create and its Store, and still only one of the two gets the pool domain; the other is refused before it reserves anything.
func TestTwoConcurrentCreatesNeverTakeOneOrganizationPoolDomain(t *testing.T) {
	t.Setenv("CATALYST_GHCR_PULL_TOKEN", "ghp_TEST_PLACEHOLDER_NOT_REAL")
	t.Setenv("DYNADOT_MANAGED_DOMAINS", "omani.works")
	fake := &fakePDM{reserve: func(_ context.Context, pool, sub, _ string) (*pdm.Reservation, error) {
		time.Sleep(300 * time.Millisecond)
		return &pdm.Reservation{PoolDomain: pool, Subdomain: sub, State: "reserved", ReservationToken: "00000000-0000-0000-0000-000000000000"}, nil
	}}
	h := createHandler(t, fake)
	answers := make([]*httptest.ResponseRecorder, 2)
	var wg sync.WaitGroup
	for i, sub := range []string{"t330x", "t330y"} {
		var body map[string]any
		_ = json.Unmarshal(createBodyOf(sub+".omani.works", "omani.works", "primary", "omani.homes", "org-pool"), &body)
		body["sovereignDomainMode"], body["sovereignPoolDomain"] = "pool", "omani.works"
		raw, _ := json.Marshal(body)
		wg.Add(1)
		go func() { defer wg.Done(); answers[i] = createOn(h, raw) }()
	}
	wg.Wait()
	created, refusedN := 0, 0
	for _, w := range answers {
		switch {
		case w.Code == http.StatusCreated:
			created++
		case w.Code == http.StatusConflict && strings.Contains(w.Body.String(), `"error":"org-pool-domain-taken"`):
			refusedN++
		}
	}
	if created != 1 || refusedN != 1 {
		t.Fatalf("answers %d %s / %d %s, want one 201 and one 409 org-pool-domain-taken", answers[0].Code, answers[0].Body, answers[1].Code, answers[1].Body)
	}
	fake.mu.Lock()
	reserves := len(fake.reserves)
	fake.mu.Unlock()
	if reserves != 1 {
		t.Fatalf("%d reservations, want one: the refused create reserves nothing", reserves)
	}
	localN := 0
	h.deployments.Range(func(_, v any) bool {
		if keptOrgNames(v.(*Deployment)).Local {
			localN++
		}
		return true
	})
	if localN != 1 {
		t.Fatalf("%d deployments hold the pool domain with local names, want one", localN)
	}
}

// On a Sovereign that is not a parent (no POOL_DOMAIN_MANAGER_URL, rendered in mothership mode only) the Day-2 add of a parent domain asks no registrar
// token, makes no registrar call and answers that it is not delegated, with the name servers to set at the registrar and no flip time. A parent asks the
// token and sends one request through its client of the manager.
func TestTheDayTwoAddOnASovereignThatIsNotAParentLeavesTheRegistrarToTheOperator(t *testing.T) {
	t.Setenv("CATALYST_EXPECTED_NS", "ns1.k9s.acme.io,ns2.k9s.acme.io")
	t.Setenv("CATALYST_PRIMARY_DOMAIN", "")
	t.Setenv("CATALYST_PDM_ZONES_ENABLED", "")
	t.Setenv("SOVEREIGN_LB_IP", "")
	p := &nsPDM{}
	h := NewWithPDM(silentLogger(), p)
	add := func(body string) (int, ParentDomain) {
		w := httptest.NewRecorder()
		h.AddParentDomain(w, httptest.NewRequest(http.MethodPost, "/api/v1/sovereign/parent-domains", strings.NewReader(body)))
		var got ParentDomain
		_ = json.Unmarshal(w.Body.Bytes(), &got)
		return w.Code, got
	}
	t.Setenv("POOL_DOMAIN_MANAGER_URL", "")
	code, got := add(`{"name":"acme.invalid","role":"org-pool","registrarKind":"dynadot"}`)
	if code != http.StatusCreated || got.FlipStatus != FlipStatusNotDelegated || got.FlippedAt != nil || !reflect.DeepEqual(got.NameServers, []string{"ns1.k9s.acme.io", "ns2.k9s.acme.io"}) ||
		got.FlipMessage != "not delegated: set the name servers of acme.invalid at its registrar to ns1.k9s.acme.io, ns2.k9s.acme.io" {
		t.Fatalf("not a parent: status=%d answer=%+v, want 201 not-delegated with the name servers to set", code, got)
	}
	if got := p.got(); len(got) != 0 {
		t.Fatalf("set-ns requests %q on a Sovereign that is not a parent, want none", got)
	}
	t.Setenv("POOL_DOMAIN_MANAGER_URL", "http://pool-domain-manager.parent.test")
	if code, _ := add(`{"name":"acme2.invalid","role":"org-pool","registrarKind":"dynadot"}`); code != http.StatusUnprocessableEntity {
		t.Fatalf("a parent without a token: status=%d, want 422", code)
	}
	code, got = add(`{"name":"acme2.invalid","role":"org-pool","registrarKind":"dynadot","registrarToken":"tok"}`)
	if code != http.StatusCreated || got.FlipStatus != FlipStatusReady || got.FlippedAt == nil {
		t.Fatalf("a parent: status=%d answer=%+v, want 201 ready", code, got)
	}
	if got, want := p.got(), []string{"dynadot acme2.invalid tok ns1.k9s.acme.io,ns2.k9s.acme.io"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("set-ns requests %q, want only the parent's %q", got, want)
	}
}

// ruleOther is the other deployment of the rule's two tables in the state id beside the pool domain z: "none" (nil); L, a live Sovereign holding z
// locally; W, a wiped one holding z locally whose give-back failed (not released); C, a central one serving z; N, a central one naming z as its apps
// pool, outside its served set; O, one recorded before the decision existed; E and U, Sovereigns of one region whose own domain is z or lies under it.
func ruleOther(id, z string) *Deployment {
	if id == "none" {
		return nil
	}
	req := provisioner.Request{SovereignFQDN: "k1.b.io", ParentDomains: []provisioner.ParentDomain{{Name: "b.io", Role: provisioner.ParentDomainRolePrimary}}}
	switch id {
	case "L", "W":
		req.SovereignFQDN, req.OrgNames = "t330"+strings.ToLower(id)+".omani.works", local(z, id == "W")
	case "C":
		req.OrgNames.PoolZones = []string{z}
	case "N":
		req.OrgNames.PoolZones = []string{"omani.homes"}
	case "E":
		req.SovereignFQDN, req.OrgNames.Local = z, true
	case "U":
		req.SovereignFQDN, req.OrgNames.Local = "t9."+z, true
	}
	if id == "L" || id == "W" || id == "N" {
		req.ParentDomains = append(req.ParentDomains, provisioner.ParentDomain{Name: z, Role: provisioner.ParentDomainRoleOrgPool})
	}
	dep := &Deployment{ID: id, Status: "ready", Request: req}
	if id == "W" {
		dep.Status = "wiped"
	}
	return dep
}

// ruleCreate is the body of a create of the rule's table: local (one region), two (two regions) or central (two regions, made central by centralDNS),
// naming z as its org-pool entry or none ("-"), with the own domain own under the primary acme.io. A local or two-region create's zone is delegated.
func ruleCreate(kind, names, own string) []byte {
	domains := []map[string]string{{"name": "acme.io", "role": "primary"}}
	if names != "-" {
		domains = append(domains, map[string]string{"name": names, "role": "org-pool"})
	}
	var body map[string]any
	if kind == "local" {
		_ = json.Unmarshal(createBodyOf(own), &body)
	} else {
		_ = json.Unmarshal(wizardHuaweiBody("m7n.xlarge.8", "m7n.2xlarge.8"), &body)
		body["sovereignFQDN"], body["sovereignSubdomain"] = own, strings.Split(own, ".")[0]
	}
	body["parentDomains"] = domains
	raw, _ := json.Marshal(body)
	return raw
}

// The rule of who holds a pool domain as one table, each cell run through CreateDeployment (holdersBeside, Decided, OrgPoolRefusal under the create
// lock): every create, local, two-region or central, naming the pool domain z = omani.trade or none, its own domain z, under z or apart from it, beside each state
// of another deployment (ruleOther). An accepted cell names the served set the deployment keeps, its first the Applications pool: Az (local, given z),
// A0 (local, given none), Az4 (z, homes, rest, works), A4 (homes, rest, trade, works), A3 (homes, rest, works). A refused one names its sentence:
// self (z is, or lies over, its own domain), held (held locally by the other), again (run the wipe of the other again), used (used centrally by the
// other); u: marks a cell the rule leaves open, refused.
func TestTheRuleOfWhoHoldsAPoolDomainAsOneTable(t *testing.T) {
	setHuaweiOperatorConfig(t, "me-east-215")
	createHandler(t, &fakePDM{})
	const z, suffix = "omani.trade", ": an Organization pool domain is given whole to one Sovereign"
	states := []string{"none", "L", "W", "C", "N", "O", "E", "U"}
	served := map[string]string{"Az": z, "A0": "", "Az4": "omani.trade,omani.homes,omani.rest,omani.works", "A4": "omani.homes,omani.rest,omani.trade,omani.works", "A3": "omani.homes,omani.rest,omani.works"}
	sentence := map[string]string{"self": "the domain omani.trade is, or lies over, this Sovereign's own domain", "held": "the domain omani.trade is held locally by the deployment <id>",
		"again": "the domain omani.trade is held by the deployment <id>, wiped without giving it back to the parent: run the wipe of <id> again", "used": "the domain omani.trade is used centrally by the deployment <id>"}
	for _, row := range []struct{ create, cells string }{ // create: kind, the pool domain it names, its own domain; cells: beside none, L, W, C, N, O, E, U
		{"local omani.trade omani.trade", "self self self self self self self self"},
		{"local omani.trade t3.omani.trade", "self self self self self self self self"},
		{"local omani.trade k8s.acme.io", "Az held again used used used used used"},
		{"local - omani.trade", "A0 u:held again u:used u:used u:used A0 A0"},
		{"local - t3.omani.trade", "A0 u:held again A0 A0 A0 A0 A0"},
		{"local - k8s.acme.io", "A0 A0 A0 A0 A0 A0 A0 A0"},
		{"two omani.trade k8s.acme.io", "Az held again used used used used used"}, // NET-200: two regions are delegated and hold the pool domain locally
		{"central omani.trade omani.trade", "Az4 held again Az4 Az4 Az4 Az4 Az4"},
		{"central omani.trade t3.omani.trade", "Az4 held again Az4 Az4 Az4 Az4 Az4"},
		{"central omani.trade k8s.acme.io", "Az4 held again Az4 Az4 Az4 Az4 Az4"},
		{"central - omani.trade", "A4 held again A4 A4 A4 A4 A4"},
		{"central - t3.omani.trade", "A4 held again A4 A4 A4 A4 A4"},
		{"central - k8s.acme.io", "A4 A3 A3 A4 A4 A4 A4 A4"},
	} {
		f := strings.Fields(row.create)
		for i, cell := range strings.Fields(row.cells) {
			name, cell, h := row.create+" beside "+states[i], strings.TrimPrefix(cell, "u:"), NewWithPDM(silentLogger(), &fakePDM{})
			if other := ruleOther(states[i], z); other != nil {
				h.deployments.Store(other.ID, other)
			}
			before := count(h)
			centralDNS(t, f[0] == "central")
			w := createOn(h, ruleCreate(f[0], f[1], f[2]))
			var got struct{ ID, Error, Detail string }
			_ = json.Unmarshal(w.Body.Bytes(), &got)
			if want, accept := served[cell]; accept {
				dep, ok := h.deployments.Load(got.ID)
				if w.Code != http.StatusCreated || !ok {
					t.Errorf("%s: status=%d body=%s, want accepted with %q", name, w.Code, w.Body.String(), want)
					continue
				}
				select { // the provisioning the create started ends at once (no tofu) before the work directory is removed
				case <-dep.(*Deployment).done:
				case <-time.After(30 * time.Second):
					t.Fatalf("%s: the provisioning of the create does not end", name)
				}
				names, apps := keptOrgNames(dep.(*Deployment)), dep.(*Deployment).Request.TenantParentDomain()
				if names.Local != (f[0] != "central") || strings.Join(names.PoolZones, ",") != want || apps != "" && apps != names.PoolZones[0] {
					t.Errorf("%s: kept %+v with the apps pool %q, want local=%t serving %q, the apps pool first", name, names, apps, f[0] != "central", want)
				}
			} else if want := strings.ReplaceAll(sentence[cell], "<id>", states[i]) + suffix; w.Code != http.StatusConflict || got.Error != "org-pool-domain-taken" || got.Detail != want || count(h) != before {
				t.Errorf("%s: status=%d body=%s (%d stored, %d before), want 409 %q", name, w.Code, w.Body.String(), count(h), before, want)
			}
		}
	}
}

// The wipe's part of the rule as one table, each row run through WipeDeployment: the pool domain omani.trade of a Sovereign that holds it locally and
// was delegated it at the registrar, beside each state of another deployment (ruleOther), is given back to the parent's name servers and forgotten, or
// only forgotten while the other holds it locally; when the give-back fails it is kept with the sentence of the wipe's report; one never delegated, and
// a central Sovereign, send nothing.
func TestTheWipeOfAPoolDomainAsOneTable(t *testing.T) {
	const z = "omani.trade"
	back, parentNS := []string{"dynadot omani.trade key:secret ns1.parent.test"}, []string{"ns1.parent.test"}
	failed := "sovereign dns teardown: the Organization pool domain omani.trade is not given back to the parent: the parent's zone omani.trade names no name server"
	for _, c := range []struct {
		beside string               // the other deployment
		names  provisioner.OrgNames // the decision of the wiped Sovereign
		ns     []string             // the name servers of the parent's zone omani.trade
		sent   []string             // the registrar requests: given back, or none
		kept   string               // the zones still delegated after the wipe
		err    string               // the error of the wipe's report
	}{
		{"none", local(z, true), parentNS, back, "", ""},
		{"L", local(z, true), parentNS, nil, "", ""},
		{"W", local(z, true), parentNS, nil, "", ""},
		{"C", local(z, true), parentNS, back, "", ""},
		{"N", local(z, true), parentNS, back, "", ""},
		{"O", local(z, true), parentNS, back, "", ""},
		{"E", local(z, true), parentNS, back, "", ""},
		{"U", local(z, true), parentNS, back, "", ""},
		{"none", local(z, true), nil, nil, z, failed},
		{"none", local(z, false), parentNS, nil, "", ""},
		{"none", provisioner.OrgNames{PoolZones: []string{z}}, parentNS, nil, "", ""},
	} {
		p := &nsPDM{}
		h, client := poolHandler(t, p)
		h.SetPowerDNSZoneClient(parentZones{client, map[string][]string{z: c.ns}})
		if other := ruleOther(c.beside, z); other != nil {
			h.deployments.Store(other.ID, other)
		}
		dep := poolDeployment("wipe0330tabl0000", "t330d.omani.works", c.names)
		dep.Request.ParentDomains[1].Name = z
		wipeOnce(t, h, stored(h, "failed", dep))
		dep.mu.Lock()
		errs := strings.Join(dep.lastWipeReport.Errors, "; ")
		dep.mu.Unlock()
		if got := p.got(); !reflect.DeepEqual(got, c.sent) || strings.Join(keptOrgNames(dep).Delegated, ",") != c.kept || !strings.Contains(errs, c.err) || c.err == "" && strings.Contains(errs, "pool domain") {
			t.Errorf("%+v beside %s: requests %q, still delegated %q, errors %q; want %q, %q, %q", c.names, c.beside, got, keptOrgNames(dep).Delegated, errs, c.sent, c.kept, c.err)
		}
	}
}
