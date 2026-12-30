package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cutoverreconcile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/ownerkey"
)

// The engine's side of the hold before the parent lets go (ADR-0061); the
// decision is cutoverreconcile.HoldOf. The run ENDS at the hold: the deadline
// lives in the status ConfigMap, the reconciler enters the engine again after
// it, and no process has to live through the hours. No route ends it earlier.

// envReleaseAfterHours carries PARENT_RELEASE_AFTER_HOURS of the variables
// document; empty (a parent, or a release before the key) is 0, no hold.
const envReleaseAfterHours = "CATALYST_CUTOVER_RELEASE_AFTER_HOURS"

// cutoverHoldNow is the one clock the hold is measured with; a test replaces it.
var cutoverHoldNow = time.Now

// cutoverHoldView is releaseHold of the cutover status response.
type cutoverHoldView struct {
	StartedAt      string `json:"startedAt"`
	Until          string `json:"until"`
	RequestedHours int    `json:"requestedHours"`
}

func cutoverHoldViewOf(status map[string]string) *cutoverHoldView {
	if !cutoverreconcile.HoldRecorded(status) {
		return nil
	}
	hours, _ := strconv.Atoi(status[cutoverreconcile.HoldHoursKey])
	return &cutoverHoldView{StartedAt: status[cutoverreconcile.HoldStartedKey], Until: status[cutoverreconcile.HoldUntilKey], RequestedHours: hours}
}

// cutoverRests reports whether the engine has nothing to do before the end of
// the hold. A key the pivot still owes is work: the engine runs for it, and
// heldBeforeRelease stops it again.
func cutoverRests(status map[string]string) (cutoverreconcile.Hold, bool) {
	if ownerkey.PivotOwed(status, cutoverreconcile.PivotStep) {
		return cutoverreconcile.Hold{}, false
	}
	return cutoverreconcile.Rests(status, cutoverHoldNow())
}

// cutoverRestsNow reads the live record. What cannot be read is not rest.
func (h *Handler) cutoverRestsNow() bool {
	deps, err := h.cutoverDepsFor()
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	status, err := readCutoverStatus(ctx, deps)
	if err != nil {
		return false
	}
	_, rests := cutoverRests(status)
	return rests
}

// cutoverRestBody is the answer of a start refused because of the hold.
func cutoverRestBody(hold cutoverreconcile.Hold) map[string]string {
	return map[string]string{
		"error":  "release-hold",
		"detail": fmt.Sprintf("this Sovereign stands complete; its parent lets go at %s and the cutover then goes on by itself. Nothing starts it earlier.", hold.Until.Format(time.RFC3339)),
	}
}

// heldBeforeRelease is asked before every step that is about to run. For
// ReleaseStep it records the hold that is due and answers whether the run ends
// here. An error means that the hold cannot be judged: the step then fails,
// because the parent's access, once ended, does not come back. Without hours
// and without a record it reads and writes nothing.
func (h *Handler) heldBeforeRelease(ctx context.Context, deps *cutoverDeps, bus *cutoverBroadcaster, step string, index, total int, prior map[string]string) (bool, error) {
	if step != cutoverreconcile.ReleaseStep {
		return false, nil
	}
	hours, err := cutoverreconcile.ParseHoldHours(os.Getenv(envReleaseAfterHours))
	if err != nil && !cutoverreconcile.HoldRecorded(prior) {
		return false, err
	}
	if hours == 0 && !cutoverreconcile.HoldRecorded(prior) {
		return false, nil
	}
	// The live record: the pivot of this very run wrote its end there.
	status, err := readCutoverStatus(ctx, deps)
	if err != nil {
		h.log.Warn("cutover: the status is unreadable before the parent lets go; the run ends here and is tried again", "err", err)
		return true, nil
	}
	hold, err := cutoverreconcile.HoldOf(status, hours, cutoverHoldNow())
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
		if err := patchCutoverStatus(ctx, deps, patch); err != nil {
			h.log.Error("cutover: the hold before the parent lets go was not recorded; the run ends here and is tried again", "err", err)
			return true, nil
		}
	}
	if hold.State != cutoverreconcile.HoldStanding {
		return false, nil
	}
	h.log.Info("cutover: the Sovereign stands complete; its parent lets go later", "until", hold.Until.Format(time.RFC3339))
	if fresh, err := readCutoverStatus(ctx, deps); err == nil {
		snap, _ := json.Marshal(fresh) // a map of strings always marshals
		h.publishCutoverEvent(bus, cutoverEvent{Phase: cutoverPhaseSnapshot, Level: "info", Message: string(snap)})
	}
	return true, nil
}

// runReleaseHoldPass goes on after a hold on a Sovereign whose reconciler is
// off or dormant: the person who started the cutover there is not needed a
// second time. It starts the engine only for a hold that is over, or that is
// due and not recorded yet, and never repeats a failed step.
func (h *Handler) runReleaseHoldPass(ctx context.Context) {
	ops := cutoverOps(h)
	status, err := ops.Read(ctx)
	if err != nil || status["failedStep"] != "" || status["cutoverStartedAt"] == "" {
		return
	}
	hours, err := cutoverreconcile.ParseHoldHours(os.Getenv(envReleaseAfterHours))
	if err != nil {
		hours = 0 // the engine has failed its step with this reason; a recorded hold is judged without it
	}
	hold, err := cutoverreconcile.HoldOf(status, hours, cutoverHoldNow())
	if err != nil || hold.State == cutoverreconcile.NoHold || (hold.State == cutoverreconcile.HoldStanding && hold.Record == nil) {
		return
	}
	if _, err := ops.Fire(ctx); err != nil {
		h.log.Error("[CUTOVER-RECONCILE] the engine did not start after the hold; will retry next tick", "err", err)
	}
}
