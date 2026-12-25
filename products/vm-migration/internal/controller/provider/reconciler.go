// Package provider reconciles SourceProvider objects.
//
// For a provider of type vsphere the reconciler renders the
// SecretProviderClass source-<name>, through which the secret-store CSI
// provider on the node mounts the source login from OpenBao into worker pods,
// the CiliumNetworkPolicy source-<name> that lets those pods reach the source
// and DNS and nothing else, and one ping Job per generation of the provider. The
// controller itself never holds the login: the ping Job signs in and leaves
// its verdict in its termination message. The reconciler also checks that the
// disk-library image exists in the Sovereign's own registry. The provider is
// Ready when both hold.
//
// A provider of type image needs no login and no disk library: the reconciler
// renders the CiliumNetworkPolicy fetch-<name> and marks it Ready.
//
// When spec.type changes, the reconciler deletes the objects of the other type
// before it renders its own, so a vsphere provider never keeps the open egress
// of fetch-<name> and an image provider never keeps the login mount or the
// source policy.
package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"
	"unicode/utf8"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
	"github.com/openova-io/openova/products/vm-migration/internal/jobs"
)

// ConditionReady is the condition that sums up the provider.
const ConditionReady = migrationv1alpha1.ConditionReady

// Reasons of a condition that is true or not known yet.
const (
	ReasonSignedIn   = "SignedIn"
	ReasonImageFound = "ImageFound"
	ReasonReady      = "Ready"
	ReasonPending    = "Pending"
)

// DefaultOpenBaoAddress is empty: the SecretProviderClass then names no
// address and the CSI provider of kit slot 08 dials its own, the listener of
// the stage with the listener CA (SEC-330, platform/openbao/chart/values.yaml
// csi). A plain or a TLS address here would be wrong at one of the stages.
const DefaultOpenBaoAddress = ""

// Kinds the reconciler renders without a Go type of their own.
var (
	SecretProviderClassKind = schema.GroupVersionKind{Group: "secrets-store.csi.x-k8s.io", Version: "v1", Kind: "SecretProviderClass"}
	NetworkPolicyKind       = schema.GroupVersionKind{Group: "cilium.io", Version: "v2", Kind: "CiliumNetworkPolicy"}
)

const (
	pingStep = "ping"
	// pingDeadline is the activeDeadlineSeconds of a ping Job: signing in
	// takes seconds, the rest is room for scheduling and the login mount.
	pingDeadline = 600
	// mountGrace is how long the vmcopy container of a ping pod may wait in
	// ContainerCreating, counted from the pod's scheduling to a node, before
	// the login counts as not mounted.
	mountGrace = 2 * time.Minute
	// pendingRetry is the requeue while a ping runs or the registry cannot
	// be read; missingRetry is the requeue while the library image is absent.
	pendingRetry = time.Minute
	missingRetry = 5 * time.Minute
	// The labels of the job controller on the pods of a Job: its name and
	// its UID, under the current and the legacy keys.
	jobNameLabel             = "batch.kubernetes.io/job-name"
	controllerUIDLabel       = "batch.kubernetes.io/controller-uid"
	legacyJobNameLabel       = "job-name"
	legacyControllerUIDLabel = "controller-uid"
)

// Config is what the reconciler needs to know about its installation.
type Config struct {
	// Namespace is the controller's namespace; providers elsewhere are left alone.
	Namespace string
	// RegistryHost is the Sovereign's own registry; the disk-library image
	// must be in it.
	RegistryHost string
	// WorkerImage is the vmcopy image, by digest.
	WorkerImage string
	// WorkerPool is the node pool worker pods select.
	WorkerPool string
	// OpenBaoAddress is the OpenBao service the SecretProviderClass names.
	// The caller fills it; the controller's configuration defaults it to
	// DefaultOpenBaoAddress, empty, and an empty address is left out of the
	// class so the CSI provider dials its own.
	OpenBaoAddress string
}

