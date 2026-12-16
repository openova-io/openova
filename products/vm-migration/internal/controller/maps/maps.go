// Package maps reconciles NetworkMap and StorageMap objects.
//
// A map is Ready only when its provider is Ready, every source identifier it
// names exists in vSphere and, for a StorageMap, every StorageClass it names
// exists in the cluster. The reconcilers make no cloud call: one describe-refs
// Job per generation of the map and of its provider signs in to the source
// with the provider's login and leaves its answer in its termination message.
// They write the status of the maps and those Jobs, nothing else.
//
// A map is checked again when its spec changes, when its provider changes
// (through the field index ProviderField), when its Job changes or, for a
// StorageMap, when a StorageClass it names changes (through the field index
// StorageClassField). Never on a timer.
package maps

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
	"github.com/openova-io/openova/products/vm-migration/internal/jobs"
)

// ConditionReady is the condition that sums up a map.
const ConditionReady = migrationv1alpha1.ConditionReady

// Reasons of a condition that is true or not known yet. A source that could
// not be read is not known: it never counts as a missing identifier.
const (
	ReasonReady            = "Ready"
	ReasonPending          = "Pending"
	ReasonSourceUnreadable = "SourceUnreadable"
)

// The field indexes through which a change of a provider or a StorageClass
// finds the maps that name it.
const (
	ProviderField     = "spec.provider"
	StorageClassField = "spec.map.destination.storageClass"
)

// Config is what the reconcilers need to know about their installation.
type Config struct {
	// Namespace is the controller's namespace; maps elsewhere are left alone.
	Namespace string
	// WorkerImage is the vmcopy image, by digest.
	WorkerImage string
	// WorkerPool is the node pool worker pods select.
	WorkerPool string
}

const (
	refsStep = "describe-refs"
	// refsDeadline is the activeDeadlineSeconds of a describe-refs Job.
	refsDeadline = 600
	// unknownVLAN is the VLAN describe-refs answers for a network the source
	// does not know; maxVLAN is the highest VLAN identifier.
	unknownVLAN = -1
	maxVLAN     = 4095
	// maxMessage is the longest condition message written, in bytes.
	maxMessage = 1000
	// The labels of the job controller on the pods of a Job: its name and
	// its UID, under the current and the legacy keys.
	jobNameLabel             = "batch.kubernetes.io/job-name"
	controllerUIDLabel       = "batch.kubernetes.io/controller-uid"
	legacyJobNameLabel       = "job-name"
	legacyControllerUIDLabel = "controller-uid"
)

// refsData is the answer of describe-refs: the VLAN of every network
// (unknownVLAN when the source does not know it, 0 when it has none) and
// whether every datastore exists. A VLAN beyond int32 fails to decode.
type refsData struct {
	Networks   map[string]int32 `json:"networks"`
	Datastores map[string]bool  `json:"datastores"`
}

// mapProvider is the extractor of ProviderField.
func mapProvider(o client.Object) []string {
	switch m := o.(type) {
	case *migrationv1alpha1.NetworkMap:
		return []string{m.Spec.Provider}
	case *migrationv1alpha1.StorageMap:
		return []string{m.Spec.Provider}
	}
	return nil
}

// storageClasses is the extractor of StorageClassField: every StorageClass a
// StorageMap names, once each.
func storageClasses(o client.Object) []string {
	m, ok := o.(*migrationv1alpha1.StorageMap)
	if !ok {
		return nil
	}
	var names []string
	for _, e := range m.Spec.Map {
		if !slices.Contains(names, e.Destination.StorageClass) {
			names = append(names, e.Destination.StorageClass)
		}
	}
	return names
}

// requests are the maps of list in the controller's namespace whose field
// holds the name of o. A namespaced o elsewhere has none.
func requests(ctx context.Context, c client.Reader, list client.ObjectList, namespace, field string, o client.Object) []reconcile.Request {
	if o.GetNamespace() != "" && o.GetNamespace() != namespace {
		return nil
	}
	if err := c.List(ctx, list, client.InNamespace(namespace), client.MatchingFields{field: o.GetName()}); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "the maps that name an object could not be listed", "field", field, "name", o.GetName())
		return nil
	}
	items, err := meta.ExtractList(list)
	if err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "the maps that name an object could not be read", "field", field, "name", o.GetName())
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(items))
	for _, item := range items {
		a, err := meta.Accessor(item)
		if err != nil {
			continue
		}
		reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKey{Namespace: a.GetNamespace(), Name: a.GetName()}})
	}
	return reqs
}

// shared is what both reconcilers do the same way.
type shared struct {
	client client.Client
	// pods reads the pods of a Job straight from the API server: a pod cache
	// behind the Job's event could show a finished Job without its result,
	// and no timer would look again.
	pods   client.Reader
	config Config
	now    func() time.Time
}

// needPods refuses a reconciler without a pod reader: the cached client in its
// place could show a finished Job without its result.
func needPods(kind string, pods client.Reader) error {
	if pods == nil {
		return fmt.Errorf("the %s reconciler has no pod reader: give it the manager's API reader", kind)
	}
	return nil
}

func newShared(c client.Client, pods client.Reader, cfg Config, now func() time.Time) shared {
	if now == nil {
		now = time.Now
	}
	return shared{client: c, pods: pods, config: cfg, now: now}
}

