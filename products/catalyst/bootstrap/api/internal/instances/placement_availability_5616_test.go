// #5616 — the create-instance contract must refuse a placement this
// Sovereign cannot honour.
//
// WHAT WENT WRONG (hw292, funnel Organization `uatco`, 2026-08-04):
//
//	POST /catalyst/v1/apps/instances {"placement":{"vcluster":"rtz"}} → 201
//	Application uatco/uatco-agenity  phase=Degraded
//	  upsert per-cluster HelmRelease rtz/uatco-agenity-rtz-a:
//	    namespaces "rtz" not found
//
// NET-224 — the tiers mgmt, dmz and rtz are gone (NET-223: the controller
// writes every release host-side), so `placement.vcluster` accepts "" and
// "host" only. A former tier is the same malformed request as any other
// unknown value: 400 placement-vcluster-invalid, with the working
// alternative in the message. There is no setting that accepts it.

package instances

import (
	"encoding/json"
	"strings"
	"testing"
)

// ── THE GUARD — a former tier is refused ─────────────────────────────

func TestGuard_FormerTierIsInvalid_NET224(t *testing.T) {
	for _, tier := range []string{"mgmt", "dmz", "rtz"} {
		t.Run(tier, func(t *testing.T) {
			r := validReq()
			r.Placement = &InstancePlacementRequest{VCluster: tier}
			err := r.ValidateShape()
			if err == nil {
				t.Fatalf("vcluster %q was ACCEPTED; no Sovereign has a %s tier (#5616)", tier, tier)
			}
			if err.Code != "placement-vcluster-invalid" {
				t.Fatalf("want ShapeError code %q, got %q (%s)", "placement-vcluster-invalid", err.Code, err.Message)
			}
			want := `placement.vcluster "` + tier + `" is not accepted: leave it blank to inherit the Blueprint default, or choose "host"`
			if err.Message != want {
				t.Errorf("message = %q, want %q", err.Message, want)
			}
		})
	}
}

// TestGuard_FormerTierRefusedThroughBuild_5616 exercises the path
// PRODUCTION takes: HandleCreateInstance calls ValidateShape and then
// Build, and Build re-validates before minting a seed. A former tier
// must never reach an ApplicationSeed — that seed becomes the CR.
func TestGuard_FormerTierRefusedThroughBuild_5616(t *testing.T) {
	r := validReq()
	r.Placement = &InstancePlacementRequest{VCluster: "rtz"}
	seed, err := r.Build("singleton")
	if err == nil {
		t.Fatalf("Build minted a seed for a former tier: %+v", seed.Placement)
	}
	var se *ShapeError
	if !asShapeError(err, &se) || se.Code != "placement-vcluster-invalid" {
		t.Fatalf("want placement-vcluster-invalid from Build, got %v", err)
	}
}

// TestGuard_RefusalIsWireSerialisable_5616 pins the VALUE that reaches
// the client, not merely the Go struct: HandleCreateInstance writes
// {"code":…,"message":…} with HTTP 400, and clients branch on `code`.
func TestGuard_RefusalIsWireSerialisable_5616(t *testing.T) {
	r := validReq()
	r.Placement = &InstancePlacementRequest{VCluster: "mgmt"}
	err := r.ValidateShape()
	if err == nil {
		t.Fatal("mgmt accepted — #5616 regression")
	}
	body, merr := json.Marshal(map[string]string{"code": err.Code, "message": err.Message})
	if merr != nil {
		t.Fatalf("marshal: %v", merr)
	}
	var got map[string]string
	if uerr := json.Unmarshal(body, &got); uerr != nil {
		t.Fatalf("unmarshal: %v", uerr)
	}
	if got["code"] != "placement-vcluster-invalid" {
		t.Fatalf("wire code = %q, want placement-vcluster-invalid (body=%s)", got["code"], body)
	}
	if !strings.Contains(got["message"], `choose "host"`) {
		t.Errorf("wire message must name the working alternative, got %q", got["message"])
	}
}

// ── CONTROLS ─────────────────────────────────────────────────────────

// Control 1. The two placements that always work must keep working.
// If the check were a blanket reject, this goes red.
func TestControl_BlankAndHostAlwaysAccepted_5616(t *testing.T) {
	for _, tier := range []string{"", "host"} {
		r := validReq()
		r.Placement = &InstancePlacementRequest{VCluster: tier}
		if err := r.ValidateShape(); err != nil {
			t.Errorf("vcluster %q must always validate (blank = inherit the Blueprint "+
				"default, host = the Organization's own namespace), got %v", tier, err)
		}
	}
}

// Control 2. A value that was never a tier is the same malformed request.
func TestControl_UnknownTierStillShapeInvalid_5616(t *testing.T) {
	r := validReq()
	r.Placement = &InstancePlacementRequest{VCluster: "warp-zone"}
	err := r.ValidateShape()
	if err == nil || err.Code != "placement-vcluster-invalid" {
		t.Fatalf("want placement-vcluster-invalid for a value outside the vocabulary, got %v", err)
	}
}

// Control 3. Placement omitted entirely — the silent-accept default flow
// the overwhelming majority of installs take.
func TestControl_NilPlacementUnaffected_5616(t *testing.T) {
	r := validReq()
	if err := r.ValidateShape(); err != nil {
		t.Fatalf("nil placement must stay valid, got %v", err)
	}
}

// asShapeError is a tiny errors.As stand-in kept local so the guard has
// no dependency beyond the package under test.
func asShapeError(err error, out **ShapeError) bool {
	se, ok := err.(*ShapeError)
	if ok {
		*out = se
	}
	return ok
}
