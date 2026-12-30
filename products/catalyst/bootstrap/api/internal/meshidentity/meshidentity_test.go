package meshidentity

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// The names and ids the two packs of a Huawei + AWS pair publish, each
// applied as a group of one region: the Huawei group names itself
// `<stem>-<code with its digits removed>`, id 233; the AWS group names itself
// `<first label>-<code>`, id 233 + its index. The parent's own derivation
// would give `pairsov-mesh` and `pairsov-eu-central` instead.
const (
	pairFQDN          = "pairsov.example.test"
	pairHuaweiCode    = "site-a1"
	pairHuaweiCluster = "pairsov-site-a"
	pairHuaweiID      = 233
	pairAWSCode       = "eu-central-1"
	pairAWSCluster    = "pairsov-eu-central-1"
	pairAWSID         = 234
)

func pairEntries() []provisioner.RegistryEntry {
	return []provisioner.RegistryEntry{
		{Code: pairHuaweiCode, ClusterName: pairHuaweiCluster, ClusterID: pairHuaweiID},
		{Code: pairAWSCode, ClusterName: pairAWSCluster, ClusterID: pairAWSID},
	}
}

func pairRegions() []provisioner.RegionSpec {
	return []provisioner.RegionSpec{
		{Provider: "huawei", CloudRegion: pairHuaweiCode, Role: "primary"},
		{Provider: "aws", CloudRegion: pairAWSCode, Role: "secondary"},
	}
}

// request is the deployment request as the engine leaves it: no mesh name,
// meshID as the mesh id (0: not pinned).
func request(regions []provisioner.RegionSpec, meshID int) provisioner.Request {
	return provisioner.Request{
		SovereignFQDN: pairFQDN,
		Provider:      regions[0].Provider,
		ClusterMeshID: meshID,
		Regions:       regions,
	}
}

// published is what the record hands the cross-region step: the entries of
// the merged network registry it recorded, nil for one provider.
func published(t *testing.T, req provisioner.Request, entries []provisioner.RegistryEntry) []provisioner.RegistryEntry {
	t.Helper()
	b, err := json.Marshal(map[string]any{"regions": entries, "mtu": 1400})
	if err != nil {
		t.Fatal(err)
	}
	res := &provisioner.Result{SovereignFQDN: req.SovereignFQDN, NetworkRegistry: string(b)}
	return res.RegistryEntries(req)
}

type identity struct {
	name string
	id   int
	err  error
}

// ofRegions is OfRegion of every region of req, in order.
func ofRegions(req provisioner.Request, pub []provisioner.RegistryEntry) []identity {
	out := make([]identity, 0, len(req.Regions))
	for idx, rs := range req.Regions {
		name, id, err := OfRegion(req, pub, rs, idx)
		out = append(out, identity{name, id, err})
	}
	return out
}

// TestOfRegion_PairTakesEachClusterFromItsPublishedEntry — a Huawei + AWS
// pair: each region carries the cluster name and id the pack of its provider
// group published, not a name or id the parent derives. The request pins no
// mesh id, so a derived id would differ from the published one; an entry that
// publishes no id keeps the derived one.
func TestOfRegion_PairTakesEachClusterFromItsPublishedEntry(t *testing.T) {
	req := request(pairRegions(), 0)
	derived := provisioner.DeriveClusterMeshID(req)
	if derived == pairHuaweiID || derived+1 == pairAWSID {
		t.Fatalf("the derived mesh id %d equals a published id: the fixture cannot tell them apart", derived)
	}
	pub := published(t, req, pairEntries())
	if len(pub) != 2 {
		t.Fatalf("the record publishes %d entries, want 2 (a deployment of two providers)", len(pub))
	}
	want := []identity{{name: pairHuaweiCluster, id: pairHuaweiID}, {name: pairAWSCluster, id: pairAWSID}}
	for i, got := range ofRegions(req, pub) {
		if got.err != nil {
			t.Fatalf("region %d (%s): %v", i, req.Regions[i].CloudRegion, got.err)
		}
		if got.name != want[i].name || got.id != want[i].id {
			t.Errorf("region %d (%s) = cluster %q id %d, want the published %q id %d",
				i, req.Regions[i].CloudRegion, got.name, got.id, want[i].name, want[i].id)
		}
	}

	t.Run("entry without an id", func(t *testing.T) {
		entries := pairEntries()
		entries[1].ClusterID = 0
		got := ofRegions(req, published(t, req, entries))
		if got[1].err != nil || got[1].name != pairAWSCluster || got[1].id != derived+1 {
			t.Errorf("region 1 = cluster %q id %d err %v, want the published %q and the derived id %d",
				got[1].name, got[1].id, got[1].err, pairAWSCluster, derived+1)
		}
	})
}

