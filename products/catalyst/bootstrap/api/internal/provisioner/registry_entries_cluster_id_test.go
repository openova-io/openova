package provisioner

import (
	"encoding/json"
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