// set writes the Ready condition of a map of generation gen.
func (s shared) set(conds *[]metav1.Condition, gen int64, status metav1.ConditionStatus, reason, message string) {
	if len(message) > maxMessage {
		// Cut on a rune boundary so the message stays valid UTF-8.
		n := maxMessage
		for n > 0 && !utf8.RuneStart(message[n]) {
			n--
		}
		message = message[:n]
	}
	meta.SetStatusCondition(conds, metav1.Condition{
		Type:               ConditionReady,
		Status:             status,
		ObservedGeneration: gen,
		Reason:             reason,
		Message:            message,
		LastTransitionTime: metav1.NewTime(s.now()),
	})
}

// provider reads the provider a map names. It returns nil and why when the
// provider is not Ready at its current generation.
func (s shared) provider(ctx context.Context, namespace, name string) (*migrationv1alpha1.SourceProvider, string, error) {
	sp := &migrationv1alpha1.SourceProvider{}
	if err := s.client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, sp); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, "provider " + name + " does not exist", nil
		}
		return nil, "", err
	}
	if !sp.DeletionTimestamp.IsZero() {
		return nil, "provider " + name + " is being deleted", nil
	}
	c := meta.FindStatusCondition(sp.Status.Conditions, ConditionReady)
	switch {
	case c == nil || c.ObservedGeneration != sp.Generation:
		return nil, fmt.Sprintf("provider %s has not been checked at its generation %d yet", name, sp.Generation), nil
	case c.Status != metav1.ConditionTrue:
		return nil, fmt.Sprintf("provider %s is not Ready: %s: %s", name, c.Reason, c.Message), nil
	}
	return sp, "", nil
}

// refsKey is the hash key of the describe-refs Job of a map's generation and
// its provider's generation: a change of either asks the source again.
func refsKey(kind string, m client.Object, sp *migrationv1alpha1.SourceProvider) string {
	return fmt.Sprintf("%s/%s/%d/%s/%d", kind, m.GetUID(), m.GetGeneration(), sp.UID, sp.Generation)
}

// refsArgs asks describe-refs about ids, each given with flag.
func refsArgs(sp *migrationv1alpha1.SourceProvider, flag string, ids []string) []string {
	args := []string{refsStep, "--provider-url", sp.Spec.URL, "--thumbprint", sp.Spec.Thumbprint}
	for _, id := range ids {
		args = append(args, flag, id)
	}
	return args
}

// answered starts the message of every verdict read from the Job name.
func answered(name string) string {
	return "the describe-refs Job " + name + " answered: "
}

// settled says the Ready condition already holds the answer of the Job name.
// Only a verdict read from the source starts with answered(name), and the name
// carries the generation of the map and of its provider: a new generation of
// either names another Job and asks the source again.
func settled(conds []metav1.Condition, name string) bool {
	c := meta.FindStatusCondition(conds, ConditionReady)
	return c != nil && strings.HasPrefix(c.Message, answered(name))
}

// describeRefs runs the describe-refs Job of hashKey for the map m and reads
// its answer. Without an answer it returns nil and the reason and message of
// an Unknown verdict: the Job runs, or the source could not be read.
func (s shared) describeRefs(ctx context.Context, m client.Object, sp *migrationv1alpha1.SourceProvider, hashKey string, args []string) (*refsData, string, string, error) {
	name := jobs.JobName(hashKey, refsStep)
	job := &batchv1.Job{}
	err := s.client.Get(ctx, client.ObjectKey{Namespace: m.GetNamespace(), Name: name}, job)
	if apierrors.IsNotFound(err) {
		job = jobs.Render(jobs.RoleSource, refsStep, jobs.Inputs{
			Namespace:       m.GetNamespace(),
			HashKey:         hashKey,
			Provider:        sp.Name,
			Image:           s.config.WorkerImage,
			Pool:            s.config.WorkerPool,
			DeadlineSeconds: refsDeadline,
			Args:            args,
		})
		if err := controllerutil.SetControllerReference(m, job, s.client.Scheme()); err != nil {
			return nil, "", "", err
		}
		if err := s.client.Create(ctx, job); err != nil && !apierrors.IsAlreadyExists(err) {
			return nil, "", "", err
		}
		return nil, ReasonPending, "the describe-refs Job " + name + " was started", nil
	}
	if err != nil {
		return nil, "", "", err
	}
	if !metav1.IsControlledBy(job, m) {
		return nil, ReasonSourceUnreadable, "the Job " + name + " is not controlled by this map", nil
	}
	pod, err := newestPod(ctx, s.pods, job)
	if err != nil {
		return nil, "", "", err
	}
	res, resErr := jobs.Result(pod)
	switch {
	case resErr == nil && res.OK:
		data := &refsData{}
		if err := json.Unmarshal(res.Data, data); err != nil {
			return nil, ReasonSourceUnreadable, "the describe-refs Job " + name + " answered no identifiers: " + err.Error(), nil
		}
		return data, "", "", nil
	case resErr == nil:
		return nil, ReasonSourceUnreadable, fmt.Sprintf("the describe-refs Job %s could not read the source: %s: %s", name, res.Error.Reason, res.Error.Message), nil
	case !errors.Is(resErr, jobs.ErrNoResult):
		return nil, ReasonSourceUnreadable, "the describe-refs Job " + name + " left no result: " + resErr.Error(), nil
	case finished(job):
		return nil, ReasonSourceUnreadable, "the describe-refs Job " + name + " finished without a result: " + resErr.Error(), nil
	}
	return nil, ReasonPending, "the describe-refs Job " + name + " is running", nil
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
