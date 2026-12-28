package ownerkey

import (
	"context"
	"errors"
	"fmt"
	"maps"

	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// The CronJob that replaces the cloud key. It ends at once while a notice
// stands, so an act of the owner starts one Job from it.
const (
	replacementNamespace = "catalyst"
	replacementCronJob   = "cloud-key-replacement"
	fromCronJobLabel     = "catalyst.openova.io/from-cronjob"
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

type cronReplacement struct {
	core func() (kubernetes.Interface, error)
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

// Start does what `kubectl create job --from=cronjob` does: the labels of the
// template are what the admission policy lets a Job in by, and the owner
// reference puts the run into the history of the CronJob and removes it with it.
func (c cronReplacement) Start(ctx context.Context) error {
	client, cron, err := c.cronJob(ctx)
	if err != nil {
		return err
	}
	template := cron.Spec.JobTemplate
	labels, annotations := map[string]string{}, map[string]string{}
	maps.Copy(labels, template.Labels)
	maps.Copy(annotations, template.Annotations)
	labels[fromCronJobLabel] = cron.Name
	annotations["cronjob.kubernetes.io/instantiate"] = "manual"
	if _, err := client.BatchV1().Jobs(replacementNamespace).Create(ctx, &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: cron.Name + "-manual-", Namespace: replacementNamespace, Labels: labels, Annotations: annotations,
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "CronJob", Name: cron.Name, UID: cron.UID}},
		},
		Spec: template.Spec,
	}, metav1.CreateOptions{}); err != nil {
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
