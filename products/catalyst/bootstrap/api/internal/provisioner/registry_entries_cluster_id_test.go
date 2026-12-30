package provisioner

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestRegistryEntries_CarryThePublishedClusterNameAndID — the hand-over to
// the parent carries each region's clusterName AND clusterID exactly as its
// pack published them, for a Huawei + AWS pair (each group applied as one
// region: Huawei names itself pairsov-site-a with id 233, AWS
// pairsov-eu-central-1 with id 234). The parent reads the id from here; a
// hand-over without it leaves the parent to derive one.
func TestRegistryEntries_CarryThePublishedClusterNameAndID(t *testing.T) {
	req := Request{
		SovereignFQDN: "pairsov.example.test",
		Provider:      "huawei",
		ClusterMeshID: 233,
		Regions: []RegionSpec{
			{Provider: "huawei", CloudRegion: "site-a1"},
			{Provider: "aws", CloudRegion: "eu-central-1"},
		},
	}
	r := &Result{NetworkRegistry: `{"regions":[` +
		`{"code":"site-a1","clusterName":"pairsov-site-a","clusterID":233,"nodeCIDR":"10.0.0.0/16","podCIDR":"10.100.0.0/16","meshEndpoint":{"port":2379,"ips":["10.0.0.10/32"]}},` +
		`{"code":"eu-central-1","clusterName":"pairsov-eu-central-1","clusterID":234,"nodeCIDR":"10.1.0.0/16","podCIDR":"10.101.0.0/16","meshEndpoint":{"port":2379,"ips":["10.1.0.10/32"]}}` +
		`],"mtu":1400}`}
	b, err := json.Marshal(r.RegistryEntries(req))
	if err != nil {
		t.Fatal(err)
	}
	var got []map[string]any
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	want := []struct {
		name string
		id   float64
	}{{"pairsov-site-a", 233}, {"pairsov-eu-central-1", 234}}
	if len(got) != len(want) {
		t.Fatalf("entries = %s, want %d", b, len(want))
	}
	for i, w := range want {
		if got[i]["clusterName"] != w.name || got[i]["clusterID"] != w.id {
			t.Errorf("entry %d hands over clusterName=%v clusterID=%v, want %q and %v (%s)", i, got[i]["clusterName"], got[i]["clusterID"], w.name, w.id, b)
		}
	}
}

// TestSiteTunnelGap: the reason names what is missing, and a deployment that
// needs no site tunnel, or has it on both sides, gets none.
func TestSiteTunnelGap(t *testing.T) {
	pair := Request{Provider: "huawei", Regions: []RegionSpec{
		{Provider: "huawei", CloudRegion: "site-a1"},
		{Provider: "aws", CloudRegion: "eu-central-1"},
	}}
	one := Request{Provider: "huawei", Regions: []RegionSpec{
		{Provider: "huawei", CloudRegion: "site-a1"},
		{Provider: "huawei", CloudRegion: "site-b1"},
	}}
	const tunnel = `,"siteTunnel":{"endpoint":"192.0.2.10","port":51820,"gatewayAddress":"10.0.0.10","tunnelAddress":"10.0.255.1/32"}`
	registry := func(a, b string) *Result {
		return &Result{NetworkRegistry: `{"regions":[{"code":"site-a1"` + a + `},{"code":"eu-central-1"` + b + `}]}`}
	}
	for _, tc := range []struct {
		name string
		req  Request
		r    *Result
		want string
	}{
		{"one provider group", one, &Result{}, ""},
		{"no result", pair, nil, "no network registry"},
		{"empty registry", pair, &Result{}, "no network registry"},
		{"unreadable registry", pair, &Result{NetworkRegistry: "{"}, "cannot be read"},
		{"one side without a tunnel", pair, registry(tunnel, ""), "provider group aws publishes no site tunnel"},
		{"both sides", pair, registry(tunnel, tunnel), ""},
	} {
		got := tc.r.SiteTunnelGap(tc.req)
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}
