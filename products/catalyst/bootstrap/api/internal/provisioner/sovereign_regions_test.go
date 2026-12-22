package provisioner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// TestSovereignRegionLabels_AreThoseThePacksCheck builds, with the engine's
// own functions, the regions_total_json of the pair of the dry walk of the
// create of 22 December (region 0 the Huawei region region-a, region 1 the AWS
// region region-b) from the contract fixture's region, and holds it against
// infra/providers/_shared/testdata/regions-total.json. The pair_group runs of
// both packs plan with that file, and each pack refuses a list whose entry at
// the position of one of its regions does not carry the label it derives
// (hw-<code>-rtz-prod, aws-<code>-rtz-prod): so a label the engine writes and
// a pack does not accept fails here or there, never at the create.
func TestSovereignRegionLabels_AreThoseThePacksCheck(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(ProvidersDir, "_contract", "fixtures", "single-region.tfvars.json"))
	if err != nil {
		t.Fatalf("read the contract fixture: %v", err)
	}
	var fixture struct {
		Regions []map[string]any `json:"regions"`
	}
	if err := json.Unmarshal(raw, &fixture); err != nil || len(fixture.Regions) != 1 {
		t.Fatalf("the contract fixture has no one region: %v", err)
	}
	huawei := fixture.Regions[0]
	aws := map[string]any{}
	for k, v := range huawei {
		aws[k] = v
	}
	// The AWS pack's pair_group runs build the fixture's region as region-b
	// with no control-plane size.
	aws["code"], aws["control_plane_size"] = "region-b", ""

	var list []totalRegion
	for _, r := range []struct {
		provider string
		entry    map[string]any
	}{{"huawei", huawei}, {"aws", aws}} {
		tr, err := totalRegionOf(r.provider, r.entry)
		if err != nil {
			t.Fatalf("%s: %v", r.provider, err)
		}
		list = append(list, tr)
	}
	got, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(filepath.Join(ProvidersDir, "_shared", "testdata", "regions-total.json"))
	if err != nil {
		t.Fatalf("read the shared list: %v", err)
	}
	checkSovereignRegions(t, "the pair of the dry walk", string(got), string(want))
}

// TestRegionLabel_OfEachPack holds the label of each provider module: the
// Huawei, AWS and local modules label a region by its code, the Hetzner module
// by its cloud region without digits; a provider with no module label is
// refused, never given a made-up label.
func TestRegionLabel_OfEachPack(t *testing.T) {
	for _, c := range []struct {
		provider, code, cloudRegion, want string
	}{
		{"huawei", "me-east-215-a", "me-east-215", "hw-me-east-215-a-rtz-prod"},
		{"aws", "eu-west-1a", "eu-west-1", "aws-eu-west-1a-rtz-prod"},
		{"local", "region-a", "cloud-region-1", "local-region-a-rtz-prod"},
		{"hetzner", "fsn1", "fsn1", "hz-fsn-rtz-prod"},
	} {
		got, err := regionLabel(c.provider, c.code, c.cloudRegion)
		if err != nil || got != c.want {
			t.Errorf("regionLabel(%q, %q, %q) = %q, %v; want %q", c.provider, c.code, c.cloudRegion, got, err, c.want)
		}
	}
	if got, err := regionLabel("plain", "region-a", "cloud-region-1"); err == nil {
		t.Errorf("regionLabel of a provider with no module label = %q, want a refusal", got)
	}
	if got, err := regionLabel("huawei", "", "cloud-region-1"); err == nil {
		t.Errorf("regionLabel of a region with no code = %q, want a refusal", got)
	}
}
