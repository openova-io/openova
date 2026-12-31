package suite

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check SOV-G02, Zero-touch hand-over: lifecycle journey L1. The train creates
// a two-region Sovereign with default variables; from then on the journey only
// reads. It waits until the Sovereign is Independent and asserts that nobody
// had to touch it on the way:
//
//  1. The deployment record of the create call answers on the Sovereign's own
//     API (GET /api/v1/deployments/<id>) for the deployment of the run, with
//     its startedAt: the time of the create call, from which the wait counts.
//  2. The status record catalyst/self-sovereign-cutover-status of the primary
//     region reads phase Independent, and its cutoverFinishedAt, written in
//     the same write, lies within zeroTouchHandoverLimit (4 hours) after the
//     create call. The journey reads the record every
//     zeroTouchHandoverInterval until then or until the limit has passed, and
//     never calls anything that moves it. A read that shows a wait for the
//     owner (ownerWait) fails the step at once, also when the Sovereign would
//     become Independent later. An installation that asked for a pause before
//     the parent's release (releaseAfterHours) records it in the same status
//     record, and the time of that pause does not count: the limit grows by
//     exactly the recorded pause, and by nothing else. The pause is only
//     subtracted when the record holds all of it (zeroTouchHandoverPause):
//     one that is longer than the hours requested, one that began before the
//     create call, or one the hand-over did not wait out fails the step. The
//     status record is no witness for what was asked: a pause that is not the
//     hours of the create request (--hold-hours), one that nobody told the run
//     of, and one that was asked for and not recorded fail the step too.
//  3. The same record reads cutoverComplete "true".
//  4. In every region of the run (journey L1 creates two) the hand-over
//     succeeded. In the primary region each of the six hand-over steps reads
//     success under step.<name>.result. In every region, the primary one
//     included, the verdict that cutover step 08 (egress-block-test) writes
//     for that region after its egress hold reads success under
//     step.egress-block-test.region.<region>.result. <region> is the region's
//     SOVEREIGN_REGION_KEY, which step 08 reads from that region's own
//     bootstrap variables, as the suite does for the region's id: the
//     ConfigMap flux-system/sovereign-variables, or else the substitutes of
//     the Kustomization flux-system/bootstrap-kit. A key that is not written
//     fails the step, and the message names the key.
//  5. The record holds only the create call: its retryCalls list, read again
//     after the wait so that a retry made during it counts, is read and empty.
//     A retry call, a hand start of the cutover included, means somebody
//     touched the hand-over, and the run does not count.
//
// A record, key or value the check cannot read fails the step that needs it;
// an absent value is never read as a pass.
const zeroTouchHandoverID = "SOV-G02"

// zeroTouchHandoverLimit is how long after the create call the Sovereign may
// take to become Independent; zeroTouchHandoverInterval is the time between
// two reads of the status record.
const (
	zeroTouchHandoverLimit    = 4 * time.Hour
	zeroTouchHandoverInterval = time.Minute
)

// zeroTouchHandoverIndependent is the phase written in the same write as
// cutoverComplete "true".
const zeroTouchHandoverIndependent = "Independent"

// zeroTouchHandoverSteps are the six steps of the hand-over chain, in the
// order of their label bp.openova.io/cutover-order.
var zeroTouchHandoverSteps = []string{
	"harbor-prewarm", "registry-pivot", "upstream-flip",
	"ownership-pivot", "parent-release", "egress-block-test",
}

// zeroTouchHandoverCheck is check SOV-G02. now and sleep are the clock of the
// wait; limit and interval bound it.
type zeroTouchHandoverCheck struct {
	now      func() time.Time
	sleep    func(context.Context, time.Duration) error
	limit    time.Duration
	interval time.Duration
}

func init() {
	RegisterCheck(zeroTouchHandoverCheck{now: time.Now, sleep: zeroTouchHandoverSleep,
		limit: zeroTouchHandoverLimit, interval: zeroTouchHandoverInterval})
}

func (zeroTouchHandoverCheck) ID() string { return zeroTouchHandoverID }

