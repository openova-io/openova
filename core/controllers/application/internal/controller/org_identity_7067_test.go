package controller

import "testing"

// The Sovereign's own Organization signs in with the Sovereign realm; a
// customer Organization that reports no realm gets no identity values, and
// without a Sovereign FQDN no Organization gets any.
func TestResolveOrgIdentity_7067(t *testing.T) {
	r := &Reconciler{}
	r.Cfg.SovereignFQDN = "hw307.omani.works"

	internal := makeOrg("hw307-omani-works")
	internal.Object["spec"].(map[string]interface{})["kind"] = "internal"
	id, cond := r.resolveOrgIdentity(internal)
	if id == nil || id.Realm != "sovereign" || id.IssuerURL != "https://auth.hw307.omani.works/realms/sovereign" || id.IDPHint != "catalyst-pin" || cond.Status != "True" {
		t.Fatalf("internal Org identity = %+v %+v, want realm sovereign at auth.hw307.omani.works", id, cond)
	}
	if got, cond := r.resolveOrgIdentity(makeOrg("acme")); got != nil || cond.Reason != ReasonIdentityRealmNotReported {
		t.Fatalf("customer Org without a realm: identity = %+v %+v, want none, RealmNotReported", got, cond)
	}
	r.Cfg.SovereignFQDN = ""
	if got, cond := r.resolveOrgIdentity(internal); got != nil || cond.Reason != ReasonIdentityNoSovereignFQDN {
		t.Fatalf("identity without a Sovereign FQDN = %+v %+v, want none, NoSovereignFQDN", got, cond)
	}
}
