package provisioner

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"
)

// TestMergeGroupOutputs_RegionSeparationIsOfTheJoinedRegions runs every
// combination of testdata/region-separation.json through the merge of the
// groups' outputs. A module sees only its own regions ("says"); the merged
// document states the separation of all of them ("want"). The merge of the
// groups' states runs the same table (providergroup, merge_test.go).
func TestMergeGroupOutputs_RegionSeparationIsOfTheJoinedRegions(t *testing.T) {
	raw, err := os.ReadFile("testdata/region-separation.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name   string
		Groups []struct {
			Says    string
			Regions [][2]string
		}
		Want string
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) == 0 {
		t.Fatal("the table is empty")
	}
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			var subs []Request
			var outs []*tofuOutputs
			n := 0
			for g, group := range tc.Groups {
				sub, entries := Request{Provider: fmt.Sprintf("cloud-%d", g)}, []any{}
				for _, r := range group.Regions {
					n++
					code := fmt.Sprintf("region-%d", n)
					entry := registryEntry(code, n, fmt.Sprintf("10.%d.0.0/16", n), fmt.Sprintf("10.%d.0.0/16", 128+n), fmt.Sprintf("10.%d.0.0/16", 64+n), true)
					entry["cloudRegion"], entry["az"] = r[0], r[1]
					entries = append(entries, entry)
					sub.Regions = append(sub.Regions, RegionSpec{Code: code, CloudRegion: r[0]})
				}
				doc, err := json.Marshal(map[string]any{"podSupernet": "10.128.0.0/9", "mtu": 1500, "regionSeparation": group.Says, "regions": entries})
				if err != nil {
					t.Fatal(err)
				}
				subs, outs = append(subs, sub), append(outs, &tofuOutputs{NetworkRegistry: string(doc)})
			}
			merged, err := mergeGroupOutputs(subs, outs)
			if err != nil {
				t.Fatalf("merge: %v", err)
			}
			doc, err := decodeRegistry(merged.NetworkRegistry)
			if err != nil {
				t.Fatalf("merged registry: %v", err)
			}
			if got := doc["regionSeparation"]; got != tc.Want {
				t.Errorf("merged regionSeparation = %v, want %q", got, tc.Want)
			}
			if regions, err := registryRegions(doc); err != nil || len(regions) != n {
				t.Errorf("merged regions = %d, %v; want %d", len(regions), err, n)
			}
		})
	}
}