// Reconciler reconciles SourceProvider objects.
type Reconciler struct {
	Client  client.Client
	Config  Config
	Library LibraryChecker
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// SetupWithManager registers the reconciler: it runs on a change of a
// provider's spec and on every change of a Job the provider owns.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("sourceprovider").
		For(&migrationv1alpha1.SourceProvider{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Owns(&batchv1.Job{}).
		Complete(r)
}

func (r *Reconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// Reconcile implements reconcile.Reconciler.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if req.Namespace != r.Config.Namespace {
		return ctrl.Result{}, nil
	}
	sp := &migrationv1alpha1.SourceProvider{}
	if err := r.Client.Get(ctx, req.NamespacedName, sp); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !sp.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	before := sp.Status.DeepCopy()
	var res ctrl.Result
	var err error
	switch sp.Spec.Type {
	case migrationv1alpha1.SourceProviderTypeImage:
		err = r.reconcileImage(ctx, sp)
	case migrationv1alpha1.SourceProviderTypeVSphere:
		res, err = r.reconcileVSphere(ctx, sp)
	default:
		return ctrl.Result{}, nil
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	sp.Status.ObservedGeneration = sp.Generation
	if !equality.Semantic.DeepEqual(before, &sp.Status) {
		if err := r.Client.Status().Update(ctx, sp); err != nil {
			return ctrl.Result{}, err
		}
	}
	return res, nil
}

func (r *Reconciler) reconcileImage(ctx context.Context, sp *migrationv1alpha1.SourceProvider) error {
	if err := r.remove(ctx, sp, NetworkPolicyKind, "source-"+sp.Name); err != nil {
		return err
	}
	if err := r.remove(ctx, sp, SecretProviderClassKind, jobs.SecretProviderClass(sp.Name)); err != nil {
		return err
	}
	if err := r.apply(ctx, sp, NetworkPolicyKind, "fetch-"+sp.Name, fetchPolicySpec(sp.Name)); err != nil {
		return err
	}
	meta.RemoveStatusCondition(&sp.Status.Conditions, migrationv1alpha1.ConditionConnected)
	meta.RemoveStatusCondition(&sp.Status.Conditions, migrationv1alpha1.ConditionLibraryPresent)
	sp.Status.Product, sp.Status.InstanceUUID = "", ""
	r.set(sp, ConditionReady, metav1.ConditionTrue, ReasonReady, "a provider of type image needs no login and no disk library")
	return nil
}

// refuseNetwork handles a provider whose networkCIDRs hold a refused item: it
// removes the source policy, not just the refused item from it, because the
// other items are the same Organization's input, and says why in Ready. No
// ping runs without the policy, so the sign-in and library states are dropped.
func (r *Reconciler) refuseNetwork(ctx context.Context, sp *migrationv1alpha1.SourceProvider, cause error) error {
	if err := r.remove(ctx, sp, NetworkPolicyKind, "source-"+sp.Name); err != nil {
		return err
	}
	meta.RemoveStatusCondition(&sp.Status.Conditions, migrationv1alpha1.ConditionConnected)
	meta.RemoveStatusCondition(&sp.Status.Conditions, migrationv1alpha1.ConditionLibraryPresent)
	sp.Status.Product, sp.Status.InstanceUUID = "", ""
	r.set(sp, ConditionReady, metav1.ConditionFalse, migrationv1alpha1.ReasonNetworkCIDRRefused, "spec.networkCIDRs: "+cause.Error())
	return nil
}

func (r *Reconciler) reconcileVSphere(ctx context.Context, sp *migrationv1alpha1.SourceProvider) (ctrl.Result, error) {
	if sp.Spec.Credentials == nil {
		return ctrl.Result{}, errors.New("spec.credentials is not set on a provider of type vsphere")
	}
	if err := r.remove(ctx, sp, NetworkPolicyKind, "fetch-"+sp.Name); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.apply(ctx, sp, SecretProviderClassKind, jobs.SecretProviderClass(sp.Name), r.loginClassSpec(sp.Spec.Credentials)); err != nil {
		return ctrl.Result{}, err
	}
	if err := migrationv1alpha1.CheckNetworkCIDRs(sp.Spec.NetworkCIDRs); err != nil {
		return ctrl.Result{}, r.refuseNetwork(ctx, sp, err)
	}
	if err := r.apply(ctx, sp, NetworkPolicyKind, "source-"+sp.Name, sourcePolicySpec(sp.Name, sp.Spec.NetworkCIDRs)); err != nil {
		return ctrl.Result{}, err
	}
	connRetry, err := r.connected(ctx, sp)
	if err != nil {
		return ctrl.Result{}, err
	}
	libRetry := r.libraryPresent(ctx, sp)

	conn := meta.FindStatusCondition(sp.Status.Conditions, migrationv1alpha1.ConditionConnected)
	lib := meta.FindStatusCondition(sp.Status.Conditions, migrationv1alpha1.ConditionLibraryPresent)
	if conn.Status != metav1.ConditionTrue {
		// Product and instance UUID come from a signed-in ping of this
		// generation only; a pending or failed ping leaves no stale value.
		sp.Status.Product, sp.Status.InstanceUUID = "", ""
	}
	switch {
	case conn.Status == metav1.ConditionTrue && lib.Status == metav1.ConditionTrue:
		r.set(sp, ConditionReady, metav1.ConditionTrue, ReasonReady, "signed in to the source and found the disk-library image")
	case conn.Status == metav1.ConditionFalse:
		r.set(sp, ConditionReady, metav1.ConditionFalse, conn.Reason, conn.Message)
	case lib.Status == metav1.ConditionFalse:
		r.set(sp, ConditionReady, metav1.ConditionFalse, lib.Reason, lib.Message)
	case conn.Status != metav1.ConditionTrue:
		r.set(sp, ConditionReady, metav1.ConditionUnknown, conn.Reason, conn.Message)
	default:
		r.set(sp, ConditionReady, metav1.ConditionUnknown, lib.Reason, lib.Message)
	}
	return ctrl.Result{RequeueAfter: shortest(connRetry, libRetry)}, nil
}

// connected runs the ping Job of the provider's generation and reads it into
// condition Connected. It returns the requeue the state needs.
func (r *Reconciler) connected(ctx context.Context, sp *migrationv1alpha1.SourceProvider) (time.Duration, error) {
	if r.settled(sp, migrationv1alpha1.ConditionConnected) {
		// The ping of this generation gave its verdict; only a new
		// generation pings again.
		return 0, nil
	}
	hashKey := fmt.Sprintf("%s/%d", sp.Name, sp.Generation)
	name := jobs.JobName(hashKey, pingStep)
	job := &batchv1.Job{}
	err := r.Client.Get(ctx, client.ObjectKey{Namespace: sp.Namespace, Name: name}, job)
	if apierrors.IsNotFound(err) {
		job = jobs.Render(jobs.RoleSource, pingStep, jobs.Inputs{
			Namespace:       sp.Namespace,
			HashKey:         hashKey,
			Provider:        sp.Name,
			Image:           r.Config.WorkerImage,
			Pool:            r.Config.WorkerPool,
			DeadlineSeconds: pingDeadline,
			Args:            []string{"ping", "--provider-url", sp.Spec.URL, "--thumbprint", sp.Spec.Thumbprint},
		})
		if err := controllerutil.SetControllerReference(sp, job, r.Client.Scheme()); err != nil {
			return 0, err
		}
		if err := r.Client.Create(ctx, job); err != nil && !apierrors.IsAlreadyExists(err) {
			return 0, err
		}
		r.set(sp, migrationv1alpha1.ConditionConnected, metav1.ConditionUnknown, ReasonPending, "the ping Job "+name+" was started")
		return pendingRetry, nil
	}
	if err != nil {
		return 0, err
	}

	pod, err := r.newestPod(ctx, job)
	if err != nil {
		return 0, err
	}
	res, resErr := jobs.Result(pod)
	switch {
	case resErr == nil && res.OK:
		var data struct {
			Product      string `json:"product"`
			InstanceUUID string `json:"instanceUUID"`
		}
		if err := json.Unmarshal(res.Data, &data); err != nil {
			r.set(sp, migrationv1alpha1.ConditionConnected, metav1.ConditionFalse, migrationv1alpha1.ReasonUnreachable, "the ping result carries no product: "+err.Error())
			return 0, nil
		}
		sp.Status.Product, sp.Status.InstanceUUID = data.Product, data.InstanceUUID
		r.set(sp, migrationv1alpha1.ConditionConnected, metav1.ConditionTrue, ReasonSignedIn, "signed in to "+sp.Spec.URL)
		return 0, nil
	case resErr == nil:
		r.set(sp, migrationv1alpha1.ConditionConnected, metav1.ConditionFalse, pingReason(string(res.Error.Reason)), res.Error.Message)
		return 0, nil
	case !errors.Is(resErr, jobs.ErrNoResult):
		r.set(sp, migrationv1alpha1.ConditionConnected, metav1.ConditionFalse, migrationv1alpha1.ReasonUnreachable, "the ping Job "+name+" left no result: "+resErr.Error())
		return 0, nil
	}
	if finished(job) {
		if c := meta.FindStatusCondition(sp.Status.Conditions, migrationv1alpha1.ConditionConnected); c != nil &&
			c.ObservedGeneration == sp.Generation && c.Reason == migrationv1alpha1.ReasonLoginFileNotMounted {
			// The pod ran out of time still waiting for its login: keep
			// saying so. The next ping starts when the Job expires.
			return 0, nil
		}
		r.set(sp, migrationv1alpha1.ConditionConnected, metav1.ConditionFalse, migrationv1alpha1.ReasonUnreachable, "the ping Job "+name+" finished without a result")
		return 0, nil
	}
	if since, from, waiting := creating(pod); waiting && r.now().Sub(since) >= mountGrace {
		r.set(sp, migrationv1alpha1.ConditionConnected, metav1.ConditionFalse, migrationv1alpha1.ReasonLoginFileNotMounted,
			fmt.Sprintf("the ping pod %s is still creating its container %s after it was %s at %s: the login %s epoch %d is not mounted from OpenBao",
				pod.Name, mountGrace, from, since.UTC().Format(time.RFC3339), sp.Spec.Credentials.Name, sp.Spec.Credentials.Epoch))
		return pendingRetry, nil
	}
	r.set(sp, migrationv1alpha1.ConditionConnected, metav1.ConditionUnknown, ReasonPending, "the ping Job "+name+" is running")
	return pendingRetry, nil
}

// pingReason keeps the reasons of the fixed list a ping can fail with; any
// other failure means the source could not be reached.
func pingReason(reason string) string {
	switch reason {
	case migrationv1alpha1.ReasonLoginFailed, migrationv1alpha1.ReasonThumbprintMismatch, migrationv1alpha1.ReasonCertificateNotTrusted:
		return reason
	}
	return migrationv1alpha1.ReasonUnreachable
}

// libraryPresent checks the disk-library image into condition LibraryPresent
// and returns the requeue the state needs.
func (r *Reconciler) libraryPresent(ctx context.Context, sp *migrationv1alpha1.SourceProvider) time.Duration {
	const cond = migrationv1alpha1.ConditionLibraryPresent
	if sp.Spec.DiskLibrary == nil {
		r.set(sp, cond, metav1.ConditionFalse, migrationv1alpha1.ReasonLibraryImageMissing, "spec.diskLibrary is not set")
		return 0
	}
	image := sp.Spec.DiskLibrary.Image
	ref, err := ParseReference(image)
	if err != nil {
		r.set(sp, cond, metav1.ConditionFalse, migrationv1alpha1.ReasonLibraryImageMissing, err.Error())
		return 0
	}
	if ref.Host != r.Config.RegistryHost {
		r.set(sp, cond, metav1.ConditionFalse, migrationv1alpha1.ReasonLibraryImageNotLocal,
			fmt.Sprintf("image %s is not in the Sovereign's registry %s", image, r.Config.RegistryHost))
		return 0
	}
	if r.settled(sp, cond) {
		return 0
	}
	present, err := r.Library.Present(ctx, ref)
	switch {
	case err != nil:
		r.set(sp, cond, metav1.ConditionUnknown, migrationv1alpha1.ReasonUnreachable, "the registry could not be read: "+err.Error())
		return pendingRetry
	case !present:
		r.set(sp, cond, metav1.ConditionFalse, migrationv1alpha1.ReasonLibraryImageMissing, "image "+image+" is not in the registry")
		return missingRetry
	}
	r.set(sp, cond, metav1.ConditionTrue, ReasonImageFound, "image "+image+" is in the registry")
	return 0
}

// settled says a condition already holds a final verdict for the provider's
// generation: true, or a refused login or certificate, which only a change of
// the spec can cure. An unreachable source, a login not mounted yet and a
// missing library image are tried again.
func (r *Reconciler) settled(sp *migrationv1alpha1.SourceProvider, condType string) bool {
	c := meta.FindStatusCondition(sp.Status.Conditions, condType)
	if c == nil || c.ObservedGeneration != sp.Generation {
		return false
	}
	switch c.Status {
	case metav1.ConditionTrue:
		return true
	case metav1.ConditionFalse:
		switch c.Reason {
		case migrationv1alpha1.ReasonLoginFailed, migrationv1alpha1.ReasonThumbprintMismatch, migrationv1alpha1.ReasonCertificateNotTrusted:
			return true
		}
	}
	return false
}

// maxMessage is the longest condition message the reconciler writes, in bytes.
const maxMessage = 1000

func (r *Reconciler) set(sp *migrationv1alpha1.SourceProvider, condType string, status metav1.ConditionStatus, reason, message string) {
	if len(message) > maxMessage {
		// Cut on a rune boundary so the message stays valid UTF-8.
		n := maxMessage
		for n > 0 && !utf8.RuneStart(message[n]) {
			n--
		}
		message = message[:n]
	}
	c := metav1.Condition{
		Type:               condType,
		Status:             status,
		ObservedGeneration: sp.Generation,
		Reason:             reason,
		Message:            message,
		LastTransitionTime: metav1.NewTime(r.now()),
	}
	meta.SetStatusCondition(&sp.Status.Conditions, c)
}

// newestPod is the most recent pod of a Job, or nil when it has none. A pod
// counts only when it carries the Job's UID as well as its name: a pod left by
// an expired Job of the same name gives no verdict.
func (r *Reconciler) newestPod(ctx context.Context, job *batchv1.Job) (*corev1.Pod, error) {
	var pods []corev1.Pod
	for _, labels := range []client.MatchingLabels{
		{jobNameLabel: job.Name, controllerUIDLabel: string(job.UID)},
		{legacyJobNameLabel: job.Name, legacyControllerUIDLabel: string(job.UID)},
	} {
		list := &corev1.PodList{}
		if err := r.Client.List(ctx, list, client.InNamespace(job.Namespace), labels); err != nil {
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

// creating says the vmcopy container of pod waits in ContainerCreating with
// its volumes not mounted yet, since when, and what that time is. The clock
// starts when the pod was scheduled to a node (condition PodScheduled): time
// spent waiting for a node is not time spent waiting for the login. A pod
// without that condition counts from its creation. A pod whose sandbox is
// ready (condition PodReadyToStartContainers true) has its volumes mounted
// and is pulling its image, which says nothing about the login.
func creating(pod *corev1.Pod) (since time.Time, from string, waiting bool) {
	if pod == nil {
		return time.Time{}, "", false
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name == jobs.Container && cs.State.Waiting != nil && cs.State.Waiting.Reason == "ContainerCreating" {
			waiting = true
		}
	}
	if !waiting {
		return time.Time{}, "", false
	}
	since, from = pod.CreationTimestamp.Time, "created"
	for _, c := range pod.Status.Conditions {
		switch {
		case c.Type == corev1.PodReadyToStartContainers && c.Status == corev1.ConditionTrue:
			return time.Time{}, "", false
		case c.Type == corev1.PodScheduled && c.Status == corev1.ConditionTrue && !c.LastTransitionTime.IsZero():
			since, from = c.LastTransitionTime.Time, "scheduled"
		}
	}
	return since, from, true
}

func shortest(a, b time.Duration) time.Duration {
	switch {
	case a == 0:
		return b
	case b == 0 || a < b:
		return a
	}
	return b
}

// errNotControlled says an object of the name the reconciler renders exists
// and the provider does not control it.
var errNotControlled = errors.New("the provider does not control it")

// apply creates or updates one object the provider owns. Like remove, it
// leaves an object of the name that the provider does not control: it
// refuses to adopt it and returns an error.
func (r *Reconciler) apply(ctx context.Context, sp *migrationv1alpha1.SourceProvider, gvk schema.GroupVersionKind, name string, spec map[string]interface{}) error {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvk)
	u.SetNamespace(sp.Namespace)
	u.SetName(name)
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, u, func() error {
		if u.GetResourceVersion() != "" && !metav1.IsControlledBy(u, sp) {
			return errNotControlled
		}
		labels := u.GetLabels()
		if labels == nil {
			labels = map[string]string{}
		}
		labels[jobs.LabelProvider] = sp.Name
		labels["app.kubernetes.io/managed-by"] = "vm-migration-controller"
		u.SetLabels(labels)
		u.Object["spec"] = spec
		return controllerutil.SetControllerReference(sp, u, r.Client.Scheme())
	})
	if err != nil {
		return fmt.Errorf("apply %s %s: %w", gvk.Kind, name, err)
	}
	return nil
}

// remove deletes an object the provider controls once its type no longer
// needs it. An object that is absent, of a kind the cluster does not know, or
// not controlled by the provider is left alone.
func (r *Reconciler) remove(ctx context.Context, sp *migrationv1alpha1.SourceProvider, gvk schema.GroupVersionKind, name string) error {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvk)
	err := r.Client.Get(ctx, client.ObjectKey{Namespace: sp.Namespace, Name: name}, u)
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("get %s %s: %w", gvk.Kind, name, err)
	}
	if !metav1.IsControlledBy(u, sp) {
		return nil
	}
	if err := r.Client.Delete(ctx, u); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("delete %s %s: %w", gvk.Kind, name, err)
	}
	return nil
}

