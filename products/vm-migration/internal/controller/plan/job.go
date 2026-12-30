// Package plan validates a MigrationPlan against the facts of its machines: a
// describe Job reads the facts from the source, and the plan carries, per
// machine, the concerns of the closed list.
//
// A describe Job is kept 3600 seconds after it ends (its TTL). A plan that
// settled on its answer reads no Job again until something it was validated
// against changes. A plan that did not settle, because the source failed or
// left no answer, keeps its Unknown verdict while the Job is kept; when the TTL
// removes the Job, the removal reaches the plan through the Job it owns and the
// next reconcile starts the Job again. A failing source is therefore asked at
// most once an hour per plan.
package plan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"unicode/utf8"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
	"github.com/openova-io/openova/products/vm-migration/internal/jobs"
	"github.com/openova-io/openova/products/vm-migration/internal/validate"
)

const (
	// ReasonPending says a Job that reads the source runs.
	ReasonPending = "Pending"
	// ReasonSourceUnreadable says the source could not be read.
	ReasonSourceUnreadable = "SourceUnreadable"

	// maxMessage is the most bytes a condition message holds.
	maxMessage = 1000
	// maxLog is the most bytes of a pod log read for an answer line.
	maxLog = 16 << 20

	jobNameLabel             = "batch.kubernetes.io/job-name"
	controllerUIDLabel       = "batch.kubernetes.io/controller-uid"
	legacyJobNameLabel       = "job-name"
	legacyControllerUIDLabel = "controller-uid"
)

// Config is what the plan reconciler and the machines endpoint are configured
// with.
type Config struct {
	// Namespace is the one namespace watched.
	Namespace string
	// WorkerImage is the vmcopy image the Jobs run.
	WorkerImage string
	// WorkerPool is the node pool the Jobs run on.
	WorkerPool string
	// WriterRegion is the region the machines may land in.
	WriterRegion string
	// RegistryHost is the registry of the landing images.
	RegistryHost string
	// Landing is the landing route of cloud servers.
	Landing validate.Landing
	// Database matches the names of machines that look like databases; the
	// controller's configuration sets it, validate.DefaultDatabasePattern
	// unless the chart names another.
	Database string
}

// Logs reads the log of a container of a pod.
type Logs interface {
	Log(ctx context.Context, namespace, pod, container string) ([]byte, error)
}

// PodLogs reads pod logs through the Kubernetes API.
type PodLogs struct {
	Clientset kubernetes.Interface
}

// Log returns at most maxLog bytes of the log of the container.
func (l PodLogs) Log(ctx context.Context, namespace, pod, container string) ([]byte, error) {
	limit := int64(maxLog)
	return l.Clientset.CoreV1().Pods(namespace).GetLogs(pod, &corev1.PodLogOptions{Container: container, LimitBytes: &limit}).DoRaw(ctx)
}

// Answer is what a Job that read the source answered: the data of its result
// and the log of its pod, which carries the answer line.
type Answer struct {
	Data json.RawMessage
	Log  []byte
}

// Asker runs the Jobs that read the source and reads their answers.
type Asker struct {
	Client client.Client
	Pods   client.Reader
	Logs   Logs
	Config Config
}

// Ask runs the Job of step for hashKey and reads its answer. The Job is
// controlled by owner, or by nothing when owner is nil. Without an answer it
// returns nil and the reason and message of an Unknown verdict: the Job runs,
// or the source could not be read.
func (a Asker) Ask(ctx context.Context, owner client.Object, sp *migrationv1alpha1.SourceProvider, hashKey, step string, deadline int64, args []string) (*Answer, string, string, error) {
	name := jobs.JobName(hashKey, step)
	the := "the " + step + " Job " + name
	job := &batchv1.Job{}
	err := a.Client.Get(ctx, client.ObjectKey{Namespace: a.Config.Namespace, Name: name}, job)
	if apierrors.IsNotFound(err) {
		job = jobs.Render(jobs.RoleSource, step, jobs.Inputs{
			Namespace:       a.Config.Namespace,
			HashKey:         hashKey,
			Provider:        sp.Name,
			Image:           a.Config.WorkerImage,
			Pool:            a.Config.WorkerPool,
			DeadlineSeconds: deadline,
			Args:            args,
		})
		if owner != nil {
			if err := controllerutil.SetControllerReference(owner, job, a.Client.Scheme()); err != nil {
				return nil, "", "", err
			}
		}
		if err := a.Client.Create(ctx, job); err != nil && !apierrors.IsAlreadyExists(err) {
			return nil, "", "", err
		}
		return nil, ReasonPending, the + " was started", nil
	}
	if err != nil {
		return nil, "", "", err
	}
	if (owner == nil && metav1.GetControllerOf(job) != nil) || (owner != nil && !metav1.IsControlledBy(job, owner)) {
		return nil, ReasonSourceUnreadable, "the Job " + name + " is controlled by another object", nil
	}
	pod, err := newestPod(ctx, a.Pods, job)
	if err != nil {
		return nil, "", "", err
	}
	res, resErr := jobs.Result(pod)
	switch {
	case resErr == nil && res.OK:
		log, err := a.Logs.Log(ctx, pod.Namespace, pod.Name, jobs.Container)
		if err != nil {
			return nil, "", "", fmt.Errorf("reading the log of pod %s: %w", pod.Name, err)
		}
		return &Answer{Data: res.Data, Log: log}, "", "", nil
	case resErr == nil:
		return nil, ReasonSourceUnreadable, fmt.Sprintf("%s could not read the source: %s: %s", the, res.Error.Reason, res.Error.Message), nil
	case !errors.Is(resErr, jobs.ErrNoResult):
		return nil, ReasonSourceUnreadable, the + " left no result: " + resErr.Error(), nil
	case finished(job):
		return nil, ReasonSourceUnreadable, the + " finished without a result: " + resErr.Error(), nil
	}
	return nil, ReasonPending, the + " is running", nil
}

// NotReady says why the source of sp cannot be read yet, or "" when it can.
func NotReady(sp *migrationv1alpha1.SourceProvider) string {
	if sp.DeletionTimestamp != nil {
		return "provider " + sp.Name + " is being deleted"
	}
	c := meta.FindStatusCondition(sp.Status.Conditions, migrationv1alpha1.ConditionReady)
	switch {
	case c == nil || c.ObservedGeneration != sp.Generation:
		return fmt.Sprintf("provider %s has not been checked at its generation %d yet", sp.Name, sp.Generation)
	case c.Status != metav1.ConditionTrue:
		return fmt.Sprintf("provider %s is not Ready: %s: %s", sp.Name, c.Reason, c.Message)
	}
	return ""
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
