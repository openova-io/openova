package suite

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check SOV-G13, cloud credential rotation on schedule and on request: the
// primary region rotates the cloud credential of the Sovereign by itself.
//
//  1. The primary region (the first) runs the CronJob
//     catalyst/credential-rotation (clusters/_template/infrastructure/base/
//     credential-rotation.yaml), not suspended, with a schedule, whose
//     container runs sovereign-ops rotate-credential. No other region has
//     it: the layer that carries it is applied in the primary region only.
//  2. A rotation is requested: the check creates the Job
//     credential-rotation-sov-g13-<time of the request> from the CronJob, the
//     way a rotation on request does, and reads the Job every
//     credentialRotationEvery for up to credentialRotationSettle. Complete
//     passes; Failed fails with the reason and message of the condition; a
//     Job that is gone fails. A pack or a key with nothing to rotate ends the
//     Job as Complete too: what the run did is clause 3's to say.
//  3. The status ConfigMap catalyst/self-sovereign-cutover-status tells one of
//     two states (decision record 0060). Where the Sovereign replaces its own
//     key (the mark says that the key serves it alone, and the pack has the
//     calls), the last replacement, which the request started, brought every
//     reader to its new key: cloudKey.replacedAt is recorded and
//     cloudKey.fingerprints name a key in use that is not the old one. On every
//     other Sovereign cloudKey.notice tells its owner why the key stays, with a
//     reason and the pack. In both, rotation.lastError is empty.
//
// A list, ConfigMap or key the check cannot read fails the step that needs
// it; an absent value is never read as a pass. The check writes one Job; the
// CronJob keeps at most three finished Jobs (failedJobsHistoryLimit,
// successfulJobsHistoryLimit), Jobs made from it included.
const credentialRotationID = "SOV-G13"

const (
	credentialRotationNamespace = "catalyst"
	rotationCronJobName         = "credential-rotation"
	rotationCommandName         = "rotate-credential"
	credentialRotationStatus    = "self-sovereign-cutover-status"
	credentialRotationError     = "rotation.lastError"
)

// credentialRotationSettle bounds the wait for the requested Job, and then the
// wait for the replacement it started: a new key that the cloud takes to every
// place, one move per region and one exchange per node.
const credentialRotationSettle, credentialRotationEvery = 90 * time.Minute, 30 * time.Second

// credentialRotationCheck is check SOV-G13. kubectl creates the Job
// (kube.Region.Run), get reads lists (kube.Region.GetList), now is the clock
// of the request; settle and every bound the wait for the Job, and a zero
// settle reads it once.
type credentialRotationCheck struct {
	kubectl       kubectlFunc
	get           func(kube.Region, context.Context, string, string, ...string) ([]kube.Object, error)
	now           func() time.Time
	settle, every time.Duration
}

func init() {
	RegisterCheck(credentialRotationCheck{kubectl: kube.Region.Run, get: kube.Region.GetList, now: time.Now,
		settle: credentialRotationSettle, every: credentialRotationEvery})
}

func (credentialRotationCheck) ID() string { return credentialRotationID }

func (c credentialRotationCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return fmt.Errorf("the Sovereign has no region")
	}
	primary := cc.Regions[0]
	checkStep(rec, credentialRotationID, 1, "the primary region "+primary.ID+" alone runs the CronJob "+
		credentialRotationNamespace+"/"+rotationCronJobName, func(ev Evidence) error {
		return c.schedule(ctx, cc.Regions, ev)
	})
	requested := c.now().UTC().Truncate(time.Second)
	job := rotationCronJobName + "-sov-g13-" + requested.Format("20060102t150405z")
	checkStep(rec, credentialRotationID, 2, "a rotation requested in region "+primary.ID+" (Job "+job+") completes", func(ev Evidence) error {
		return c.request(ctx, primary, job, ev)
	})
	checkStep(rec, credentialRotationID, 3, "the ConfigMap "+credentialRotationNamespace+"/"+credentialRotationStatus+" of region "+
		primary.ID+" records the replaced key, or why it stays", func(ev Evidence) error {
		return c.recorded(ctx, primary, ev)
	})
	return nil
}

