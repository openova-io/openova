package migration

import (
	"context"
	"fmt"
	"sort"
	"unicode/utf8"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
	"github.com/openova-io/openova/products/vm-migration/internal/jobs"
)

const (
	// maxMessage is the most bytes a condition or machine error message holds.
	maxMessage = 1000

	jobNameLabel             = "batch.kubernetes.io/job-name"
	controllerUIDLabel       = "batch.kubernetes.io/controller-uid"
	legacyJobNameLabel       = "job-name"
	legacyControllerUIDLabel = "controller-uid"

	// hostnameKey spreads the copy pods of one pool over its nodes.
	hostnameKey = "kubernetes.io/hostname"

	// stepLabel names the step of a Job's pod: the landing policy selects the
	// probe pods by it, and no hook pod.
	stepLabel = "migration.openova.io/step"
)

// startJob creates the Job of step for one machine unless it exists: the Job
// is rendered by the jobs package, controlled by the Migration, and prefers a
// node no other copy pod runs on. created is true only when this call made it.
func (r *MigrationReconciler) startJob(ctx context.Context, mig *migrationv1alpha1.Migration, role, step string, in jobs.Inputs) (bool, error) {
	return r.startJobEnv(ctx, mig, role, step, in, nil)
}

// startJobEnv is startJob with the environment of the container. An image and
// a deadline set in in are kept: a hook runs its own image for its own time.
func (r *MigrationReconciler) startJobEnv(ctx context.Context, mig *migrationv1alpha1.Migration, role, step string, in jobs.Inputs, env []corev1.EnvVar) (bool, error) {
	in.Namespace = r.Config.Namespace
	if in.Image == "" {
		in.Image = r.Config.WorkerImage
	}
	in.Pool = r.Config.WorkerPool
	if in.DeadlineSeconds == 0 {
		in.DeadlineSeconds = r.Config.DeadlineSeconds
	}
	in.VolumeMode = r.Config.VolumeMode
	in.Migration = mig.Name
	job := jobs.Render(role, step, in)
	if job == nil {
		return false, fmt.Errorf("the jobs package renders no Job for the role %q", role)
	}
	if len(env) > 0 {
		job.Spec.Template.Spec.Containers[0].Env = env
	}
	job.Spec.Template.Labels[stepLabel] = step
	job.Spec.Template.Spec.Affinity = &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{
		PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{
			Weight: 100,
			PodAffinityTerm: corev1.PodAffinityTerm{
				LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{jobs.LabelRole: jobs.RoleCopy}},
				TopologyKey:   hostnameKey,
			},
		}},
	}}
	if err := controllerutil.SetControllerReference(mig, job, r.Client.Scheme()); err != nil {
		return false, err
	}
	err := r.Client.Create(ctx, job)
	switch {
	case err == nil:
		return true, nil
	case apierrors.IsAlreadyExists(err):
		return false, nil
	default:
		return false, err
	}
}

// cut shortens a message to maxMessage bytes on a rune boundary.
func cut(message string) string {
	if len(message) <= maxMessage {
		return message
	}
	n := maxMessage
	for n > 0 && !utf8.RuneStart(message[n]) {
		n--
	}
	return message[:n]
}

// newestPod is the most recent pod of a Job, or nil when it has none. A pod
// counts only when it carries the Job's UID as well as its name: a pod left by
// an expired Job of the same name gives no answer.
func newestPod(ctx context.Context, r client.Reader, job *batchv1.Job) (*corev1.Pod, error) {
	var pods []corev1.Pod
	for _, labels := range []client.MatchingLabels{
		{jobNameLabel: job.Name, controllerUIDLabel: string(job.UID)},
		{legacyJobNameLabel: job.Name, legacyControllerUIDLabel: string(job.UID)},
	} {
		list := &corev1.PodList{}
		if err := r.List(ctx, list, client.InNamespace(job.Namespace), labels); err != nil {
			return nil, err
		}
		if len(list.Items) > 0 {
			pods = list.Items
			break
		}
	}
	if len(pods) == 0 {
		return nil, nil
	}
	sort.Slice(pods, func(i, j int) bool {
		return pods[j].CreationTimestamp.Before(&pods[i].CreationTimestamp)
	})
	return &pods[0], nil
}

// finished says the Job completed or failed.
func finished(job *batchv1.Job) bool {
	for _, c := range job.Status.Conditions {
		if (c.Type == batchv1.JobComplete || c.Type == batchv1.JobFailed) && c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}
