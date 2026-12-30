// Package releasehold is the engine's side of the hold before the parent lets
// go (ADR-0061); the decision is cutoverreconcile.HoldOf. The run ENDS at the
// hold: the deadline lives in the status ConfigMap, the reconciler enters the
// engine again after it, and no process has to live through the hours. No
// route ends it earlier.
package releasehold

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cutoverreconcile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/ownerkey"
)

// EnvHours carries PARENT_RELEASE_AFTER_HOURS of the variables document; empty
// (a parent, or a release before the key) is 0, no hold.
const EnvHours = "CATALYST_CUTOVER_RELEASE_AFTER_HOURS"

// Now is the one clock the hold is measured with; a test replaces it.
var Now = time.Now

// View is releaseHold of the cutover status response.
type View struct {
	StartedAt      string `json:"startedAt"`
	Until          string `json:"until"`
	RequestedHours int    `json:"requestedHours"`
}

// ViewOf answers nil where no hold was recorded.
func ViewOf(status map[string]string) *View {
	if !cutoverreconcile.HoldRecorded(status) {
		return nil
	}
	hours, _ := strconv.Atoi(status[cutoverreconcile.HoldHoursKey])
	return &View{StartedAt: status[cutoverreconcile.HoldStartedKey], Until: status[cutoverreconcile.HoldUntilKey], RequestedHours: hours}
}

// Rests reports whether the engine has nothing to do before the end of the
// hold. A key the pivot still owes is work: the engine runs for it, and Before
// stops it again.
func Rests(status map[string]string) (cutoverreconcile.Hold, bool) {
	if ownerkey.PivotOwed(status, cutoverreconcile.PivotStep) {
		return cutoverreconcile.Hold{}, false
	}
	return cutoverreconcile.Rests(status, Now())
}

// RestsNow judges the live record. What cannot be read is not rest.
func RestsNow(ops cutoverreconcile.Ops) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	status, err := ops.Read(ctx)
	if err != nil {
		return false
	}
	_, rests := Rests(status)
	return rests
}

// Refusal is the answer to a start refused because of the hold.
func Refusal(hold cutoverreconcile.Hold) map[string]string {
	return map[string]string{
		"error":  "release-hold",
		"detail": fmt.Sprintf("this Sovereign stands complete; its parent lets go at %s and the cutover then goes on by itself. Nothing starts it earlier.", hold.Until.Format(time.RFC3339)),
	}
}

// Before is asked before every step that is about to run. For ReleaseStep it
// records the hold that is due and answers whether the run ends here. An error
// means that the hold cannot be judged: the step then fails, because the
// parent's access, once ended, does not come back. Without hours and without a
// record it reads and writes nothing.
func Before(ctx context.Context, ops cutoverreconcile.Ops, log *slog.Logger, step string, index, total int, prior map[string]string) (bool, error) {
	if step != cutoverreconcile.ReleaseStep {
		return false, nil
	}
	hours, err := cutoverreconcile.ParseHoldHours(os.Getenv(EnvHours))
	if err != nil && !cutoverreconcile.HoldRecorded(prior) {
		return false, err
	}
	if hours == 0 && !cutoverreconcile.HoldRecorded(prior) {
		return false, nil
	}
	// The live record: the pivot of this very run wrote its end there.
	status, err := ops.Read(ctx)
	if err != nil {
		log.Warn("cutover: the status is unreadable before the parent lets go; the run ends here and is tried again", "err", err)
		return true, nil
	}
	// The record and the pivot's end cannot vanish by themselves: a status
	// without both was removed or emptied during the run, and an absent status
	// reads as an empty one. That is not the answer "no hold".
	if !cutoverreconcile.HoldRecorded(status) && (cutoverreconcile.HoldRecorded(prior) || status["step."+cutoverreconcile.PivotStep+".result"] != "success") {
		return false, fmt.Errorf("hours before the parent lets go were asked for, and the status of the cutover holds neither their record nor the end of %s: it was removed or emptied during the run", cutoverreconcile.PivotStep)
	}
	hold, err := cutoverreconcile.HoldOf(status, hours, Now())
	if err != nil {
		return false, err
	}
	patch := map[string]string{}
	for k, v := range hold.Record {
		patch[k] = v
	}
	if hold.State == cutoverreconcile.HoldStanding {
		// No step runs, so none is named: a reader of currentStep sees no operation in progress.
		patch["currentStep"] = ""
		patch["currentStepIndex"] = strconv.Itoa(index)
		patch["progressPercent"] = strconv.Itoa(100 * index / max(total, 1))
	}
	if len(patch) > 0 {
		if err := ops.Record(ctx, patch); err != nil {
			log.Error("cutover: the hold before the parent lets go was not recorded; the run ends here and is tried again", "err", err)
			return true, nil
		}
	}
	if hold.State != cutoverreconcile.HoldStanding {
		return false, nil
	}
	log.Info("cutover: the Sovereign stands complete; its parent lets go later", "until", hold.Until.Format(time.RFC3339))
	if fresh, err := ops.Read(ctx); err == nil {
		snap, _ := json.Marshal(fresh) // a map of strings always marshals
		ops.Publish(string(snap))
	}
	return true, nil
}

// Pass goes on after a hold on a Sovereign whose reconciler is off or dormant:
// the person who started the cutover there is not needed a second time. It acts
// only on a cutover whose hold is over, is due and not recorded yet, or cannot
// be read; from then until the cutover is complete it is the reconciler's own
// pass, with its bounded repetition of a failed step.
func Pass(ctx context.Context, ops cutoverreconcile.Ops, log *slog.Logger) {
	status, err := ops.Read(ctx)
	if err != nil || status["cutoverStartedAt"] == "" || status["cutoverComplete"] == "true" {
		return
	}
	hours, err := cutoverreconcile.ParseHoldHours(os.Getenv(EnvHours))
	if err != nil {
		hours = 0 // the engine has failed its step with this reason; a recorded hold is judged without it
	}
	hold, err := cutoverreconcile.HoldOf(status, hours, Now())
	standing := hold.State == cutoverreconcile.HoldStanding && hold.Record == nil
	none := hold.State == cutoverreconcile.NoHold && !cutoverreconcile.HoldRecorded(status)
	if err == nil && (standing || none) {
		return
	}
	// The seals tell the reconciler when to begin; here a person began, and the
	// status, read above, says that the cutover is not complete.
	ops.HandoverSealed = func(context.Context) (bool, error) { return true, nil }
	ops.CutoverSealed = func(context.Context) (bool, error) { return false, nil }
	cutoverreconcile.Pass(ctx, ops, Now(), cutoverreconcile.DefaultPolicy, log)
}