// loginClassSpec mounts username and password of the provider's login from
// the worker's own OpenBao path. It sets no secretObjects: the login never
// becomes a Kubernetes Secret.
func (r *Reconciler) loginClassSpec(cred *migrationv1alpha1.SourceCredentials) map[string]interface{} {
	path := fmt.Sprintf("mounted/data/%s/sa/%s/source-%s/e%d", r.Config.Namespace, jobs.ServiceAccountWorker, cred.Name, cred.Epoch)
	objects := ""
	for _, key := range []string{"username", "password"} {
		objects += fmt.Sprintf("- objectName: %s\n  secretPath: %s\n  secretKey: %s\n", key, path, key)
	}
	params := map[string]interface{}{
		"roleName": "workload",
		"audience": "openbao",
		"objects":  objects,
	}
	if r.Config.OpenBaoAddress != "" {
		params["openbaoAddress"] = r.Config.OpenBaoAddress
	}
	return map[string]interface{}{
		"provider":   "openbao",
		"parameters": params,
	}
}

func dnsRule() map[string]interface{} {
	return map[string]interface{}{
		"toEndpoints": []interface{}{map[string]interface{}{"matchLabels": map[string]interface{}{
			"k8s:io.kubernetes.pod.namespace": "kube-system",
			"k8s-app":                         "kube-dns",
		}}},
		"toPorts": []interface{}{map[string]interface{}{
			"ports": []interface{}{
				map[string]interface{}{"port": "53", "protocol": "UDP"},
				map[string]interface{}{"port": "53", "protocol": "TCP"},
			},
			"rules": map[string]interface{}{"dns": []interface{}{map[string]interface{}{"matchPattern": "*"}}},
		}},
	}
}