// schedule asserts clause 1.
func (c credentialRotationCheck) schedule(ctx context.Context, regions []kube.Region, ev Evidence) error {
	for i, region := range regions {
		list, err := c.get(region, ctx, "cronjobs", credentialRotationNamespace)
		if err != nil {
			return err
		}
		idx := slices.IndexFunc(list, func(o kube.Object) bool { return o.Name() == rotationCronJobName })
		switch {
		case i > 0 && idx >= 0:
			return fmt.Errorf("region %s runs the CronJob %s/%s; only the primary region rotates the credential",
				region.ID, credentialRotationNamespace, rotationCronJobName)
		case i > 0:
			continue
		case idx < 0:
			return fmt.Errorf("region %s has no CronJob %s/%s", region.ID, credentialRotationNamespace, rotationCronJobName)
		}
		cron := list[idx]
		ev["schedule"] = cron.Str("spec", "schedule")
		if cron.Str("spec", "schedule") == "" {
			return fmt.Errorf("the CronJob %s has no schedule", rotationCronJobName)
		}
		if suspend, _ := cron.Get("spec", "suspend").(bool); suspend {
			return fmt.Errorf("the CronJob %s is suspended", rotationCronJobName)
		}
		runs := false
		for _, ctr := range cron.Objects("spec", "jobTemplate", "spec", "template", "spec", "containers") {
			args, _ := ctr.Get("args").([]any)
			runs = runs || (len(args) > 0 && args[0] == rotationCommandName)
		}
		if !runs {
			return fmt.Errorf("no container of the CronJob %s runs sovereign-ops %s", rotationCronJobName, rotationCommandName)
		}
	}
	return nil
}

// request asserts clause 2.
func (c credentialRotationCheck) request(ctx context.Context, region kube.Region, job string, ev Evidence) error {
	ev["job"] = job
	if out, err := c.kubectl(region, ctx, nil, "-n", credentialRotationNamespace, "create", "job", job,
		"--from=cronjob/"+rotationCronJobName); err != nil {
		return fmt.Errorf("the rotation cannot be requested: %w: %s", err, strings.TrimSpace(string(out)))
	}
	reads := 0
	_, err := poll(ctx, c.settle, c.every, func() (bool, string, error) {
		reads++
		list, err := c.get(region, ctx, "jobs", credentialRotationNamespace)
		if err != nil {
			return false, "", err
		}
		idx := slices.IndexFunc(list, func(o kube.Object) bool { return o.Name() == job })
		if idx < 0 {
			return false, "", fmt.Errorf("the Job %s is gone", job)
		}
		if status, _, _, ok := list[idx].Condition("Complete"); ok && status == "True" {
			return true, "", nil
		}
		if status, reason, message, ok := list[idx].Condition("Failed"); ok && status == "True" {
			return false, "", fmt.Errorf("the Job %s failed: %s: %s", job, reason, message)
		}
		return false, fmt.Sprintf("the Job %s runs (%d active)", job, list[idx].Int("status", "active")), nil
	})
	ev["reads"] = reads
	return err
}

// recorded asserts clause 3.
func (c credentialRotationCheck) recorded(ctx context.Context, region kube.Region, ev Evidence) error {
	_, err := poll(ctx, c.settle, c.every, func() (bool, string, error) {
		data, err := ownKeyCheck{get: c.get}.data(ctx, region, credentialRotationNamespace, credentialRotationStatus)
		if err != nil {
			return false, "", err
		}
		if msg := ownKeyText(data, credentialRotationError); msg != "" {
			return false, "", fmt.Errorf("%s is %q", credentialRotationError, msg)
		}
		shared, text := ownKeyText(data, ownKeyShared), ownKeyText(data, ownKeyNoticeKey)
		ev[ownKeyShared], ev[ownKeyNoticeKey] = shared, text
		var notice struct{ Reason, Provider string }
		if text != "" {
			if err := json.Unmarshal([]byte(text), &notice); err != nil || notice.Reason == "" || notice.Provider == "" {
				return false, "", fmt.Errorf("%s names no reason or no pack: %q", ownKeyNoticeKey, text)
			}
		}
		if shared == "false" && notice.Reason != "no-api" {
			// The CronJob of the replacement goes on until the readers moved.
			if err := ownKeyReplaced(data, ev); err != nil {
				return false, err.Error(), nil
			}
			return true, "", nil
		}
		if text == "" {
			return false, fmt.Sprintf("%s is missing: nothing tells the owner why the key stays (%s is %q)", ownKeyNoticeKey, ownKeyShared, shared), nil
		}
		return true, "", nil
	})
	return err
}