// zeroTouchHandoverSleep waits d, or until ctx ends.
func zeroTouchHandoverSleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// zeroTouchHandoverStatus is the last read of the status record and where it
// was read; data is nil while no read succeeded.
type zeroTouchHandoverStatus struct {
	data  map[string]string
	where string
}

// Run waits for the hand-over once; every later step judges the last read.
func (c zeroTouchHandoverCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	n := 1
	var created time.Time
	checkStep(rec, zeroTouchHandoverID, n, "the deployment record of the create call answers", func(ev Evidence) error {
		t, err := zeroTouchHandoverCreated(ctx, cc, ev)
		created = t
		return err
	})
	var status zeroTouchHandoverStatus
	n++
	checkStep(rec, zeroTouchHandoverID, n, "the Sovereign is Independent within "+c.limit.String()+" of the create call", func(ev Evidence) error {
		var err error
		status, err = c.await(ctx, cc.Regions, created, ev)
		asked := 0
		if cc.Deploy != nil {
			asked = cc.Deploy.HoldHours
		}
		return errors.Join(err, zeroTouchHoldAsRequested(status.data, asked, ev))
	})
	n++
	checkStep(rec, zeroTouchHandoverID, n, "the hand-over chain is complete", func(ev Evidence) error {
		v, err := status.value("cutoverComplete", ev)
		if err != nil {
			return err
		}
		if v != "true" {
			return fmt.Errorf("cutoverComplete is %q, not \"true\"", v)
		}
		return nil
	})
	for i, region := range cc.Regions {
		title := "the egress hold passed in region " + region.ID
		if i == 0 {
			title = "the six hand-over steps succeeded and the egress hold passed in region " + region.ID
		}
		n++
		checkStep(rec, zeroTouchHandoverID, n, title, func(ev Evidence) error {
			return status.region(i == 0, region.ID, ev)
		})
	}
	if len(cc.Regions) < 2 {
		n++
		checkStep(rec, zeroTouchHandoverID, n, "the egress hold passed in the second region", func(Evidence) error {
			return fmt.Errorf("not measured: the run names %d regions, and journey L1 creates a two-region Sovereign", len(cc.Regions))
		})
	}
	n++
	checkStep(rec, zeroTouchHandoverID, n, "the record holds only the create call: no retry call", func(ev Evidence) error {
		return zeroTouchRetryCalls(ctx, cc, ev)
	})
	return nil
}

// zeroTouchHandoverCreated reads the deployment record of the run and returns
// its startedAt, the time of the create call.
func zeroTouchHandoverCreated(ctx context.Context, cc *CheckContext, ev Evidence) (time.Time, error) {
	if cc.API == nil {
		return time.Time{}, errors.New("not measured: the run has no console session, so the deployment record cannot be read")
	}
	if cc.Deploy == nil || cc.Deploy.ID == "" {
		return time.Time{}, errors.New("not measured: the run names no deployment")
	}
	path := "/api/v1/deployments/" + url.PathEscape(cc.Deploy.ID)
	ev["source"] = "GET " + path
	var record struct {
		ID        string `json:"id"`
		StartedAt string `json:"startedAt"`
	}
	if _, err := cc.API.Get(ctx, path, &record); err != nil {
		return time.Time{}, fmt.Errorf("not measured: the deployment record could not be read: %w", err)
	}
	ev["id"], ev["startedAt"] = record.ID, record.StartedAt
	if record.ID != cc.Deploy.ID {
		return time.Time{}, fmt.Errorf("the record answers for deployment %q, not %q", record.ID, cc.Deploy.ID)
	}
	t, err := time.Parse(time.RFC3339, record.StartedAt)
	if err != nil {
		return time.Time{}, fmt.Errorf("startedAt of the deployment record is %q, not a time", record.StartedAt)
	}
	if t.IsZero() {
		return time.Time{}, fmt.Errorf("startedAt of the deployment record is %q, the zero time, not the time of a create call", record.StartedAt)
	}
	return t, nil
}

