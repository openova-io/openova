package providergroup

import (
	"encoding/json"
	"os"
	"testing"
)

// TestMergeStates_RegionSeparationIsOfTheJoinedRegions runs the table of the
// merge of the groups' outputs (provisioner, region_separation_test.go)
// through the merge of the groups' states, whose network_registry is the
// document every region's cluster gets.
func TestMergeStates_RegionSeparationIsOfTheJoinedRegions(t *testing.T) {
	raw, err := os.ReadFile("../provisioner/testdata/region-separation.json")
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
			var states [][]byte
			n := 0
			for _, group := range tc.Groups {
				regions := []map[string]string{}
				for _, r := range group.Regions {
					n++
					regions = append(regions, map[string]string{"cloudRegion": r[0], "az": r[1]})
				}
				doc, err := json.Marshal(map[string]any{"mtu": 1500, "regionSeparation": group.Says, "regions": regions})
				if err != nil {
					t.Fatal(err)
				}
				state, err := json.Marshal(map[string]any{"version": 4, "outputs": map[string]any{
					"network_registry": map[string]any{"value": string(doc), "type": "string"},
				}})
				if err != nil {
					t.Fatal(err)
				}
				states = append(states, state)
			}
			merged, err := MergeStates(states)
			if err != nil {
				t.Fatalf("merge: %v", err)
			}
			var st struct {
				Outputs map[string]struct{ Value string }
			}
			if err := json.Unmarshal(merged, &st); err != nil {
				t.Fatalf("merged state: %v", err)
			}
			var doc struct {
				RegionSeparation string
				Regions          []any
			}
			if err := json.Unmarshal([]byte(st.Outputs["network_registry"].Value), &doc); err != nil {
				t.Fatalf("merged registry: %v", err)
			}
			if doc.RegionSeparation != tc.Want || len(doc.Regions) != n {
				t.Errorf("merged registry = %q with %d regions, want %q with %d", doc.RegionSeparation, len(doc.Regions), tc.Want, n)
			}
		})
	}
}
