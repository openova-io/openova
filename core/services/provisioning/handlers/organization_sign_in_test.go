package handlers

import "testing"

func TestSignInOf(t *testing.T) {
	for name, c := range map[string]struct{ body, want string }{
		"own realm ready":           {`{"status":{"perOrgRealm":{"state":"Ready","realmName":"acme"}}}`, signInReady},
		"another realm's name":      {`{"status":{"perOrgRealm":{"state":"Ready","realmName":"other"}}}`, signInFailed},
		"failed":                    {`{"status":{"perOrgRealm":{"state":"Failed","realmName":"acme"}}}`, signInFailed},
		"switched off":              {`{"status":{"perOrgRealm":{"state":"Disabled"}}}`, signInOff},
		"nothing reported yet":      {`{"spec":{"kind":"smb"}}`, signInPending},
		"internal uses the central": {`{"spec":{"kind":"internal"},"status":{"perOrgRealm":{"state":"Failed"}}}`, signInReady},
		"not an object":             {`[]`, signInUnknown},
	} {
		if got := signInOf([]byte(c.body), "acme"); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

// The Application of a product runs natively in the Organization's namespace.
// Its pod carries no vCluster name, so it was never counted and the console
// said of a running application that no workload was found.
func TestPodStatusesCountsTheNativeWorkload(t *testing.T) {
	body := []byte(`{"items":[
	 {"metadata":{"name":"wordpress-tenant-c1-6f7-abc","labels":{"app.kubernetes.io/name":"bp-wordpress-tenant","app.kubernetes.io/instance":"wordpress-tenant-c1"}},
	  "status":{"phase":"Running","conditions":[{"type":"Ready","status":"True"}]}},
	 {"metadata":{"name":"wordpress-tenant-c1-db-1","labels":{"app.kubernetes.io/name":"bp-wordpress-tenant","app.kubernetes.io/instance":"wordpress-tenant-c1","cnpg.io/cluster":"db"}},
	  "status":{"phase":"Pending"}},
	 {"metadata":{"name":"postgres-79dc6fc6d-4n9r5-x-acme-x-vcluster","labels":{"vcluster.loft.sh/managed-by":"vcluster"}},
	  "status":{"phase":"Pending"}}
	]}`)
	rows, err := podStatuses(body, map[string]bool{"wordpress": true, "postgres": true, "agenity": true})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]BackingServiceStatus{}
	for _, r := range rows {
		got[r.Slug] = r
	}
	if w := got["wordpress"]; w.PodStatus != "Running" || w.ReadyReplicas != 1 || w.TotalReplicas != 1 {
		t.Errorf("wordpress: %+v, want its one ready workload pod", w)
	}
	if p := got["postgres"]; p.PodStatus != "Pending" || p.TotalReplicas != 1 {
		t.Errorf("postgres: %+v, want the synced pod", p)
	}
	if a := got["agenity"]; a.PodStatus != "not_found" {
		t.Errorf("agenity: %+v, want not_found", a)
	}
}
