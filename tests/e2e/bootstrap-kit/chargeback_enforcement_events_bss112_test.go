// BSS-112 — ENFORCEMENT RUNS ON EVENTS; THE HTTP DOORS ARE DELETED.
//
// chargeback parks and un-parks an Organization by publishing a decision on
// the bus; catalyst-api applies it to the fleet repo. The HTTP client that
// POSTed to catalyst-api's internal suspend and overage-stop routes is gone,
// and so are the routes. The binary accepts only `events` and `none`, and
// `none` (also what it falls back to when the bus is off) parks nothing: a
// Sovereign whose slot said `none` would take a customer's suspension, record
// it, and leave the Organization running.
//
// The test pins slot 13f on its VALUE: transport `events`, and no platformApi
// block left behind for a chart that no longer reads it.
package bootstrapkit

import "testing"

func TestBootstrapKit_ChargebackEnforcementOnEvents(t *testing.T) {
	cb := cbLoadHR(t, repoRoot(t), "13f-bp-chargeback.yaml", "bp-chargeback")
	if got := cbDig(cb, "spec", "values", "enforcement", "transport"); got != "events" {
		t.Errorf("slot 13f values.enforcement.transport = %v, want events — anything else parks no suspended Organization (BSS-112)", got)
	}
	if got := cbDig(cb, "spec", "values", "platformApi"); got != nil {
		t.Errorf("slot 13f values.platformApi = %v, want absent — chargeback calls no API of the Sovereign", got)
	}
}
