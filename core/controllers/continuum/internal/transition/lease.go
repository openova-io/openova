package transition

// The cross-region lease is a FILE IN GIT, compare-and-swapped through the
// writer Gitea (gitea.PutFileIfMatch). Why Git and not a Kubernetes Lease:
//
//   - A coordination.k8s.io Lease lives in ONE cluster's etcd. Regions do not
//     share an API server (ADR-0015 D1 deleted the cross-region kubeconfig
//     fan-out), so a Lease in region A is invisible to region B — it cannot
//     fence the two against each other, and it vanishes with region A.
//   - Every phase of a transition is already a commit to the same repo. The
//     repo's writer Gitea is the one store every region already reaches
//     (gitea-<writer-id> over ClusterMesh) and the only one whose ordering
//     decides what Flux applies. Putting the lease next to the commits it
//     guards adds no new dependency and makes the fence exact: a holder
//     whose lease write loses the compare-and-swap commits nothing.
//   - The lease has a branch of its own in that repo (regionfile.LeaseBranch).
//     The Flux sources follow main, so neither a renewal nor a change of the
//     record is a revision that the Kustomizations of the repo have to apply.
//     A group's lease moves there once, by the hand-over mark (HandOverMark);
//     until main carries it, the file on main is the lease.
//   - The lease file also carries the transition RECORD (from, to, tokens,
//     per-phase activity), so whichever region holds the lease next resumes
//     the transition from Git, and every region mirrors the same activity
//     into its own Continuum status.
//
// The lease is held only while a transition runs or stands Failed; an idle
// group writes nothing. Its holder renews it until the move ends, and how many
// commits a group makes in a day is bounded (budget.go). A holder commits a
// region file only after its lease write won the compare-and-swap. A holder
// that lost the lease between the two can still make that one commit. It is
// compare-and-swapped on the blob the holder read: it fails when the file has
// changed since. When it does land, it is not always the commit the new holder
// would make, because one that found the record outdated has begun a new move
// (Plan). The new holder then reads the file as it is at its next tick.
//
// The compare-and-swap is not the whole fence: regions that see the
// installation differently each read the newest file and may want opposite
// steps. While a move runs, the lease is what keeps the other region out.

import (
	"fmt"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
)

// LeaseFile is the content of continuum/transitions/<group>.yaml on the lease
// branch.
type LeaseFile struct {
	Group string `json:"group"`
	// Holder is the region id of the acting Continuum ("" = released).
	Holder string `json:"holder"`
	// RenewedAt is when the holder last wrote the file.
	RenewedAt string `json:"renewedAt,omitempty"`
	// TTLSeconds — the lease is expired TTLSeconds after RenewedAt.
	TTLSeconds int `json:"ttlSeconds"`
	// Transition is the current or last transition record.
	Transition *Record `json:"transition,omitempty"`
	// Gaps are the times now open in which a member's writer does not wait for
	// its peer region, by member key.
	Gaps map[string]StandbyGap `json:"gaps,omitempty"`
	// Promotions are the promotions out of such a gap. Nothing shortens it.
	Promotions []StandbyGap `json:"promotions,omitempty"`
	// Moves is, by member key, how often what the lease says of a member went
	// along with it to another group: of two files the one with the higher
	// number is the later one (Carry).
	Moves map[string]int `json:"moves,omitempty"`
	// HandedOver is, in a lease on the lease branch, the RenewedAt of the mark
	// on main it was written under. A file there that names another mark or
	// none (the copy of main the branch was made from, a lease of before a
	// rollback) is no lease.
	HandedOver string `json:"handedOver,omitempty"`
	// Commits counts the commits of the day of the last write.
	Commits *LeaseCommits `json:"commits,omitempty"`
	// Settings are the times of the last day at which a writer was made to wait
	// for its standby, by member key and writer region.
	Settings map[string][]string `json:"settings,omitempty"`
	// Setting is what the region-file commit this write fences adds to or takes
	// from Settings, if it lands (SettingsIn).
	Setting *SettingStep `json:"setting,omitempty"`
}

const (
	// HandOverHolder is the holder a hand-over mark names. It is no region id.
	HandOverHolder = "moved-to-" + regionfile.LeaseBranch
	// handOverTTLSeconds is a hundred years.
	handOverTTLSeconds = 100 * 365 * 24 * 3600
)

// HandOverMark is what replaces a group's lease on main, once, when the lease
// moves to the lease branch. A Continuum of before that branch reads main only
// and obeys the TTL in the file, so to it the mark is a live lease of another
// holder: it commits nothing. The mark carries no record of the last move: an
// earlier version would report that move's outcome for one it does not start,
// and an old move away from a lost region says nothing about a new loss.
func HandOverMark(group string, now time.Time) LeaseFile {
	return LeaseFile{Group: group, Holder: HandOverHolder, RenewedAt: ts(now), TTLSeconds: handOverTTLSeconds}
}

// IsHandOverMark reports whether l is a hand-over mark.
func (l LeaseFile) IsHandOverMark() bool { return l.Holder == HandOverHolder }

// InFlight reports whether r is a transition that has not converged.
func (r *Record) InFlight() bool { return r != nil && r.Outcome != OutcomeConverged }

// ParseLease decodes a lease file (empty input = zero lease).
func ParseLease(data []byte) (LeaseFile, error) {
	var l LeaseFile
	if len(data) == 0 {
		return l, nil
	}
	if err := yaml.Unmarshal(data, &l); err != nil {
		return l, fmt.Errorf("lease file: %w", err)
	}
	return l, nil
}

// Marshal encodes the lease file.
func (l LeaseFile) Marshal() ([]byte, error) { return yaml.Marshal(l) }

// Expired reports whether the lease no longer fences anyone at now.
func (l LeaseFile) Expired(now time.Time) bool {
	if l.Holder == "" {
		return true
	}
	t, ok := parseTS(l.RenewedAt)
	if !ok {
		return true
	}
	return now.Sub(t) > time.Duration(l.TTLSeconds)*time.Second
}

// MayAct reports whether region may take or keep the lease at now.
func (l LeaseFile) MayAct(region string, now time.Time) bool {
	return l.Holder == region || l.Expired(now)
}

// ExpiresAt is RenewedAt + TTL ("" when released).
func (l LeaseFile) ExpiresAt() string {
	t, ok := parseTS(l.RenewedAt)
	if !ok || l.Holder == "" {
		return ""
	}
	return ts(t.Add(time.Duration(l.TTLSeconds) * time.Second))
}
