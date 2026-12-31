package ownerkey

import (
	"context"
	"errors"
	"fmt"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

// The CronJob that replaces the cloud key. It ends at once while a notice
// stands, so an act of the owner starts one Job from it.
const (
	replacementNamespace = "catalyst"
	replacementCronJob   = "cloud-key-replacement"
)

// ErrNoReplacement: this Sovereign has no job that replaces the cloud key.
var ErrNoReplacement = errors.New("the job that replaces the cloud key is not installed")

// Replacement is the job that replaces the cloud key.
type Replacement interface {
	// Running tells whether a run works now; ErrNoReplacement when there is no job.
	Running(ctx context.Context) (bool, error)
	// Start starts one run.
	Start(ctx context.Context) error
}

// RunNow makes one Job from a CronJob: the act behind "Run now".
type RunNow func(ctx context.Context, namespace, cronJob string) error

// RunNowBy is RunNow by the platform's one function that makes a Job from a
// CronJob. A run made in the same second is the run that was asked for.
func RunNowBy(client func() (dynamic.Interface, error), create func(ctx context.Context, dyn dynamic.Interface, namespace, cronJob string, now time.Time) (string, error)) RunNow {
	return func(ctx context.Context, namespace, cronJob string) error {
		dyn, err := client()
		if err != nil {
			return err
		}
		if _, err := create(ctx, dyn, namespace, cronJob, time.Now().UTC()); !apierrors.IsAlreadyExists(err) {
			return err
		}
		return nil
	}
}

type cronReplacement struct {
	core func() (kubernetes.Interface, error)
	run  RunNow
}

func (c cronReplacement) cronJob(ctx context.Context) (kubernetes.Interface, *batchv1.CronJob, error) {
	client, err := c.core()
	if err != nil {
		return nil, nil, err
	}
	cron, err := client.BatchV1().CronJobs(replacementNamespace).Get(ctx, replacementCronJob, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil, ErrNoReplacement
	}
	if err != nil {
		return nil, nil, fmt.Errorf("read CronJob %s: %w", replacementCronJob, err)
	}
	return client, cron, nil
}

func (c cronReplacement) Running(ctx context.Context) (bool, error) {
	client, cron, err := c.cronJob(ctx)
	if err != nil {
		return false, err
	}
	jobs, err := client.BatchV1().Jobs(replacementNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return false, fmt.Errorf("list the runs of %s: %w", replacementCronJob, err)
	}
	for i := range jobs.Items {
		if ownedBy(&jobs.Items[i], cron) && !ended(&jobs.Items[i]) {
			return true, nil
		}
	}
	return false, nil
}

// Start starts one run of the CronJob, as "Run now" does.
func (c cronReplacement) Start(ctx context.Context) error {
	if _, _, err := c.cronJob(ctx); err != nil {
		return err
	}
	if err := c.run(ctx, replacementNamespace, replacementCronJob); err != nil {
		return fmt.Errorf("start a run of %s: %w", replacementCronJob, err)
	}
	return nil
}

func ownedBy(job *batchv1.Job, cron *batchv1.CronJob) bool {
	for _, ref := range job.OwnerReferences {
		if ref.Kind == "CronJob" && ref.Name == cron.Name {
			return true
		}
	}
	return false
}

func ended(job *batchv1.Job) bool {
	for _, c := range job.Status.Conditions {
		if (c.Type == batchv1.JobComplete || c.Type == batchv1.JobFailed) && c.Status == "True" {
			return true
		}
	}
	return false
}