// await reads the status record of the primary region until it reads phase
// Independent or the limit after created has passed, and judges when the
// hand-over ended. Without created (the record was not read) the limit counts
// from the first read. A read that fails does not end the wait: a region can
// be out of reach for a moment during the hand-over.
func (c zeroTouchHandoverCheck) await(ctx context.Context, regions []kube.Region, created time.Time, ev Evidence) (zeroTouchHandoverStatus, error) {
	var last zeroTouchHandoverStatus
	if len(regions) == 0 {
		return last, errors.New("not measured: the run names no region")
	}
	primary := regions[0]
	last.where = "region " + primary.ID + " catalyst/self-sovereign-cutover-status"
	ev["source"] = last.where
	from, origin := created, "startedAt of the deployment record"
	if from.IsZero() {
		from, origin = c.now(), "the first read: the record gave no startedAt"
	}
	deadline := from.Add(c.limit)
	ev["limit_from"], ev["deadline"] = origin, deadline.UTC().Format(time.RFC3339)
	var lastErr, pauseErr error
	for reads := 1; ; reads++ {
		cm, ok, err := getNamed(ctx, primary, "configmaps", "catalyst", "self-sovereign-cutover-status")
		switch {
		case err != nil:
			lastErr = err
		case !ok:
			lastErr = fmt.Errorf("the ConfigMap %s does not exist", last.where)
		default:
			lastErr, last.data = nil, stringValues(cm.Get("data"))
			// A pause that cannot be read whole gives no time: the limit stays, and the end fails on it.
			var pause time.Duration
			pause, pauseErr = zeroTouchHandoverPause(last.data)
			deadline = from.Add(c.limit + pause)
			if pause > 0 {
				ev["release_pause"], ev["deadline"] = pause.String(), deadline.UTC().Format(time.RFC3339)
			}
		}
		ev["reads"] = reads
		if wait := last.data["ownerWait"]; lastErr == nil && wait != "" {
			ev["ownerWait"] = wait
			return last, fmt.Errorf("the hand-over waits for an act of the owner: %s", wait)
		}
		if lastErr == nil && last.data["phase"] == zeroTouchHandoverIndependent {
			ev["phase"], ev["read_at"] = zeroTouchHandoverIndependent, c.now().UTC().Format(time.RFC3339)
			return last, zeroTouchHandoverEnded(last.data, created, deadline, ev)
		}
		if !c.now().Before(deadline) {
			return last, errors.Join(c.timedOut(last, lastErr, ev), pauseErr)
		}
		if err := c.sleep(ctx, c.interval); err != nil {
			return last, fmt.Errorf("the wait for phase %s ended: %w", zeroTouchHandoverIndependent, err)
		}
	}
}

// timedOut says what the status record read when the limit passed.
func (c zeroTouchHandoverCheck) timedOut(last zeroTouchHandoverStatus, lastErr error, ev Evidence) error {
	if last.data == nil {
		return fmt.Errorf("not measured: the status record was never read within %s: %w", c.limit, lastErr)
	}
	phase, ok := last.data["phase"]
	if !ok {
		phase = "absent (Bootstrapping)"
	}
	ev["phase"] = phase
	limit := c.limit.String()
	if pause, ok := ev["release_pause"]; ok {
		limit += fmt.Sprintf(" and the recorded pause of %v", pause)
	}
	err := fmt.Errorf("phase is %s, not %s, %s after the create call (current step %q, failed step %q, last error %q)",
		phase, zeroTouchHandoverIndependent, limit, last.data["currentStep"], last.data["failedStep"], last.data["lastError"])
	if lastErr != nil {
		return errors.Join(err, fmt.Errorf("the last read failed: %w", lastErr))
	}
	return err
}

