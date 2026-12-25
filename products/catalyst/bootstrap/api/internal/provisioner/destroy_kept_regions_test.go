package provisioner

import (
	"errors"
	"testing"
)

// A file the adapter keeps from the create names the regions by their codes and
// holds the cloud region the operator had set at that time. A setting that
// changed since must not stop the wipe; another region must.
func TestCheckRegions_KeptFileOfAnEarlierSetting(t *testing.T) {
	file := func(codes ...string) map[string]any {
		var regions []any
		for _, code := range codes {
			regions = append(regions, map[string]any{"code": code, "cloud_region": "region-old"})
		}
		return map[string]any{"regions": regions}
	}
	record := func(regions ...string) []RegionSpec {
		var out []RegionSpec
		for _, region := range regions {
			out = append(out, RegionSpec{CloudRegion: region})
		}
		return out
	}
	two := record("region-1-a", "region-1-b")
	three := record("region-1-a", "region-1-b", "region-1-c")
	// The record may hold the code beside the cloud region of the setting.
	coded := []RegionSpec{{Code: "region-1-a", CloudRegion: "region-new"}, {Code: "region-1-b", CloudRegion: "region-new"}}
	noCloudRegion := map[string]any{"regions": []any{map[string]any{"code": "region-1-a"}, map[string]any{"code": "region-1-b"}}}

	for _, tc := range []struct {
		name     string
		vars     map[string]any
		recorded []RegionSpec
		keeps    bool
		refuse   bool
	}{
		{"the same regions", file("region-1-a", "region-1-b"), two, true, false},
		{"the same regions in another case", file("Region-1-A", " region-1-b "), two, true, false},
		{"the record's own codes", file("region-1-a", "region-1-b"), coded, true, false},
		{"the same three regions", file("region-1-a", "region-1-b", "region-1-c"), three, true, false},
		{"another second region", file("region-1-a", "region-1-c"), two, true, true},
		{"another region than the record's own code", file("region-1-a", "region-1-c"), coded, true, true},
		{"another third region", file("region-1-a", "region-1-b", "region-1-d"), three, true, true},
		{"the other way round", file("region-1-b", "region-1-a"), two, true, true},
		{"one region less", file("region-1-a"), two, true, true},
		{"two regions of three", file("region-1-a", "region-1-b"), three, true, true},
		{"one region more", file("region-1-a", "region-1-b", "region-1-c"), two, true, true},
		{"no code", file("", ""), two, true, true},
		{"no code in the second entry", file("region-1-a", ""), two, true, true},
		{"no code in the file and no name in the record", file("region-1-a", ""), record("region-1-a", ""), true, true},
		{"a code without a cloud region", noCloudRegion, two, true, true},
		{"an adapter that does not keep its file", file("region-1-a", "region-1-b"), two, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkRegions(tc.vars, Request{}, tc.recorded, tc.keeps, "workdir")
			if errors.Is(err, ErrDestroyRefused) != tc.refuse || (err != nil) != tc.refuse {
				t.Fatalf("checkRegions = %v, want refused = %t", err, tc.refuse)
			}
		})
	}
}
