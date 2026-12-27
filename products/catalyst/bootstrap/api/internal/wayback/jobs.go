package wayback

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const (
	// StepLabel names the step on every Job of the chain.
	StepLabel = "cutover.openova.io/step"
	// GitStep is the step name of the Job that takes the flip back in Git.
	GitStep = flipStep + "-back"

	flipStep    = "upstream-flip"
	releaseStep = "parent-release"
)

// settlePoll is the time between two looks at the Jobs; tests shorten it.
var settlePoll = 5 * time.Second

// Jobs looks at the Jobs of the chain. The status record is not enough: after a
// restart of the engine the row of the running step is empty while its Job runs.
type Jobs struct {
	Core  kubernetes.Interface
	NS    string
	Bound time.Duration // how long Settle waits for the running step
}

// look tells whether the release from the parent has a Job in any state, and
// the steps whose Jobs still run. The way back's own Job is adopted, not awaited.
func (j Jobs) look(ctx context.Context) (released bool, running []string, err error) {
	list, err := j.Core.BatchV1().Jobs(j.NS).List(ctx, metav1.ListOptions{LabelSelector: StepLabel})
	if err != nil {
		return false, nil, fmt.Errorf("the Jobs of the chain cannot be read: %w", err)
	}
	for i := range list.Items {
		job := &list.Items[i]
		step := job.Labels[StepLabel]
		released = released || step == releaseStep
		if step != GitStep && !ended(job) {
			running = append(running, step)
		}
	}
	slices.Sort(running)
	return released, slices.Compact(running), nil
}

func ended(job *batchv1.Job) bool {
	return slices.ContainsFunc(job.Status.Conditions, func(c batchv1.JobCondition) bool {
		return c.Status == corev1.ConditionTrue && (c.Type == batchv1.JobComplete || c.Type == batchv1.JobFailed)
	})
}

// Released tells whether the release from the parent was ever started.
func (j Jobs) Released(ctx context.Context) (bool, error) {
	released, _, err := j.look(ctx)
	return released, err
}

// Settle waits until no step of the chain runs any more, so that none can
// change Git or the nodes behind the way back. It answers true at once when the
// release from the parent has started.
func (j Jobs) Settle(ctx context.Context) (released bool, err error) {
	end := time.Now().Add(j.Bound)
	for {
		released, running, err := j.look(ctx)
		if released || err == nil && len(running) == 0 {
			return released, nil
		}
		if !time.Now().Before(end) {
			if err == nil {
				err = fmt.Errorf("step %s still runs after %s; nothing was changed", strings.Join(running, ", "), j.Bound)
			}
			return false, err
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(settlePoll):
		}
	}
}