// zeroTouchHandoverEnded judges cutoverFinishedAt, the time the hand-over
// ended, which the sequencer writes in the same write as phase Independent: it
// must lie after the create call and not after the deadline. When the record
// gave no create time (created is zero) only the deadline is judged. A recorded
// pause must be whole (zeroTouchHandoverPause) and lie between the two: the
// deadline counts it as waited, so one that was not waited out would hide as
// much of the hand-over's own time.
func zeroTouchHandoverEnded(data map[string]string, created, deadline time.Time, ev Evidence) error {
	v, ok := data["cutoverFinishedAt"]
	if !ok {
		return fmt.Errorf("not measured: the status record reads phase %s but holds no cutoverFinishedAt, so when the hand-over ended is not known", zeroTouchHandoverIndependent)
	}
	ev["cutoverFinishedAt"] = v
	finished, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return fmt.Errorf("cutoverFinishedAt of the status record is %q, not a time", v)
	}
	if !created.IsZero() && !finished.After(created) {
		return fmt.Errorf("the hand-over ended at %s, not after the create call at %s: the status record is of an earlier Sovereign",
			v, created.UTC().Format(time.RFC3339))
	}
	pause, err := zeroTouchHandoverPause(data)
	if err != nil {
		return err
	}
	if pause > 0 {
		// Both parsed in zeroTouchHandoverPause.
		started, _ := time.Parse(time.RFC3339, data[zeroTouchHoldStarted])
		until, _ := time.Parse(time.RFC3339, data[zeroTouchHoldUntil])
		ev[zeroTouchHoldStarted], ev[zeroTouchHoldUntil] = data[zeroTouchHoldStarted], data[zeroTouchHoldUntil]
		if !created.IsZero() && started.Before(created) {
			return fmt.Errorf("the recorded pause began at %s, before the create call at %s: the status record is of an earlier Sovereign",
				data[zeroTouchHoldStarted], created.UTC().Format(time.RFC3339))
		}
		if finished.Before(until) {
			return fmt.Errorf("the hand-over ended at %s, before its recorded pause was over at %s: somebody ended the pause, or the record is not true",
				v, data[zeroTouchHoldUntil])
		}
	}
	if finished.After(deadline) {
		return fmt.Errorf("the hand-over ended at %s, after the deadline %s", v, deadline.UTC().Format(time.RFC3339))
	}
	return nil
}

// The keys under which the engine records, once, the pause of an installation
// that asked for one, when the step before the parent's release has succeeded.
const (
	zeroTouchHoldStarted   = "releaseHold.startedAt"
	zeroTouchHoldUntil     = "releaseHold.until"
	zeroTouchHoldRequested = "releaseHold.requestedHours"
)

// zeroTouchHoldMaxHours is the longest pause a deployment request may ask for.
const zeroTouchHoldMaxHours = 24

// zeroTouchHandoverPause returns the pause the status record holds: until less
// startedAt, 0 when the record holds none of the three keys (the installation
// asked for no pause). An error means the pause may not be subtracted: a key is
// missing or cannot be read, or the pause is longer than the hours requested.
func zeroTouchHandoverPause(data map[string]string) (time.Duration, error) {
	keys := []string{zeroTouchHoldStarted, zeroTouchHoldUntil, zeroTouchHoldRequested}
	missing := []string{}
	for _, k := range keys {
		if data[k] == "" {
			missing = append(missing, k)
		}
	}
	if len(missing) == len(keys) {
		return 0, nil
	}
	if len(missing) > 0 {
		return 0, fmt.Errorf("the recorded pause is not whole: the status record holds no %s", missing[0])
	}
	hours, err := strconv.Atoi(data[zeroTouchHoldRequested])
	if err != nil || hours < 1 || hours > zeroTouchHoldMaxHours {
		return 0, fmt.Errorf("%s is %q, not a whole number of hours from 1 to %d", zeroTouchHoldRequested, data[zeroTouchHoldRequested], zeroTouchHoldMaxHours)
	}
	times := [2]time.Time{}
	for i, k := range keys[:2] {
		if times[i], err = time.Parse(time.RFC3339, data[k]); err != nil {
			return 0, fmt.Errorf("%s of the status record is %q, not a time", k, data[k])
		}
	}
	pause, requested := times[1].Sub(times[0]), time.Duration(hours)*time.Hour
	if pause <= 0 {
		return 0, fmt.Errorf("the recorded pause ends at %s, not after its start at %s", data[zeroTouchHoldUntil], data[zeroTouchHoldStarted])
	}
	if pause > requested {
		return 0, fmt.Errorf("the recorded pause of %s is longer than the %s requested", pause, requested)
	}
	return pause, nil
}