func tcp(ports ...string) []interface{} {
	out := make([]interface{}, 0, len(ports))
	for _, p := range ports {
		out = append(out, map[string]interface{}{"port": p, "protocol": "TCP"})
	}
	return []interface{}{map[string]interface{}{"ports": out}}
}

// sourcePolicySpec lets the copy and source pods of a provider reach every
// address of the source on 443 and 902, and DNS. It opens no path to OpenBao:
// the secret-store CSI provider on the node reads the login and mounts it as
// files, and the pods have no service account token to sign in with.
func sourcePolicySpec(provider string, cidrs []string) map[string]interface{} {
	to := make([]interface{}, 0, len(cidrs))
	for _, c := range cidrs {
		to = append(to, c)
	}
	return map[string]interface{}{
		"endpointSelector": map[string]interface{}{
			"matchLabels": map[string]interface{}{jobs.LabelProvider: provider},
			"matchExpressions": []interface{}{map[string]interface{}{
				"key": jobs.LabelRole, "operator": "In", "values": []interface{}{jobs.RoleCopy, jobs.RoleSource},
			}},
		},
		"egress": []interface{}{
			map[string]interface{}{"toCIDR": to, "toPorts": tcp("443", "902")},
			dnsRule(),
		},
	}
}

// fetchPolicySpec lets the copy pods of an image provider fetch over HTTPS
// from addresses outside the cluster, and DNS.
func fetchPolicySpec(provider string) map[string]interface{} {
	return map[string]interface{}{
		"endpointSelector": map[string]interface{}{"matchLabels": map[string]interface{}{
			jobs.LabelProvider: provider,
			jobs.LabelRole:     jobs.RoleCopy,
		}},
		"egress": []interface{}{
			map[string]interface{}{"toEntities": []interface{}{"world"}, "toPorts": tcp("443")},
			dnsRule(),
		},
	}
}
