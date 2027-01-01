// Package wipereport is the report of a deployment's wipe: what was destroyed
// and purged, what may still stand, and whether the wipe can be asked again.
package wipereport

import (
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgrecords"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providergroup"
)

// Report summarises what was actually purged. The wizard renders
// the counts in a "Wipe complete — N servers, M load balancers, …
// removed" success banner.
//
// Wave 3 / Issue #2140 — wire shape renamed from `hetznerPurge` to
// `providerPurge` (per-resource-kind map) to match the cross-provider
// shape providers.WipeResult.ProviderPurge emits. The map is keyed
// by canonical resource-kind ("servers", "load_balancers",
// "networks", "firewalls", "ssh_keys", "s3_buckets", "volumes",
// "primary_ips", "floating_ips") so the UI can render the same
// banner regardless of underlying cloud — Hetzner emits its native
// kinds; Huawei emits ECS / EIP / SG / VPC under the same map keys
// ("servers" / "floating_ips" / "firewalls" / "networks"). The
// `provider` field surfaces which adapter ran the purge so the UI
// can label the banner correctly.
type Report struct {
	DeploymentID  string              `json:"deploymentId"`
	SovereignFQDN string              `json:"sovereignFQDN"`
	Provider      string              `json:"provider,omitempty"`
	TofuDestroyed bool                `json:"tofuDestroyed"`
	ProviderPurge map[string][]string `json:"providerPurge"`
	S3Buckets     []string            `json:"s3Buckets,omitempty"`
	PDMReleased   bool                `json:"pdmReleased"`
	LocalCleaned  bool                `json:"localCleaned"`
	Errors        []string            `json:"errors"`
	WipedAt       string              `json:"wipedAt"`

	// G103 (Refs #2670) — post-wipe orphan-verification surface.
	// VerifiedZeroOrphans == true means the provider ran a post-wipe
	// scan AND found zero catalyst-* resources (bastion-* excluded).
	// This is the canonical "wipe was complete" signal the operator
	// admin console + the G104 (Refs #2671) CI zero-touch gate read.
	//
	// When false, ResidualOrphans carries the per-resource-kind names
	// of every survivor so the operator (or the gate) can see exactly
	// what survived without re-scanning the cloud account.
	VerifiedZeroOrphans bool                `json:"verifiedZeroOrphans"`
	ResidualOrphans     map[string][]string `json:"residualOrphans,omitempty"`
	// The record sets of the Sovereign's Organizations: released, left, or not enumerated (orgrecords).
	OrgRecordSets *orgrecords.Report `json:"orgRecordSets,omitempty"`
	// Groups: each provider group's wipe, only for more than one group (folded above by AddGroups).
	Groups []providergroup.Report `json:"groups,omitempty"`
	// DisksLeft: a disk of the deployment still stands after the destroy, or could not be looked for.
	DisksLeft bool `json:"disksLeft,omitempty"`
	// NotEmpty: the account was read after the destroy and something of the deployment stands, or a kind
	// of resource could not be listed.
	NotEmpty bool `json:"notEmpty,omitempty"`
	// NothingRead: the destroy ended well and an adapter read no kind of resource after it.
	NothingRead bool `json:"nothingRead,omitempty"`
	// AccountUnknown: no state names a resource of an installation the platform made, so nothing tells which
	// account it stands in.
	AccountUnknown bool `json:"accountUnknown,omitempty"`
	// AccountRead: per cloud, the kinds of resources read after the destroy and those not read. A record
	// closes on the kinds read; for the others it rests on the destroy that ended well.
	AccountRead []string `json:"accountRead,omitempty"`
	// RecordRetained: a group's tofu destroy failed or was refused, or one of the four above, so objects may still
	// stand. The deployment's record stays (status "failed") and the wipe can be asked again; NextStep
	// says so.
	RecordRetained bool   `json:"recordRetained,omitempty"`
	NextStep       string `json:"nextStep,omitempty"`
	// ModelKeyStanding: the Sovereign's virtual key at the model gateway may still be valid. The key's id and
	// what a person does; the record stays while it is set, and nothing of the destroy waited for it.
	ModelKeyStanding string `json:"modelKeyStanding,omitempty"`
}

// Close decides whether the record of deployment id may be closed, and notes in the report when it
// stays. It closes when the destroy ended well in the installation's own account and the kinds of
// resources that each adapter read after it (AccountRead) were found empty. An adapter that read
// nothing closes no record, and neither does a wipe of an installation of unknown account.
func (r *Report) Close(id string) {
	if r.TofuDestroyed && !r.Left() {
		return
	}
	r.RecordRetained = true
	why := "the tofu destroy did not complete and cloud objects may still stand"
	switch {
	case r.AccountUnknown:
		r.NextStep = providergroup.ErrAccountUnknown.Error() + ": the deployment record is kept. " + providergroup.CloseByHand(id)
		return
	case !r.TofuDestroyed:
	case r.DisksLeft:
		why = "the tofu destroy completed, but a disk is left or could not be looked for, and a disk costs money until it is deleted"
	case r.NotEmpty:
		why = "the tofu destroy completed, but the account was read and is not empty of the installation, or could not be read whole (" + r.counts() + "errors say what)"
	case r.NothingRead:
		r.NextStep = "the tofu destroy completed, but nothing of the account was read after it (" + strings.Join(r.AccountRead, "; ") +
			"): the deployment record is kept. " + providergroup.CloseByHand(id)
		return
	}
	r.NextStep = why + ": the deployment record is kept, ask for the wipe again with POST /api/v1/deployments/" + id + "/wipe"
}

