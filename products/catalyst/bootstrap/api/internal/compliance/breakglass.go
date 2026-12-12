package compliance

import "time"

// Break-glass uses on route R18 (CMP-152). A use is a write the console's
// resource browser made with break-glass, or a pod session (the emergency
// shell) opened with break-glass: the API records its intent on the audit
// stream before the write or the shell (execaccess.Open records the session
// with verb exec through clusterwrite.BreakGlass), and refuses it when the
// stream does not hold the intent. The reader (adapters/breakglass.go,
// decodeBreakGlass) counts every break-glass intent, so both are counted.
// The uses of a region are the intents whose cluster, the cluster written to
// or the shell opened on, is that region; the result is the same use and is
// not counted. An intent that names no cluster is counted under "region not
// known", never under a region. Not counted: a direct write to a cluster
// with the break-glass group (only the API server's audit log records it).
// The count is never scored: no score, tone or order reads it.

// KindBreakGlass is the kind of the change frame of a break-glass use.
const KindBreakGlass = "break-glass"

// The reasons the uses are not known besides the source's own.
const (
	ReasonBreakGlassNotRead   = "This API reads no NATS, so it reads no break-glass use"
	ReasonBreakGlassNoReading = "No reading of the audit events is complete"
)

// BreakGlassSource is the read model of the break-glass uses.
type BreakGlassSource interface {
	// Uses returns the uses of its last complete reading by the cluster
	// written to ("" for an intent that names no cluster) and the time they
	// are counted from; nil while no reading is complete.
	Uses() (map[string]int, time.Time)
	// Unknown is why the uses are not known now, a sentence; "" when they
	// are.
	Unknown() string
}

// BreakGlassAnswer is the number of uses of a region, or of the region not
// known; null when not known, with the reason (a sentence).
type BreakGlassAnswer struct {
	Uses   *int   `json:"uses"`
	Reason string `json:"reason"`
}

// breakGlassTotal is the break-glass answer of route R18 beside its regions:
// the time the uses are counted from (null when not known) and the uses
// whose region is not known.
type breakGlassTotal struct {
	Since          *time.Time       `json:"since"`
	RegionNotKnown BreakGlassAnswer `json:"regionNotKnown"`
}

// breakGlassOf returns the answer of a cluster and the answer beside the
// regions, read from src (nil: the API reads no NATS).
func breakGlassOf(src BreakGlassSource) (func(cluster string) BreakGlassAnswer, breakGlassTotal) {
	reason := ReasonBreakGlassNotRead
	var uses map[string]int
	var since time.Time
	if src != nil {
		uses, since = src.Uses()
		if reason = src.Unknown(); reason == "" && uses == nil {
			reason = ReasonBreakGlassNoReading
		}
	}
	answer := func(cluster string) BreakGlassAnswer {
		if reason != "" {
			return BreakGlassAnswer{Reason: reason}
		}
		n := uses[cluster]
		return BreakGlassAnswer{Uses: &n}
	}
	total := breakGlassTotal{RegionNotKnown: answer("")}
	if reason == "" {
		since = since.UTC()
		total.Since = &since
	}
	return answer, total
}

// BreakGlassChanged sends to s a change frame of kind break-glass, naming the
// Sovereign, in each of the clusters; a nil s sends none.
func BreakGlassChanged(s *Stream, clusters []string) {
	if s == nil {
		return
	}
	for _, cl := range clusters {
		s.Changed(cl, KindBreakGlass, []ScopeRef{{Scope: ScopeSovereign}})
	}
}
