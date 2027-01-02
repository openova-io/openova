package pivot

import (
	"encoding/json"
	"strings"
	"testing"
)

// The base inputs a region added after the hand-over is rendered from hold
// neither the parent's registry login nor its host.
func TestTheBaseInputsHoldNothingOfTheParent(t *testing.T) {
	doc := map[string]json.RawMessage{
		"harbor_robot_token": json.RawMessage(`"parent-robot-token"`),
		"ghcr_pull_token":    json.RawMessage(`"parent-release-token"`),
		"variables": json.RawMessage(`{"SOVEREIGN_CONSUME":"origin","REGISTRY_HOST":"registry.parent.example",` +
			`"LOCAL_REGISTRY_HOST":"registry.own.example","ORIGIN_REGISTRY_HOST":"registry.parent.example"}`),
	}
	if err := consumeLocal(doc); err != nil {
		t.Fatal(err)
	}
	for key, value := range doc {
		for _, parent := range []string{"parent-robot-token", "parent-release-token", "registry.parent.example"} {
			if strings.Contains(string(value), parent) {
				t.Errorf("the input %s still holds %s", key, parent)
			}
		}
	}
}
