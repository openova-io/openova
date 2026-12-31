package cutoverreconcile

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/holdkeys"
)

// The hold before the parent lets go (ADR-0061). A create may ask that the
// Sovereign stands complete for some hours before its parent's access ends.
// The engine then records the hold in the status ConfigMap, once, when the
// step PivotStep has succeeded, and ends its run; the step ReleaseStep starts
// at HoldUntilKey. The record alone counts from then on: neither a restart, a
// second replica nor a changed setting moves it.
const (
	HoldStartedKey = holdkeys.Started
	HoldUntilKey   = holdkeys.Until
	HoldHoursKey   = holdkeys.Hours

	PivotStep   = holdkeys.Pivot   // the last step that keeps the parent's access
	ReleaseStep = "parent-release" // the step that ends it
)

// maxHoldHours bounds a hold whatever its record says: no hold lasts longer.
const maxHoldHours = 24

// clockSlack is how far ahead of this clock the recorded start may lie: the
// pivot's end may be written by another machine's clock.
const clockSlack = 5 * time.Minute

// HoldState says what the hold allows.
type HoldState int

const (
	NoHold       HoldState = iota // none is asked for, or the parent has let go
	HoldStanding                  // ReleaseStep may not start before Hold.Until
	HoldOver                      // ReleaseStep may start
)

// Hold is the hold at one moment.
type Hold struct {
	State HoldState
	Until time.Time
	// Record is written before anything else happens; nil where the hold is recorded.
	Record map[string]string
}

// ParseHoldHours reads the setting of the hold; empty is 0. An error means that
// nobody can tell how long to hold, and the parent's access must then stay.
func ParseHoldHours(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 || n > maxHoldHours {
		return 0, fmt.Errorf("the hours before the parent lets go are %q, not a whole number from 0 to %d", raw, maxHoldHours)
	}
	return n, nil
}

// HoldRecorded reports whether a hold was ever recorded.
func HoldRecorded(status map[string]string) bool {
	return status[HoldStartedKey] != "" || status[HoldUntilKey] != ""
}

// HoldCleared empties the record of the hold in patch: a cutover that is taken
// back runs its pivot again, and its hold then counts from that later end.
func HoldCleared(patch map[string]string) map[string]string {
	patch[HoldStartedKey], patch[HoldUntilKey], patch[HoldHoursKey] = "", "", ""
	return patch
}

// HoldOf judges the hold over the status ConfigMap. The hold counts from the
// end of PivotStep, so a record that could not be written gets the same end
// when it is written later.
func HoldOf(status map[string]string, hours int, now time.Time) (Hold, error) {
	if status["cutoverComplete"] == "true" || status["step."+ReleaseStep+".result"] == "success" {
		return Hold{}, nil
	}
	now = now.UTC().Truncate(time.Second)
	pivoted, pivotErr := time.Parse(time.RFC3339, status["step."+PivotStep+".finishedAt"])
	if !HoldRecorded(status) {
		if hours == 0 || status["step."+PivotStep+".result"] != "success" {
			return Hold{}, nil
		}
		started := now
		if pivotErr == nil && pivoted.Before(now) {
			started = pivoted.UTC()
		}
		until := started.Add(time.Duration(hours) * time.Hour)
		return hold(until, now, map[string]string{
			HoldStartedKey: started.Format(time.RFC3339),
			HoldUntilKey:   until.Format(time.RFC3339),
			HoldHoursKey:   strconv.Itoa(hours),
		}), nil
	}
	// The recorded start counts alone while it can be one. Only where it cannot
	// be read, or is still to come, does the pivot's end stand in for it: a
	// damaged pivot's end must not end a healthy hold. No record has its end more
	// than maxHoldHours after its start: where one does, one of the two is damaged,
	// and the later of the start and the pivot's end counts. The end is bounded
	// from the start, so a damaged record holds at most maxHoldHours. Without any
	// start nothing bounds the end: an error, and a person sees it.
	started, startErr := time.Parse(time.RFC3339, status[HoldStartedKey])
	if startErr != nil || started.After(now.Add(clockSlack)) {
		started, startErr = pivoted, pivotErr
	}
	until, untilErr := time.Parse(time.RFC3339, status[HoldUntilKey])
	if startErr != nil || started.After(now.Add(clockSlack)) {
		return Hold{}, fmt.Errorf("the record of the hold before the parent lets go cannot be read: %s is %q, %s is %q and the end of %s is %q; the start must be a time that is not ahead of the clock (%s)",
			HoldStartedKey, status[HoldStartedKey], HoldUntilKey, status[HoldUntilKey], PivotStep, status["step."+PivotStep+".finishedAt"], now.Format(time.RFC3339))
	}
	if untilErr == nil && until.Sub(started) > maxHoldHours*time.Hour && pivotErr == nil && pivoted.After(started) && !pivoted.After(now.Add(clockSlack)) {
		started = pivoted
	}
	longest := started.Add(maxHoldHours * time.Hour)
	if untilErr != nil {
		until = longest
		if n, err := ParseHoldHours(status[HoldHoursKey]); err == nil && n > 0 {
			until = started.Add(time.Duration(n) * time.Hour)
		}
	}
	if until.After(longest) {
		until = longest
	}
	return hold(until, now, nil), nil
}

func hold(until, now time.Time, record map[string]string) Hold {
	h := Hold{State: HoldOver, Until: until.UTC(), Record: record}
	if now.Before(until) {
		h.State = HoldStanding
	}
	return h
}

// Rests reports whether the recorded hold is all that stands between the
// Sovereign and ReleaseStep: every earlier step has ended well, so the engine
// has nothing to do before the hold's end. An unreadable record is not rest:
// the engine runs, and fails before ReleaseStep with the reason.
func Rests(status map[string]string, now time.Time) (Hold, bool) {
	if !HoldRecorded(status) || status["failedStep"] != "" || status["step."+PivotStep+".result"] != "success" {
		return Hold{}, false
	}
	h, err := HoldOf(status, 0, now)
	return h, err == nil && h.State == HoldStanding
}
