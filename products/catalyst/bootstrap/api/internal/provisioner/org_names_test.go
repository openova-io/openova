package provisioner

// org_names_test.go — SOV-330: the parent's kept decision on where an Organization's names live, the kit key that carries it to the child, the
// registrar delegation of each Organization pool domain at T1 and its undoing at the wipe, read by the exact requests to a fake registrar.

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// setNS is one request to the registrar: kind, zone, name servers and glue address.
type setNS struct {
	kind, zone, glue string
	servers          []string
}

// fakeRegistrar records every request and fails those of the zones in fail.
type fakeRegistrar struct {
	mu    sync.Mutex
	calls []setNS
	fail  map[string]bool
}

func (r *fakeRegistrar) SetNameServers(_ context.Context, kind, zone string, servers []string, glue string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, setNS{kind, zone, glue, append([]string(nil), servers...)})
	if r.fail[zone] {
		return errors.New("registrar refused")
	}
	return nil
}

func (r *fakeRegistrar) got() []setNS {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]setNS(nil), r.calls...)
}

// parentNS is the parent's PowerDNS: the name servers of each zone it holds.
type parentNS map[string][]string

func (p parentNS) ZoneNameServers(_ context.Context, zone string) ([]string, error) {
	ns, ok := p[zone]
	if !ok {
		return nil, errors.New("zone not found")
	}
	return ns, nil
}

// poolDomains is a primary domain and two Organization pool domains, the second written with capitals, a trailing dot and a registrar of its own.
func poolDomains() []ParentDomain {
	return []ParentDomain{
		{Name: "omani.works", Role: ParentDomainRolePrimary},
		{Name: "omani.homes", Role: ParentDomainRoleOrgPool},
		{Name: "Omani.Rest.", Role: ParentDomainRoleOrgPool, RegistrarKind: "Dynadot"},
		{Name: "omani.homes", Role: ParentDomainRoleOrgPool},
	}
}

func TestDecideOrgNamesIsLocalExactlyWhenTheZoneIsDelegated(t *testing.T) {
	req := Request{SovereignFQDN: "t1.omani.works", Region: "me-east-215", ParentDomains: poolDomains()}
	for name, c := range map[string]struct {
		zone ZoneDelegation
		want OrgNames
	}{
		"delegated":      {delegate, OrgNames{Local: true, PoolZones: []string{"omani.homes", "omani.rest"}}},
		"created before": {ZoneDelegation{}, OrgNames{}},
		"two regions":    {ZoneDelegation{Decision: zoneDelegationOf("delegated", 2)}, OrgNames{Local: true, PoolZones: []string{"omani.homes", "omani.rest"}}},
		"upstream":       {ZoneDelegation{Decision: zoneDelegationOf("upstream-managed", 1)}, OrgNames{}},
	} {
		req.ZoneDelegation = c.zone
		if got := DecideOrgNames(req); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %+v, want %+v", name, got, c.want)
		}
	}
	// The handler decides the zone first, from the request; one region of the
	// legacy fields and DNS_MODE delegated is a local decision.
	req.OwnDoc = &OwnDocResult{} // the handler's one read: no document
	var err error
	if req.ZoneDelegation, err = DecideZoneDelegation(req); err != nil {
		t.Fatal(err)
	}
	if got := DecideOrgNames(req); !got.Local {
		t.Errorf("one region, decided by DecideZoneDelegation: %+v, want local", got)
	}
}