// Left: something of the deployment may still stand after a destroy that ended well.
func (r *Report) Left() bool {
	return r.DisksLeft || r.NotEmpty || r.AccountUnknown || r.NothingRead
}

// counts lists the kinds that still stand with their number: "networks: 1, servers: 2; ".
func (r *Report) counts() string {
	var out []string
	for _, kind := range slices.Sorted(maps.Keys(r.ResidualOrphans)) {
		out = append(out, fmt.Sprintf("%s: %d", kind, len(r.ResidualOrphans[kind])))
	}
	if len(out) == 0 {
		return ""
	}
	return strings.Join(out, ", ") + "; "
}

// StandingKey notes that the model gateway's key stands after its end was asked for ("": none does).
func (r *Report) StandingKey(note string) {
	if r.ModelKeyStanding = note; note != "" {
		r.Errors = append(r.Errors, "model key revoke: "+note)
	}
}

// PurgeTotal sums every per-resource-kind slice in a
// providers.WipeResult.ProviderPurge map for the SSE log banner.
func PurgeTotal(p map[string][]string) int {
	n := 0
	for _, v := range p {
		n += len(v)
	}
	return n
}

// AddGroups folds the provider groups' reports into the wipe report (providergroup.Fold).
func (r *Report) AddGroups(groups []providergroup.Report) {
	f := providergroup.Fold(groups)
	r.TofuDestroyed, r.VerifiedZeroOrphans, r.DisksLeft, r.NotEmpty = f.TofuDestroyed, f.VerifiedZeroOrphans, f.DisksLeft, f.NotEmpty
	r.ProviderPurge, r.ResidualOrphans, r.S3Buckets = f.ProviderPurge, f.ResidualOrphans, f.S3Buckets
	r.NothingRead = f.NothingRead
	for _, g := range groups {
		if g.TofuDestroyed {
			r.AccountRead = append(r.AccountRead, g.AccountRead())
		}
	}
	r.Errors = append(r.Errors, f.Errors...)
}

// Summary emits one provider group's orphan-purge and G103 lines.
func Summary(emit func(phase, level, msg string), g providergroup.Report) {
	if !g.Wiped {
		return
	}
	if PurgeTotal(g.ProviderPurge) > 0 {
		emit("wipe", "info", g.Provider+" orphan purge removed "+strconv.Itoa(PurgeTotal(g.ProviderPurge))+" resource(s) across kinds: "+kindCountSummary(g.ProviderPurge))
	} else {
		emit("wipe", "info", g.Provider+" orphan purge: nothing to remove")
	}
	// G103 (Refs #2670) — the post-wipe verification verdict, for the console and the G104 gate.
	if g.VerifiedZeroOrphans {
		emit("wipe", "info", g.Provider+" G103 verification: zero orphans among the kinds read")
	} else if residualTotal := PurgeTotal(g.ResidualOrphans); residualTotal > 0 {
		emit("wipe", "error", g.Provider+" G103 verification: "+strconv.Itoa(residualTotal)+" catalyst-* resource(s) survived wipe (bastion-* excluded): "+kindCountSummary(g.ResidualOrphans))
	} else {
		emit("wipe", "warn", g.Provider+" G103 verification: not done, so it is not known whether something is left there; run the wipe again")
	}
}

// RetainOrRemoveDir judges provider group g's working directory by the verdict of the WHOLE wipe:
// r's TofuDestroyed and VerifiedZeroOrphans hold only when they hold for every group (AddGroups).
// Refs #5193 (item 3) — RETAIN the tofu workdir (tfvars + terraform.tfstate) unless the wipe is
// VERIFIED complete: removing it unconditionally clobbered the state a retried wipe re-destroys
// against after a PARTIAL destroy (the #5193 shape), leaving only the name-prefix orphan sweep.
// Reclaim only when tofu destroy returned clean AND the post-wipe zero-orphan verify passed; on a
// partial wipe the next (idempotent) wipe re-destroys against the preserved tfstate and reclaims it.
func (r *Report) RetainOrRemoveDir(g *providergroup.Report, dir string, emit func(phase, level, msg string)) {
	if r.TofuDestroyed && r.VerifiedZeroOrphans {
		if err := os.RemoveAll(dir); err != nil {
			r.Errors = append(r.Errors, "remove tofu workdir: "+err.Error())
		}
	} else {
		g.WorkdirRetained = true
		emit("wipe", "warn", "tofu workdir RETAINED at "+dir+" — wipe not verified complete (tofuDestroyed="+strconv.FormatBool(r.TofuDestroyed)+", verifiedZeroOrphans="+strconv.FormatBool(r.VerifiedZeroOrphans)+"); a retried wipe re-destroys against the preserved tfstate until it converges (Refs #5193)")
	}
}

// kindCountSummary returns "kind=N, kind=N, ..." for the wipe-summary banner,
// sorted by kind so that the banner reads the same in every run.
func kindCountSummary(p map[string][]string) string {
	parts := make([]string, 0, len(p))
	for _, k := range slices.Sorted(maps.Keys(p)) {
		parts = append(parts, k+"="+strconv.Itoa(len(p[k])))
	}
	return strings.Join(parts, ", ")
}
