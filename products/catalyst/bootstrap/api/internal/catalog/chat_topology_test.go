package catalog

import (
	"slices"
	"testing"
)

// TestChatRunsWhereCortexRuns — the chat (bp-librechat) sends every message to
// the one cortex of its Organization over an in-cluster Service. It may offer
// or default to no topology that cortex does not have: a chat in a region
// without cortex starts and answers nothing.
func TestChatRunsWhereCortexRuns(t *testing.T) {
	chat, ok := BlueprintByID("bp-librechat")
	if !ok || chat.Topology == nil {
		t.Fatal("the catalogue holds no bp-librechat with a topology")
	}
	cortex, ok := BlueprintByID("bp-cortex")
	if !ok || cortex.Topology == nil {
		t.Fatal("the catalogue holds no bp-cortex with a topology")
	}
	if !slices.Contains(chat.Depends, cortex.ID) {
		t.Fatalf("bp-librechat depends on %v, not on bp-cortex: this rule has lost its reason", chat.Depends)
	}
	if len(chat.Topology.Supported) == 0 {
		t.Error("bp-librechat supports no topology")
	}
	for _, s := range chat.Topology.Supported {
		if !slices.Contains(cortex.Topology.Supported, s) {
			t.Errorf("bp-librechat supports %s, bp-cortex supports only %v", s, cortex.Topology.Supported)
		}
	}
	for name, d := range map[string]*string{"multi-region": chat.Topology.MultiRegion, "single-region": chat.Topology.SingleRegion} {
		if d == nil || !slices.Contains(cortex.Topology.Supported, *d) {
			t.Errorf("the %s default of bp-librechat is not a topology of bp-cortex (%v)", name, cortex.Topology.Supported)
		}
	}
}