// The kit key ORG_DNS=local reaches the child's variables document exactly for a local decision, and ORG_POOL_DOMAINS carries the pool domains the child
// serves: those given to it, or the served set of a central decision. A kit key of the request never sets either. The document is valid either way.
func TestChildVariablesCarryOrgDNSOnlyForALocalDecision(t *testing.T) {
	req := Request{SovereignFQDN: "t1.omani.works", Region: "me-east-215"}
	for name, c := range map[string]struct {
		names      OrgNames
		dns, pools string
	}{
		"local":          {OrgNames{Local: true, PoolZones: []string{"omani.homes"}}, OrgDNSLocal, "omani.homes"},
		"central":        {OrgNames{PoolZones: []string{"omani.homes", "omani.rest"}}, "", "omani.homes,omani.rest"},
		"created before": {OrgNames{}, "", ""},
	} {
		req.OrgNames, req.KitKeys = c.names, map[string]string{"ORG_DNS": "local", "ORG_POOL_DOMAINS": "omani.trade"}
		doc, err := childVariables(req, "https://api.parent.test")
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		dns, hasDNS := doc["ORG_DNS"]
		pools, hasPools := doc["ORG_POOL_DOMAINS"]
		if dns != c.dns || hasDNS != (c.dns != "") || pools != c.pools || hasPools != (c.pools != "") {
			t.Errorf("%s: ORG_DNS %q (present %t), ORG_POOL_DOMAINS %q (present %t), want %q and %q", name, dns, hasDNS, pools, hasPools, c.dns, c.pools)
		}
	}
}

// seededPools is the pool domains the parent seeds.
var seededPools = []string{"omani.homes", "omani.rest", "omani.trade", "omani.works"}

// byoRequest is a Sovereign whose own domain is fqdn, its primary, with the Organization pool domains pools.
func byoRequest(fqdn string, names OrgNames, pools ...string) Request {
	req := Request{SovereignFQDN: fqdn, ParentDomains: []ParentDomain{{Name: fqdn, Role: ParentDomainRolePrimary}}, OrgNames: names}
	for _, pool := range pools {
		req.ParentDomains = append(req.ParentDomains, ParentDomain{Name: pool, Role: ParentDomainRoleOrgPool})
	}
	return req
}

// poolRequest is a Sovereign sub.<pool domain> whose primary is that pool domain.
func poolRequest(sub, poolDomain string, names OrgNames, pools ...string) Request {
	req := byoRequest(sub+"."+poolDomain, names, pools...)
	req.ParentDomains[0].Name = poolDomain
	return req
}

// localNames is a local decision with the pool zones zones.
func localNames(zones ...string) OrgNames { return OrgNames{Local: true, PoolZones: zones} }

// holder is another deployment as the rule reads it.
func holder(id string, wiped bool, req Request) Holder {
	return Holder{ID: id, Wiped: wiped, Request: req}
}