// TestOfRegion_PairRegionWithoutAPublishedNameFails — the parent never derives
// a name for a region of a pair: a region whose code the registry does not
// publish, or whose entry carries no clusterName, gets no name and an error.
func TestOfRegion_PairRegionWithoutAPublishedNameFails(t *testing.T) {
	req := request(pairRegions(), pairHuaweiID)
	t.Run("no entry for the region", func(t *testing.T) {
		got := ofRegions(req, published(t, req, pairEntries()[:1]))
		if got[0].err != nil || got[0].name != pairHuaweiCluster {
			t.Errorf("region 0 = cluster %q err %v, want the published %q", got[0].name, got[0].err, pairHuaweiCluster)
		}
		if got[1].err == nil || !strings.Contains(got[1].err.Error(), "publishes no entry") || got[1].name != "" {
			t.Errorf("region 1 = cluster %q err %v, want no name and the missing-entry error", got[1].name, got[1].err)
		}
	})
	t.Run("entry without a cluster name", func(t *testing.T) {
		entries := pairEntries()
		entries[1].ClusterName = ""
		got := ofRegions(req, published(t, req, entries))
		if got[1].err == nil || !strings.Contains(got[1].err.Error(), "carries no clusterName") || got[1].name != "" {
			t.Errorf("region 1 = cluster %q err %v, want no name and the empty-name error", got[1].name, got[1].err)
		}
	})
}

// TestOfRegion_SameCloudRegionsKeepTheDerivedNames — N regions of one cloud
// are one pack: the record hands over no entries even with a registry
// recorded, and the regions keep the names and ids the parent derives exactly
// as the single pack does (`<stem>-mesh` for the primary, `<stem>-<region
// without digits>` for a follower, the pinned id and id+1).
func TestOfRegion_SameCloudRegionsKeepTheDerivedNames(t *testing.T) {
	regions := []provisioner.RegionSpec{
		{Provider: "huawei", CloudRegion: "site-a1", Role: "primary"},
		{Provider: "huawei", CloudRegion: "site-b1", Role: "secondary"},
	}
	req := request(regions, pairHuaweiID)
	entries := pairEntries()
	entries[1].Code, entries[1].ClusterName = "site-b1", "pairsov-site-b"
	pub := published(t, req, entries)
	if pub != nil {
		t.Fatalf("one provider hands over %d entries, want none", len(pub))
	}
	want := []identity{{name: "pairsov-mesh", id: pairHuaweiID}, {name: "pairsov-site-b", id: pairHuaweiID + 1}}
	got := ofRegions(req, pub)
	for i := range got {
		if got[i].err != nil {
			t.Fatalf("region %d: %v", i, got[i].err)
		}
		if got[i].name != want[i].name || got[i].id != want[i].id {
			t.Errorf("region %d = cluster %q id %d, want the derived %q id %d", i, got[i].name, got[i].id, want[i].name, want[i].id)
		}
	}
	if d := provisioner.DeriveSecondaryClusterMeshName(req, regions[1]); d != got[1].name {
		t.Errorf("follower %q is not the single pack's derived name %q", got[1].name, d)
	}
}
