package controller

// Identity values reach every Application of a customer Organization: each
// Application's region files carry openova.identity of its own Organization's
// realm, in every region and on both render paths, or no value and a
// condition that says why; the Applications follow a later change of the
// Organization's realm through the Organization watch. Every test runs the
// real Reconcile and reads the values from the committed region files.

import (
	"context"
	"reflect"
	"sort"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

const identityTestFQDN = "t07.omani.works"

// orgWithRealm is a customer Organization whose status.perOrgRealm is
// perOrgRealm (absent when nil).
func orgWithRealm(name string, perOrgRealm interface{}) *unstructured.Unstructured {
	o := makeOrg(name)
	if perOrgRealm != nil {
		o.Object["status"] = map[string]interface{}{"perOrgRealm": perOrgRealm}
	}
	return o
}

func realmStatus(state, realmName string) map[string]interface{} {
	m := map[string]interface{}{"state": state}
	if realmName != "" {
		m["realmName"] = realmName
	}
	return m
}

func issuerOf(realm string) string { return "https://auth." + identityTestFQDN + "/realms/" + realm }

func orgIdentityValues(realm string) map[string]interface{} {
	return map[string]interface{}{"realm": realm, "issuerURL": issuerOf(realm)}
}

// identityInFile returns openova.identity of the HelmReleases of one region
// file (nil when they carry none). Every HelmRelease of the file must carry
// the same value; a file without a HelmRelease fails the test.
func identityInFile(t *testing.T, fg *fakeGitea, org, region, app string) map[string]interface{} {
	t.Helper()
	var hrs int
	var got map[string]interface{}
	for _, o := range regionFileObjs(t, fg, org, region, app) {
		if o.GetKind() != "HelmRelease" {
			continue
		}
		id, _, _ := unstructured.NestedMap(o.Object, "spec", "values", "openova", "identity")
		if hrs > 0 && !reflect.DeepEqual(id, got) {
			t.Fatalf("%s/%s region %s: two HelmReleases carry different identities %v and %v", org, app, region, got, id)
		}
		got = id
		hrs++
	}
	if hrs == 0 {
		t.Fatalf("%s/%s region %s: no HelmRelease committed", org, app, region)
	}
	return got
}

// identityCondition returns the OrganizationIdentity condition of the
// Application as status/reason/message.
func identityCondition(t *testing.T, r *Reconciler, ns, name string) condValue {
	t.Helper()
	conds, _, _ := unstructured.NestedSlice(readApp(t, r, ns, name).Object, "status", "conditions")
	var out []condValue
	for _, c := range conds {
		cm, _ := c.(map[string]interface{})
		if cm["type"] == ConditionOrgIdentity {
			s, _ := cm["status"].(string)
			rs, _ := cm["reason"].(string)
			m, _ := cm["message"].(string)
			out = append(out, condValue{Status: s, Reason: rs, Message: m})
		}
	}
	if len(out) != 1 {
		t.Fatalf("%s/%s carries %d %s conditions, want 1: %v", ns, name, len(out), ConditionOrgIdentity, conds)
	}
	return out[0]
}

func identityReconciler(t *testing.T, fg *fakeGitea, objs ...*unstructured.Unstructured) *Reconciler {
	t.Helper()
	r := newReconciler(t, fg, objs...)
	r.Cfg.SovereignFQDN = identityTestFQDN
	r.Cfg.PeerObserverURLTemplate = peerObserverStub(t).URL + "/{region}"
	return r
}

func siteApp(org string, params map[string]interface{}) *unstructured.Unstructured {
	return makeApp(org, "site", org+"-prod", "bp-wordpress", "1.2.3", "single-region", []string{testRegionA}, params)
}

// TestOrgIdentity_EveryCase: every source state of every identity value, one
// row each, through Reconcile: the values the region file carries (exactly:
// a key the row does not name fails) and the condition's sentence.
func TestOrgIdentity_EveryCase(t *testing.T) {
	none := "no identity values are passed: "
	internalOrg := func(perOrgRealm interface{}) *unstructured.Unstructured {
		o := orgWithRealm("acme", perOrgRealm)
		o.Object["spec"].(map[string]interface{})["kind"] = "internal"
		return o
	}
	noKind := orgWithRealm("acme", realmStatus("Ready", "acme"))
	delete(noKind.Object["spec"].(map[string]interface{}), "kind")
	sovereign := map[string]interface{}{"realm": "sovereign", "issuerURL": issuerOf("sovereign"), "idpHint": "catalyst-pin", "memberGroup": "acme"}
	cases := []struct {
		name string
		org  *unstructured.Unstructured
		fqdn string
		want map[string]interface{}
		cond condValue
	}{
		{"customer, realm Ready with its own name", orgWithRealm("acme", realmStatus("Ready", "acme")), identityTestFQDN,
			orgIdentityValues("acme"),
			condValue{"True", "OrganizationRealm", "openova.identity names the realm acme of the Organization acme, issuer https://auth.t07.omani.works/realms/acme"}},
		{"customer, no status yet", orgWithRealm("acme", nil), identityTestFQDN, nil,
			condValue{"False", "RealmNotReported", none + "the Organization acme reports no realm yet (status.perOrgRealm.state is empty); the Application follows when it does"}},
		{"customer, perOrgRealm without a state", orgWithRealm("acme", map[string]interface{}{"realmName": "acme"}), identityTestFQDN, nil,
			condValue{"False", "RealmNotReported", none + "the Organization acme reports no realm yet (status.perOrgRealm.state is empty); the Application follows when it does"}},
		{"customer, realms off", orgWithRealm("acme", map[string]interface{}{"state": "Disabled", "lastError": "per-Org Keycloak realm auto-wiring disabled"}), identityTestFQDN, nil,
			condValue{"False", "RealmDisabled", none + "the Organization acme has no realm of its own, because per-Organization realms are off in the organization-controller (status.perOrgRealm.state Disabled)"}},
		{"customer, realm Failed keeping its earlier name", orgWithRealm("acme", map[string]interface{}{"state": "Failed", "realmName": "acme", "lastError": "keycloak: POST realm 500: secret=hunter2"}), identityTestFQDN, nil,
			condValue{"False", "RealmFailed", none + "the realm of the Organization acme failed (status.perOrgRealm.state Failed; its condition PerOrgRealmProvisioned says why)"}},
		{"customer, Ready without a realm name", orgWithRealm("acme", realmStatus("Ready", "")), identityTestFQDN, nil,
			condValue{"False", "RealmMalformed", none + "the Organization acme reports state Ready with a realm name that is not its own (status.perOrgRealm.realmName must be acme)"}},
		{"customer, Ready naming another Organization's realm", orgWithRealm("acme", realmStatus("Ready", "beta")), identityTestFQDN, nil,
			condValue{"False", "RealmMalformed", none + "the Organization acme reports state Ready with a realm name that is not its own (status.perOrgRealm.realmName must be acme)"}},
		{"customer, a state the organization-controller never writes", orgWithRealm("acme", realmStatus("Provisioning", "acme")), identityTestFQDN, nil,
			condValue{"False", "RealmMalformed", none + "the Organization acme reports a status.perOrgRealm.state that is none of Ready, Failed and Disabled"}},
		{"customer, perOrgRealm not an object", orgWithRealm("acme", "acme"), identityTestFQDN, nil,
			condValue{"False", "RealmMalformed", none + "the Organization acme reports a status.perOrgRealm that is not an object of strings"}},
		{"customer, realm name not a string", orgWithRealm("acme", map[string]interface{}{"state": "Ready", "realmName": int64(7)}), identityTestFQDN, nil,
			condValue{"False", "RealmMalformed", none + "the Organization acme reports a status.perOrgRealm that is not an object of strings"}},
		{"customer, realm Ready, controller without SOVEREIGN_FQDN", orgWithRealm("acme", realmStatus("Ready", "acme")), "", nil,
			condValue{"False", "NoSovereignFQDN", none + "the application-controller runs without SOVEREIGN_FQDN, so it cannot name the issuer of any realm"}},
		{"Organization without spec.kind is treated as a customer", noKind, identityTestFQDN,
			orgIdentityValues("acme"),
			condValue{"True", "OrganizationRealm", "openova.identity names the realm acme of the Organization acme, issuer https://auth.t07.omani.works/realms/acme"}},
		{"internal Organization", internalOrg(nil), identityTestFQDN, sovereign,
			condValue{"True", "SovereignRealm", "the Organization acme is the Sovereign's own (spec.kind internal): openova.identity names the Sovereign realm sovereign, issuer https://auth.t07.omani.works/realms/sovereign"}},
		{"internal Organization that also reports a realm of its own", internalOrg(realmStatus("Ready", "acme")), identityTestFQDN, sovereign,
			condValue{"True", "SovereignRealm", "the Organization acme is the Sovereign's own (spec.kind internal): openova.identity names the Sovereign realm sovereign, issuer https://auth.t07.omani.works/realms/sovereign"}},
		{"internal Organization, controller without SOVEREIGN_FQDN", internalOrg(nil), "", nil,
			condValue{"False", "NoSovereignFQDN", none + "the application-controller runs without SOVEREIGN_FQDN, so it cannot name the issuer of any realm"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fg := newFakeGitea()
			fg.orgsExist["acme"] = true
			r := identityReconciler(t, fg, c.org, makeEnv("acme-prod", "acme", "prod"),
				makeBlueprint("bp-wordpress", "1.2.3", nil, []string{"single-region"}), siteApp("acme", nil))
			r.Cfg.SovereignFQDN = c.fqdn
			reconcileFromCluster(t, r, "acme", "site")
			if got := identityInFile(t, fg, "acme", testRegionA, "site"); !reflect.DeepEqual(got, c.want) {
				t.Errorf("openova.identity = %v, want %v", got, c.want)
			}
			if got := identityCondition(t, r, "acme", "site"); got != c.cond {
				t.Errorf("condition = %+v\nwant        %+v", got, c.cond)
			}
		})
	}
}

// TestOrgIdentity_TwoOrganizations: each Application gets its own
// Organization's realm, never another's, also when its parameters name
// another Organization's realm under openova.identity, on both render paths.
func TestOrgIdentity_TwoOrganizations(t *testing.T) {
	foreign := func() map[string]interface{} {
		return map[string]interface{}{"openova": map[string]interface{}{"identity": orgIdentityValues("acme"), "note": "kept"}}
	}
	two := []string{testRegionA, testRegionB}
	// gamma/obs takes the topology fan-out: two regions, a Primary and a
	// Standby target.
	gammaObs := makeAppWithTargets("gamma", "obs", "gamma-ha", "bp-grafana", "1.0.6", "active-hotstandby", two,
		[]map[string]interface{}{
			{"region": testRegionA, "cluster": "mgmt-A", "vcluster": "mgmt", "role": "Primary"},
			{"region": testRegionB, "cluster": "mgmt-B", "vcluster": "mgmt", "role": "Standby", "standbyType": "Hot"},
		})
	gammaObs.Object["spec"].(map[string]interface{})["parameters"] = foreign()
	fg := newFakeGitea()
	for _, o := range []string{"acme", "beta", "gamma"} {
		fg.orgsExist[o] = true
	}
	r := identityReconciler(t, fg,
		orgWithRealm("acme", realmStatus("Ready", "acme")),
		orgWithRealm("beta", realmStatus("Ready", "beta")),
		orgWithRealm("gamma", realmStatus("Disabled", "")),
		makeEnv("acme-prod", "acme", "prod"), makeEnv("beta-prod", "beta", "prod"), makeEnv("gamma-prod", "gamma", "prod"),
		makeMultiRegionEnv("gamma-ha", "gamma", "prod"),
		makeBlueprint("bp-wordpress", "1.2.3", nil, []string{"single-region"}),
		makeBlueprintNoTopology("bp-grafana", "1.0.6", "primary+standby"),
		siteApp("acme", nil), siteApp("beta", foreign()), siteApp("gamma", foreign()), gammaObs)
	for _, o := range []string{"acme", "beta", "gamma"} {
		reconcileFromCluster(t, r, o, "site")
	}
	reconcileFromCluster(t, r, "gamma", "obs")
	if got := identityInFile(t, fg, "acme", testRegionA, "site"); !reflect.DeepEqual(got, orgIdentityValues("acme")) {
		t.Errorf("acme/site: openova.identity = %v, want acme's", got)
	}
	if got := identityInFile(t, fg, "beta", testRegionA, "site"); !reflect.DeepEqual(got, orgIdentityValues("beta")) {
		t.Errorf("beta/site: openova.identity = %v, want beta's", got)
	}
	files := map[string][]string{"site": {testRegionA}, "obs": two}
	for _, a := range []string{"obs", "site"} {
		for _, region := range files[a] {
			if got := identityInFile(t, fg, "gamma", region, a); got != nil {
				t.Errorf("gamma/%s region %s: openova.identity = %v, want none", a, region, got)
			}
			// The rest of the parameters' openova map reaches the chart; only
			// the identity is the controller's.
			for _, obj := range regionFileObjs(t, fg, "gamma", region, a) {
				if note, _, _ := unstructured.NestedString(obj.Object, "spec", "values", "openova", "note"); obj.GetKind() == "HelmRelease" && note != "kept" {
					t.Errorf("gamma/%s region %s: openova.note = %q, want kept", a, region, note)
				}
			}
		}
		if c := identityCondition(t, r, "gamma", a); c.Reason != ReasonIdentityRealmDisabled {
			t.Errorf("gamma/%s: condition %+v, want RealmDisabled", a, c)
		}
	}
}

// TestOrgIdentity_EveryApplicationEveryRegion: every Application of the
// Organization, on both render paths (per region and topology fan-out), in
// every region, carries the same values: the issuer host is one for the
// Sovereign.
func TestOrgIdentity_EveryApplicationEveryRegion(t *testing.T) {
	two := []string{testRegionA, testRegionB}
	fg := newFakeGitea()
	fg.orgsExist["acme"] = true
	r := identityReconciler(t, fg,
		orgWithRealm("acme", realmStatus("Ready", "acme")),
		makeEnv("acme-dev", "acme", "dev"), makeMultiRegionEnv("acme-prod", "acme", "prod"),
		makeBlueprint("bp-wordpress", "1.2.3", nil, []string{"single-region"}),
		makeBlueprint("bp-api", "2.0.0", nil, []string{"active-active"}),
		makeBlueprintNoTopology("bp-grafana", "1.0.6", "primary+standby"),
		makeApp("acme", "site", "acme-dev", "bp-wordpress", "1.2.3", "single-region", []string{testRegionA}, nil),
		makeApp("acme", "api", "acme-dev", "bp-api", "2.0.0", "active-active", two, nil),
		hotStandbyApp("mgmt-A", "mgmt-B"))
	files := map[string][]string{"site": {testRegionA}, "api": two, "obs": two}
	apps := []string{"api", "obs", "site"}
	for _, a := range apps {
		reconcileFromCluster(t, r, "acme", a)
	}
	for _, a := range apps {
		for _, region := range files[a] {
			if got := identityInFile(t, fg, "acme", region, a); !reflect.DeepEqual(got, orgIdentityValues("acme")) {
				t.Errorf("acme/%s region %s: openova.identity = %v, want acme's", a, region, got)
			}
		}
		if c := identityCondition(t, r, "acme", a); c.Reason != ReasonIdentityOrganizationRealm {
			t.Errorf("acme/%s: condition %+v, want OrganizationRealm", a, c)
		}
	}
}

// TestOrgIdentity_FollowsTheOrganization: Applications created before the
// Organization's realm is ready get it when it turns Ready, and lose it when
// it is switched off, each time started by the Organization watch the
// controller registers (its predicate and its mapper), not by a timer. A
// status change of the Organization that is not its realm starts no pass.
func TestOrgIdentity_FollowsTheOrganization(t *testing.T) {
	two := []string{testRegionA, testRegionB}
	org := orgWithRealm("acme", nil)
	org.SetGeneration(1)
	objs := []*unstructured.Unstructured{
		org, makeEnv("acme-dev", "acme", "dev"), makeMultiRegionEnv("acme-prod", "acme", "prod"),
		makeBlueprint("bp-wordpress", "1.2.3", nil, []string{"single-region"}),
		makeBlueprintNoTopology("bp-grafana", "1.0.6", "primary+standby"),
		makeApp("acme", "site", "acme-dev", "bp-wordpress", "1.2.3", "single-region", []string{testRegionA}, nil),
		hotStandbyApp("mgmt-A", "mgmt-B"),
	}
	fg := newFakeGitea()
	fg.orgsExist["acme"] = true
	r := identityReconciler(t, fg, objs...)
	cached := make([]client.Object, 0, len(objs))
	for _, o := range objs {
		cached = append(cached, o.DeepCopy())
	}
	b := fake.NewClientBuilder().WithScheme(newScheme()).WithObjects(cached...)
	for _, ix := range fieldIndexes() {
		b = b.WithIndex(newObject(ix.kind), ix.field, ix.extract)
	}
	var orgWatch watched
	for _, w := range (mappers{c: b.Build(), log: r.Log}).watches() {
		if w.kind == organizationGVK {
			orgWatch = w
		}
	}
	files := map[string][]string{"site": {testRegionA}, "obs": two}
	check := func(step string, want map[string]interface{}, reason string) {
		t.Helper()
		for _, a := range []string{"obs", "site"} {
			for _, region := range files[a] {
				if got := identityInFile(t, fg, "acme", region, a); !reflect.DeepEqual(got, want) {
					t.Errorf("%s: acme/%s region %s: openova.identity = %v, want %v", step, a, region, got, want)
				}
			}
			if c := identityCondition(t, r, "acme", a); c.Reason != reason {
				t.Errorf("%s: acme/%s condition %+v, want %s", step, a, c, reason)
			}
		}
	}
	// change writes the Organization's new state and returns the passes the
	// watch starts for it, after running them.
	cur := org
	change := func(step string, edit func(o *unstructured.Unstructured)) []string {
		t.Helper()
		next := cur.DeepCopy()
		edit(next)
		updated, err := r.Dynamic.Resource(OrganizationGVR).Update(context.Background(), next, metav1.UpdateOptions{})
		if err != nil {
			t.Fatalf("%s: update the Organization: %v", step, err)
		}
		old := cur
		cur = updated
		if !orgWatch.pred.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: updated}) {
			return nil
		}
		var keys []string
		for _, req := range orgWatch.mapFn(context.Background(), updated) {
			keys = append(keys, req.Namespace+"/"+req.Name)
			reconcileFromCluster(t, r, req.Namespace, req.Name)
		}
		sort.Strings(keys)
		return keys
	}
	wantKeys := []string{"acme/obs", "acme/site"}

	for _, a := range []string{"obs", "site"} {
		reconcileFromCluster(t, r, "acme", a)
	}
	check("created before the realm", nil, ReasonIdentityRealmNotReported)

	if keys := change("an unrelated status change", func(o *unstructured.Unstructured) {
		o.Object["status"] = map[string]interface{}{"vcluster": map[string]interface{}{"phase": "Ready"}}
	}); keys != nil {
		t.Fatalf("an Organization status change that is not its realm started passes %v", keys)
	}
	if keys := change("a realm the pass cannot read", func(o *unstructured.Unstructured) {
		_ = unstructured.SetNestedField(o.Object, "acme", "status", "perOrgRealm")
	}); !reflect.DeepEqual(keys, wantKeys) {
		t.Fatalf("an unreadable realm started passes %v, want %v", keys, wantKeys)
	}
	check("realm unreadable", nil, ReasonIdentityRealmMalformed)

	if keys := change("realm turns Ready", func(o *unstructured.Unstructured) {
		_ = unstructured.SetNestedField(o.Object, realmStatus("Ready", "acme"), "status", "perOrgRealm")
	}); !reflect.DeepEqual(keys, wantKeys) {
		t.Fatalf("the realm turning Ready started passes %v, want %v", keys, wantKeys)
	}
	check("realm Ready", orgIdentityValues("acme"), ReasonIdentityOrganizationRealm)

	// The organization-controller could not look at the realm: it stays Ready with
	// the error beside it, no pass starts, and a pass for another reason keeps the
	// values of the delivered Applications.
	if keys := change("a look at the Ready realm fails", func(o *unstructured.Unstructured) {
		realm := realmStatus("Ready", "acme")
		realm["lastError"] = "HTTP 503"
		_ = unstructured.SetNestedField(o.Object, realm, "status", "perOrgRealm")
	}); keys != nil {
		t.Fatalf("an error beside a Ready realm started passes %v", keys)
	}
	for _, a := range []string{"obs", "site"} {
		reconcileFromCluster(t, r, "acme", a)
	}
	check("realm Ready with an error", orgIdentityValues("acme"), ReasonIdentityOrganizationRealm)

	if keys := change("realm fails, keeping its name", func(o *unstructured.Unstructured) {
		_ = unstructured.SetNestedField(o.Object, realmStatus("Failed", "acme"), "status", "perOrgRealm")
	}); !reflect.DeepEqual(keys, wantKeys) {
		t.Fatalf("the realm failing started passes %v, want %v", keys, wantKeys)
	}
	check("realm Failed", nil, ReasonIdentityRealmFailed)

	if keys := change("realms switched off", func(o *unstructured.Unstructured) {
		_ = unstructured.SetNestedField(o.Object, realmStatus("Disabled", ""), "status", "perOrgRealm")
	}); !reflect.DeepEqual(keys, wantKeys) {
		t.Fatalf("the realm switched off started passes %v, want %v", keys, wantKeys)
	}
	check("realm Disabled", nil, ReasonIdentityRealmDisabled)

	if keys := change("realm name changes under the same state", func(o *unstructured.Unstructured) {
		_ = unstructured.SetNestedField(o.Object, realmStatus("Disabled", "acme"), "status", "perOrgRealm")
	}); !reflect.DeepEqual(keys, wantKeys) {
		t.Fatalf("a new realm name started passes %v, want %v", keys, wantKeys)
	}
	if keys := change("spec change", func(o *unstructured.Unstructured) {
		o.SetGeneration(2)
		o.Object["spec"].(map[string]interface{})["displayName"] = "Acme"
	}); !reflect.DeepEqual(keys, wantKeys) {
		t.Fatalf("a spec change started passes %v, want %v", keys, wantKeys)
	}
}