// A local create is refused a pool zone another deployment holds locally (one
// wiped whose give-back failed names the wipe to run again), one another uses
// centrally (in its served set, every seeded one for a record without a set,
// its apps pool, or its own domain under the zone) and one over its own domain; a released
// deployment, a wiped central one and an unrelated served set are no reason.
func TestALocalCreateIsRefusedAPoolZoneHeldLocallyOrUsedCentrallyByAnother(t *testing.T) {
	req := byoRequest("acme.io", localNames("omani.trade"), "Omani.Trade.")
	failed := OrgNames{Local: true, PoolZones: []string{"omani.trade"}, Delegated: []string{"omani.trade"}}
	for name, c := range map[string]struct {
		req   Request
		other Holder
		want  string
	}{
		"held locally":                          {req, holder("L", false, byoRequest("b.io", localNames("omani.trade"), "omani.trade")), "the domain omani.trade is held locally by the deployment L"},
		"wiped, its give-back failed":           {req, holder("L", true, byoRequest("b.io", failed, "omani.trade")), "the domain omani.trade is held by the deployment L, wiped without giving it back to the parent: run the wipe of L again"},
		"wiped and released":                    {req, holder("L", true, byoRequest("b.io", localNames("omani.trade"), "omani.trade")), ""},
		"in another's served set":               {req, holder("C", false, byoRequest("c.io", OrgNames{PoolZones: []string{"omani.trade"}})), "the domain omani.trade is used centrally by the deployment C"},
		"a central record without a served set": {req, holder("C", false, byoRequest("c.io", OrgNames{})), "the domain omani.trade is used centrally by the deployment C"},
		"another's apps pool, not served":       {req, holder("C", false, byoRequest("c.io", OrgNames{PoolZones: []string{"omani.homes"}}, "Omani.Trade.")), "the domain omani.trade is used centrally by the deployment C"},
		"another's own domain under it":         {req, holder("T", false, byoRequest("t3.omani.trade", localNames())), "the domain omani.trade is used centrally by the deployment T"},
		"a wiped central record":                {req, holder("C", true, byoRequest("c.io", OrgNames{})), ""},
		"outside another's served set":          {req, holder("C", false, byoRequest("c.io", OrgNames{PoolZones: []string{"omani.homes"}})), ""},
		"over its own domain":                   {byoRequest("t5.omani.works", localNames("omani.works"), "omani.works"), holder("X", false, byoRequest("x.io", localNames())), "the domain omani.works is, or lies over, this Sovereign's own domain"},
	} {
		if got := OrgPoolRefusal(c.req, []Holder{c.other}, seededPools); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

// A central create serves the seeded pool domains no other deployment holds
// locally (one wiped whose give-back failed still holds), and is never refused
// only because a local holder exists; it is refused when its own domain or its
// apps pool (its first org-pool entry) lies under a zone another holds locally,
// or when it would serve nothing.
func TestACentralCreateServesTheSeededPoolDomainsNoOtherDeploymentHoldsLocally(t *testing.T) {
	others := []Holder{
		holder("L", false, byoRequest("l.io", localNames("omani.trade"), "omani.trade")),
		holder("W", true, byoRequest("w.io", OrgNames{Local: true, PoolZones: []string{"omani.rest"}, Delegated: []string{"omani.rest"}}, "omani.rest")),
		holder("R", true, byoRequest("r.io", localNames("omani.homes"), "omani.homes")),
	}
	served := Served(others, seededPools)
	if want := []string{"omani.homes", "omani.works"}; !reflect.DeepEqual(served, want) {
		t.Fatalf("served %q, want %q", served, want)
	}
	for name, c := range map[string]struct {
		req  Request
		want string
	}{
		"beside the local holders":       {byoRequest("k9.acme.io", OrgNames{PoolZones: served}), ""},
		"its own domain in a local pool": {poolRequest("t3", "omani.trade", OrgNames{PoolZones: served}), "the domain omani.trade is held locally by the deployment L"},
		"in the pool of a wiped holder":  {poolRequest("t4", "omani.rest", OrgNames{PoolZones: served}), "run the wipe of W again"},
		"its apps pool held locally":     {byoRequest("c.io", OrgNames{PoolZones: served}, "Omani.Trade."), "the domain omani.trade is held locally by the deployment L"},
		"its apps pool, wiped holder":    {byoRequest("c.io", OrgNames{PoolZones: served}, "omani.rest"), "run the wipe of W again"},
		"its apps pool served":           {byoRequest("c.io", OrgNames{PoolZones: served}, "omani.homes"), ""},
		"nothing left to serve":          {byoRequest("k9.acme.io", OrgNames{}), "no pool domain the parent seeds is left to serve centrally"},
	} {
		if got := OrgPoolRefusal(c.req, others, seededPools); !strings.Contains(got, c.want) || (got == "") != (c.want == "") {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
	all := append(others, holder("H", false, byoRequest("h.io", localNames("omani.homes", "omani.works"), "omani.homes", "omani.works")))
	if got := Served(all, seededPools); len(got) != 0 {
		t.Errorf("served beside holders of every seeded pool domain %q, want none", got)
	}
}

// A local decision is never given a pool domain over its own domain or its
// primary: the registrar delegation would take the zone its own name lies in.
func TestOrgPoolSelfConflictRefusesAPoolDomainOverTheSovereignsOwnDomain(t *testing.T) {
	for name, c := range map[string]struct {
		req  Request
		want string
	}{
		"the pool domain is its primary": {poolRequest("t5", "omani.works", localNames("omani.works"), "omani.works"), "omani.works"},
		"the pool domain is its own":     {byoRequest("acme.io", localNames("acme.io"), "acme.io"), "acme.io"},
		"another pool domain":            {poolRequest("t5", "omani.works", localNames("omani.homes"), "omani.homes"), ""},
		"central names":                  {poolRequest("t5", "omani.works", OrgNames{}, "omani.works"), ""},
	} {
		if got := OrgPoolSelfConflict(c.req); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

func TestPoolZonesOwedAreTheLocalPoolZonesNotDelegated(t *testing.T) {
	result := &Result{NameServers: startServers()}
	names := OrgNames{Local: true, PoolZones: []string{"omani.homes", "omani.rest"}, Delegated: []string{"omani.homes"}}
	if got := PoolZonesOwed(names, result); !reflect.DeepEqual(got, []string{"omani.rest"}) {
		t.Errorf("owed %q, want [omani.rest]", got)
	}
	for name, c := range map[string]struct {
		names  OrgNames
		result *Result
	}{
		"central":         {OrgNames{PoolZones: []string{"omani.homes"}}, result},
		"no result":       {names, nil},
		"no name servers": {names, &Result{}},
	} {
		if got := PoolZonesOwed(c.names, c.result); len(got) != 0 {
			t.Errorf("%s: owed %q, want none", name, got)
		}
	}
}

// poolEvents runs StartPoolZoneDelegation and returns its events and the zones it keeps as delegated once no run of the zones is left.
func poolEvents(t *testing.T, reg PoolZoneRegistrar, names OrgNames, result *Result) ([]string, []string) {
	t.Helper()
	var mu sync.Mutex
	events, kept := []string{}, []string{}
	StartPoolZoneDelegation(reg, names, poolDomains(), result, DelegationHolder{}, func(ev Event) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, ev.Level+": "+ev.Message)
	}, func(zone string) {
		mu.Lock()
		defer mu.Unlock()
		kept = append(kept, zone)
	})
	for _, zone := range names.PoolZones {
		waitForNoRun(t, zone)
	}
	mu.Lock()
	defer mu.Unlock()
	return append([]string(nil), events...), append([]string(nil), kept...)
}

// At T1 the parent sets, at each pool domain's registrar, the names of the Sovereign's name servers, after they answered for that pool zone over UDP
// and TCP, and keeps each zone as delegated; a zone already delegated is not asked again.
func TestStartPoolZoneDelegationSetsTheNameServersOfEachPoolZoneOnceTheyAnswer(t *testing.T) {
	asked := answeringProbe(t)
	reg := &fakeRegistrar{}
	names := OrgNames{Local: true, PoolZones: []string{"omani.homes", "omani.rest", "omani.trade"}, Delegated: []string{"omani.trade"}}
	_, kept := poolEvents(t, reg, names, &Result{SovereignFQDN: "t1.omani.works", NameServers: startServers()})
	got := reg.got()
	slices.SortFunc(got, func(a, b setNS) int { return strings.Compare(a.zone, b.zone) })
	if want := []setNS{{"dynadot", "omani.homes", "203.0.113.1", []string{"ns1.t1.omani.works"}}, {"dynadot", "omani.rest", "203.0.113.1", []string{"ns1.t1.omani.works"}}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("registrar requests %+v, want one per owed zone %+v", got, want)
	}
	if slices.Sort(kept); !reflect.DeepEqual(kept, []string{"omani.homes", "omani.rest"}) {
		t.Errorf("kept as delegated %q, want omani.homes and omani.rest", kept)
	}
	for _, zone := range []string{"omani.homes", "omani.rest"} {
		for _, network := range []string{"udp", "tcp"} {
			if !strings.Contains(strings.Join(asked(), "|"), network+" 203.0.113.1 "+zone) {
				t.Errorf("the name server was not asked for %s over %s before the write: %q", zone, network, asked())
			}
		}
	}
}

// A name server that never answers for the pool zone gets no registrar request before the deadline: the pool domain stays with the parent.
func TestStartPoolZoneDelegationWritesNothingWhileTheNameServerIsSilent(t *testing.T) {
	saved, deadline := DelegationProbe, DelegationDeadline
	DelegationProbe = func(context.Context, string, string, string) error { return errors.New("no answer") }
	DelegationDeadline = 200 * time.Millisecond
	t.Cleanup(func() { DelegationProbe, DelegationDeadline = saved, deadline })
	reg := &fakeRegistrar{}
	events, kept := poolEvents(t, reg, OrgNames{Local: true, PoolZones: []string{"omani.homes"}}, &Result{NameServers: startServers()})
	if got := reg.got(); len(got) != 0 {
		t.Fatalf("registrar requests %+v while the name server is silent, want none", got)
	}
	if len(kept) != 0 || len(events) == 0 || !strings.HasPrefix(events[len(events)-1], "error: the delegation of omani.homes was not written before the deadline") {
		t.Fatalf("kept %q, events %q", kept, events)
	}
}

// Without a registrar, a central decision or a result without name servers nothing is asked; without a registrar it says which pool domains stay.
func TestStartPoolZoneDelegationSendsNothingWithoutADecisionOrARegistrar(t *testing.T) {
	answeringProbe(t)
	reg := &fakeRegistrar{}
	poolEvents(t, reg, OrgNames{PoolZones: []string{"omani.homes"}}, &Result{NameServers: startServers()})
	poolEvents(t, reg, OrgNames{Local: true, PoolZones: []string{"omani.homes"}}, &Result{})
	if got := reg.got(); len(got) != 0 {
		t.Fatalf("registrar requests %+v, want none", got)
	}
	events, _ := poolEvents(t, nil, OrgNames{Local: true, PoolZones: []string{"omani.homes"}}, &Result{NameServers: startServers()})
	if len(events) != 1 || !strings.HasPrefix(events[0], "error: the Organization pool domains omani.homes are not delegated") {
		t.Fatalf("events %q", events)
	}
}

// The registrar is never asked without the Sovereign's own address as glue: name servers with no address, or with two different ones, get no request
// and an error Event names the pool domains the parent keeps.
func TestStartPoolZoneDelegationSendsNoRequestWithoutTheSovereignsOwnAddress(t *testing.T) {
	answeringProbe(t)
	reg := &fakeRegistrar{}
	for name, servers := range map[string][]NameServer{
		"no address":         {{Name: "ns1.t1.omani.works."}},
		"two different ones": {{Name: "ns1.t1.omani.works.", Address: "203.0.113.1"}, {Name: "ns2.t1.omani.works.", Address: "203.0.113.2"}},
	} {
		events, kept := poolEvents(t, reg, localNames("omani.homes"), &Result{NameServers: servers})
		if len(kept) != 0 || len(events) != 1 || !strings.HasPrefix(events[0], "error: the Organization pool domains omani.homes are not delegated: the Sovereign's name servers name no one address") {
			t.Errorf("%s: kept %q, events %q", name, kept, events)
		}
	}
	if got := reg.got(); len(got) != 0 {
		t.Fatalf("registrar requests %+v, want none", got)
	}
}

// keptDecision is a decision the wipe reads and forgets given zones of, as the handler's record does.
type keptDecision struct {
	mu    sync.Mutex
	names OrgNames
}

func (k *keptDecision) read() OrgNames {
	k.mu.Lock()
	defer k.mu.Unlock()
	names := k.names
	names.Delegated = slices.Clone(names.Delegated)
	return names
}

func (k *keptDecision) forget(zone string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.names.Delegated = slices.DeleteFunc(slices.Clone(k.names.Delegated), func(z string) bool { return z == zone })
}

// The wipe gives back only the pool zones the parent delegated to the Sovereign, to the name servers of the parent's own zone of that name, and
// forgets each one given back; one that fails is returned and kept, so the wipe run again gives back that one alone, and a third run sends nothing.
func TestRemovePoolZoneDelegationGivesBackOnlyTheZonesDelegatedAndForgetsThem(t *testing.T) {
	parent := parentNS{"omani.homes": {"ns1.parent.test", "ns2.parent.test"}, "omani.rest": {"ns1.parent.test"}, "omani.trade": {"ns1.parent.test"}}
	kept := &keptDecision{names: OrgNames{Local: true, PoolZones: []string{"omani.homes", "omani.rest", "omani.trade"}, Delegated: []string{"omani.homes", "omani.rest"}}}
	reg := &fakeRegistrar{fail: map[string]bool{"omani.rest": true}}
	err := RemovePoolZoneDelegation(context.Background(), reg, parent, kept.read, poolDomains(), nil, kept.forget, nil)
	if err == nil || !strings.Contains(err.Error(), "omani.rest is not given back to the parent: set the name servers of omani.rest") {
		t.Fatalf("error %v, want the refused omani.rest", err)
	}
	want := []setNS{{"dynadot", "omani.homes", "", []string{"ns1.parent.test", "ns2.parent.test"}}, {"dynadot", "omani.rest", "", []string{"ns1.parent.test"}}}
	if got := reg.got(); !reflect.DeepEqual(got, want) {
		t.Fatalf("registrar requests %+v, want %+v (omani.trade was never delegated)", got, want)
	}
	if got := kept.read().Delegated; !reflect.DeepEqual(got, []string{"omani.rest"}) {
		t.Fatalf("kept as delegated %q, want [omani.rest]", got)
	}
	again := &fakeRegistrar{}
	for run := 2; run <= 3; run++ {
		if err := RemovePoolZoneDelegation(context.Background(), again, parent, kept.read, poolDomains(), nil, kept.forget, nil); err != nil {
			t.Fatalf("run %d: %v", run, err)
		}
	}
	if got, want := again.got(), []setNS{{"dynadot", "omani.rest", "", []string{"ns1.parent.test"}}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("registrar requests of the runs again %+v, want %+v", got, want)
	}
	if got := kept.read().Delegated; len(got) != 0 {
		t.Fatalf("kept as delegated %q, want none", got)
	}
}

// A pool zone never delegated gets no request at the wipe, whether the decision is central or local with name servers; the run that would have
// delegated it is ended first.
func TestRemovePoolZoneDelegationOfAPoolZoneNeverDelegatedSendsNothing(t *testing.T) {
	parent := parentNS{"omani.homes": {"ns1.parent.test"}}
	reg := &fakeRegistrar{}
	running := make(chan struct{})
	startDelegationRun(canonicalZone("omani.homes"), DelegationHolder{}, func(ctx context.Context) { close(running); <-ctx.Done() })
	<-running
	for name, names := range map[string]OrgNames{
		"central":                {PoolZones: []string{"omani.homes"}},
		"local, owed":            localNames("omani.homes"),
		"local, another written": {Local: true, PoolZones: []string{"omani.homes"}, Delegated: []string{}},
	} {
		read := func() OrgNames { return names }
		if err := RemovePoolZoneDelegation(context.Background(), reg, parent, read, poolDomains(), nil, nil, nil); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if got := reg.got(); len(got) != 0 {
		t.Fatalf("registrar requests %+v, want none", got)
	}
	waitForNoRun(t, "omani.homes")
}

// A pool zone another deployment now holds locally (one wiped whose give-back
// failed too) is theirs at the wipe: no request, its run is not ended, and it
// is only forgotten here. A central user of a zone (t3.omani.trade) and a
// Sovereign whose own domain lies under it (t4.omani.rest) need it at the
// parent's name servers: both are given back.
func TestRemovePoolZoneDelegationGivesBackAZoneUsedCentrallyAndOnlyForgetsOneHeldLocally(t *testing.T) {
	parent := parentNS{"omani.homes": {"ns1.parent.test"}, "omani.rest": {"ns1.parent.test"}, "omani.trade": {"ns1.parent.test"}, "omani.works": {"ns1.parent.test"}}
	reg := &fakeRegistrar{}
	others := []Holder{
		holder("acme", false, byoRequest("acme.io", localNames("omani.homes"), "omani.homes")),
		holder("W", true, byoRequest("w.io", OrgNames{Local: true, PoolZones: []string{"omani.works"}, Delegated: []string{"omani.works"}}, "omani.works")),
		holder("t3", false, poolRequest("t3", "omani.trade", OrgNames{PoolZones: []string{"omani.trade"}})),
		holder("t4", false, byoRequest("t4.omani.rest", localNames())),
	}
	running := make(chan struct{})
	startDelegationRun(canonicalZone("omani.homes"), DelegationHolder{}, func(ctx context.Context) { close(running); <-ctx.Done() })
	<-running
	t.Cleanup(func() { StopDelegation("omani.homes") })
	all := []string{"omani.homes", "omani.rest", "omani.trade", "omani.works"}
	kept := &keptDecision{names: OrgNames{Local: true, PoolZones: all, Delegated: all}}
	var events []string
	if err := RemovePoolZoneDelegation(context.Background(), reg, parent, kept.read, poolDomains(), func(zone string) bool { return HeldLocally(others, zone) }, kept.forget, func(level, msg string) { events = append(events, level+": "+msg) }); err != nil {
		t.Fatalf("RemovePoolZoneDelegation: %v", err)
	}
	if got, want := reg.got(), []setNS{{"dynadot", "omani.rest", "", []string{"ns1.parent.test"}}, {"dynadot", "omani.trade", "", []string{"ns1.parent.test"}}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("registrar requests %+v, want %+v", got, want)
	}
	if got := kept.read().Delegated; len(got) != 0 {
		t.Errorf("kept as delegated %q, want none: given back or forgotten", got)
	}
	if !strings.Contains(strings.Join(events, "\n"), "info: the Organization pool domain omani.homes is now held locally by another deployment: it is not given back to the parent, only forgotten here") {
		t.Errorf("events %q, want the held pool domain said", events)
	}
	delegationRunsMu.Lock()
	_, still := delegationRuns[canonicalZone("omani.homes")]
	delegationRunsMu.Unlock()
	if !still {
		t.Error("the delegation run of omani.homes, a zone another deployment holds locally, was ended")
	}
}

// DecideCreate answers each cause a create is refused for with its own status,
// error and detail, and a create decided from a mothership's document with
// none: the read failed, no read was passed on, the parent is a Sovereign
// (SOV-810), an Organization pool domain is another's (SOV-330).
func TestDecideCreateAnswersEachRefusalWithItsOwnStatus(t *testing.T) {
	t.Setenv("CATALYST_API_PUBLIC_URL", ownAPIURL)
	req := Request{SovereignFQDN: "t31.omani.works", Region: "me-east-215",
		ParentDomains: []ParentDomain{{Name: "omani.homes", Role: ParentDomainRoleOrgPool}}}
	mothership := &OwnDocResult{Own: ownDocument(t, "mothership"), Found: true}
	sovereign := &OwnDocResult{Own: ownDocument(t, "sovereign"), Found: true}
	held := []Holder{holder("L", false, byoRequest("b.io", localNames("omani.homes"), "omani.homes"))}
	for name, c := range map[string]struct {
		own     *OwnDocResult
		readErr error
		others  []Holder
		status  int
		err     string
		detail  string
	}{
		"the read failed":           {nil, errors.New("the API server is not reachable"), nil, 503, "variables-document-unreadable", "the API server is not reachable"},
		"no read passed on":         {nil, nil, nil, 500, "variables-document-not-built", "Request.OwnDoc"},
		"the parent is a Sovereign": {sovereign, nil, nil, 409, "parent-not-a-mothership", ErrNotAMothership.Error()},
		"the pool domain is held":   {mothership, nil, held, 409, "org-pool-domain-taken", "the domain omani.homes is held locally by the deployment L: an Organization pool domain is given whole to one Sovereign"},
		"decided":                   {mothership, nil, nil, 0, "", ""},
	} {
		decided, refusal := DecideCreate(req, c.own, c.readErr, c.others, []string{"omani.homes"})
		if c.status == 0 {
			if refusal != nil || !decided.ZoneDelegation.Delegated() || !reflect.DeepEqual(decided.OrgNames, localNames("omani.homes")) {
				t.Errorf("%s: refused %+v, decided %+v and %+v, want a delegated zone and local names", name, refusal, decided.ZoneDelegation, decided.OrgNames)
			}
			continue
		}
		if refusal == nil || refusal.Status != c.status || refusal.Error != c.err || !strings.Contains(refusal.Detail, c.detail) {
			t.Errorf("%s: refused %+v, want %d %s naming %q", name, refusal, c.status, c.err, c.detail)
		}
	}
}