// zeroTouchHoldAsRequested holds the pause of the status record data against
// asked, the hours of the create request (0: it asked for none, or the run was
// not told). A record that cannot be read whole is zeroTouchHandoverPause's to
// name; one without a pause is judged once the hand-over has ended.
func zeroTouchHoldAsRequested(data map[string]string, asked int, ev Evidence) error {
	pause, err := zeroTouchHandoverPause(data)
	if err != nil || (pause == 0 && (asked == 0 || data["phase"] != zeroTouchHandoverIndependent)) {
		return nil
	}
	ev["hold_hours_requested"] = asked
	switch {
	case asked == 0:
		return fmt.Errorf("the status record holds a pause of %s, and the run names no hours of the create request to hold it against (--hold-hours)", pause)
	case pause == 0:
		return fmt.Errorf("the create request asked for a pause of %d hours, and the status record holds none", asked)
	case pause != time.Duration(asked)*time.Hour || data[zeroTouchHoldRequested] != strconv.Itoa(asked):
		return fmt.Errorf("the status record holds a pause of %s for %s requested hours, and the create request asked for %d", pause, data[zeroTouchHoldRequested], asked)
	}
	return nil
}

// parseHoldHours reads the value of --hold-hours; empty is 0.
func parseHoldHours(v string) (int, error) {
	if v == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > zeroTouchHoldMaxHours {
		return 0, fmt.Errorf("--hold-hours is %q, not a whole number of hours from 1 to %d", v, zeroTouchHoldMaxHours)
	}
	return n, nil
}

// value is key of the last read of the status record.
func (s zeroTouchHandoverStatus) value(key string, ev Evidence) (string, error) {
	if s.data == nil {
		return "", errors.New("not measured: the status record was never read")
	}
	ev["source"] = s.where
	v, ok := s.data[key]
	if !ok {
		return "", fmt.Errorf("the status record holds no %s", key)
	}
	ev[key] = v
	return v, nil
}

// zeroTouchHandoverRegionKey is the key under which cutover step 08 writes the
// verdict of the region whose SOVEREIGN_REGION_KEY is id: the suite's region id.
func zeroTouchHandoverRegionKey(id string) string {
	return "step.egress-block-test.region." + id + ".result"
}

// region judges one region of the run: in the primary region the six steps
// under step.<name>.result, and in every region the verdict step 08 wrote for
// it under zeroTouchHandoverRegionKey.
func (s zeroTouchHandoverStatus) region(primary bool, id string, ev Evidence) error {
	if s.data == nil {
		return errors.New("not measured: the status record was never read")
	}
	ev["source"], ev["region"] = s.where, id
	var errs []error
	if primary {
		errs = append(errs, s.steps(ev))
	}
	key := zeroTouchHandoverRegionKey(id)
	v, ok := s.data[key]
	if !ok {
		return errors.Join(append(errs, fmt.Errorf("%s is not recorded", key))...)
	}
	ev[key] = v
	if v != "success" {
		errs = append(errs, fmt.Errorf("%s is %q, not success", key, v))
	}
	return errors.Join(errs...)
}

// steps judges the results of the six steps under step.<name>.result.
func (s zeroTouchHandoverStatus) steps(ev Evidence) error {
	results := map[string]string{}
	var errs []error
	for _, step := range zeroTouchHandoverSteps {
		key := "step." + step + ".result"
		v, ok := s.data[key]
		if !ok {
			errs = append(errs, fmt.Errorf("%s is not recorded", key))
			continue
		}
		results[step] = v
		if v != "success" {
			errs = append(errs, fmt.Errorf("%s is %q, not success", key, v))
		}
	}
	ev["results"] = results
	return errors.Join(errs...)
}
