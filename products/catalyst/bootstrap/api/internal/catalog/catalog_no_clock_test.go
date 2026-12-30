package catalog

import (
	"encoding/json"
	"regexp"
	"testing"
)

// clockValue matches the start of an ISO-8601 date-time (2026-12-07T13:37).
var clockValue = regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d`)

// TestEmbeddedCatalogCarriesNoClock fails when the committed catalogue holds
// the time of a run again. A time line changes on every regeneration, so every
// open pull request that regenerates the file conflicts with every release
// bump that regenerated it on main; the file must be a function of the
// Blueprint files alone.
func TestEmbeddedCatalogCarriesNoClock(t *testing.T) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(blueprintsJSON, &top); err != nil {
		t.Fatalf("decode blueprints.json: %v", err)
	}
	if _, ok := top["generatedAt"]; ok {
		t.Error("blueprints.json carries generatedAt: the generator wrote the time of the run")
	}
	for key, raw := range top {
		var s string
		if json.Unmarshal(raw, &s) == nil && clockValue.MatchString(s) {
			t.Errorf("blueprints.json key %q holds a clock value %q", key, s)
		}
	}
}
