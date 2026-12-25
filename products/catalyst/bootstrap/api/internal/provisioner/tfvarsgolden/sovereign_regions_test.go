package tfvarsgolden

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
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
	raw, err := os.ReadFile(filepath.Join(provisioner.ProvidersDir, "_contract", "fixtures", "single-region.tfvars.json"))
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

	var list []provisioner.TotalRegion
	for _, r := range []struct {
		provider string
		entry    map[string]any
	}{{"huawei", huawei}, {"aws", aws}} {
		tr, err := provisioner.TotalRegionOf(r.provider, r.entry)
		if err != nil {
			t.Fatalf("%s: %v", r.provider, err)
		}
		list = append(list, tr)
	}
	got, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(filepath.Join(provisioner.ProvidersDir, "_shared", "testdata", "regions-total.json"))
	if err != nil {
		t.Fatalf("read the shared list: %v", err)
	}
	var gotList, wantList any
	if err := json.Unmarshal(got, &gotList); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(want, &wantList); err != nil {
		t.Fatalf("the shared list is not JSON: %v", err)
	}
	if !reflect.DeepEqual(gotList, wantList) {
		t.Errorf("the pair of the dry walk: regions_total_json =\n%s\nwant\n%s", got, want)
	}
}

// TestRegionLabel_OfEachPack holds the label of each provider module: the
// Huawei, AWS and local modules label a region by its code, digits kept (the
// Huawei and AWS codes here carry some, as real ones do), the Hetzner module
// by its cloud region without digits; a provider with no module label is
// refused, never given a made-up label.
func TestRegionLabel_OfEachPack(t *testing.T) {
	for _, c := range []struct {
		provider, code, cloudRegion, want string
	}{
		{"huawei", "region-1a", "cloud-region-1", "hw-region-1a-rtz-prod"},
		{"aws", "eu-west-1a", "eu-west-1", "aws-eu-west-1a-rtz-prod"},
		{"local", "region-a", "cloud-region-1", "local-region-a-rtz-prod"},
		{"hetzner", "fsn1", "fsn1", "hz-fsn-rtz-prod"},
	} {
		got, err := provisioner.TotalRegionOf(c.provider, map[string]any{"code": c.code, "cloud_region": c.cloudRegion})
		if err != nil || got.CloudRegion != c.want {
			t.Errorf("the label of %q, code %q, cloud region %q = %q, %v; want %q", c.provider, c.code, c.cloudRegion, got.CloudRegion, err, c.want)
		}
	}
	if got, err := provisioner.TotalRegionOf("no-such-pack", map[string]any{"code": "region-a", "cloud_region": "cloud-region-1"}); err == nil {
		t.Errorf("the label of a provider with no module = %q, want a refusal", got.CloudRegion)
	}
	if got, err := provisioner.TotalRegionOf("huawei", map[string]any{"code": "", "cloud_region": "cloud-region-1"}); err == nil {
		t.Errorf("the label of a region with no code = %q, want a refusal", got.CloudRegion)
	}
}
