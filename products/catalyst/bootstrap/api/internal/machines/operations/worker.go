package operations

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/version"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/openova-io/openova/core/controllers/pkg/upstream"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runresult"
)

// The reasons of the condition Ready of a MachineWorker, beside those of the
// check of the machine (runner.Reason...).
const (
	WorkerReasonMachineNotFound = "MachineNotFound"
	WorkerReasonNotEnrolled     = "MachineNotEnrolled"
	WorkerReasonNotEligible     = "MachineNotEligible"
	WorkerReasonAddress         = "AddressNotAccepted"
	WorkerReasonTaken           = "MachineTaken"
	WorkerReasonNodeName        = "NodeNameTaken"
	WorkerReasonBusy            = "MachineBusy"
	WorkerReasonRegistry        = "RegistryNotLocal"
	WorkerReasonNoGrant         = "JoinSecretNotAvailable" //nolint:gosec // G101: a reason code, not a credential
	WorkerReasonRunFailed       = "RunFailed"
	WorkerReasonRunning         = "Running"
	WorkerReasonNodeMissing     = "NodeNotRegistered"
	WorkerReasonNodeOther       = "NodeOfAnotherMachine"
	WorkerReasonNodeNotReady    = "NodeNotReady"
	WorkerReasonParts           = "NodePartsNotReady"
	WorkerReasonReady           = "Ready"
	WorkerReasonMoving          = "WorkloadsMoving"
	WorkerReasonLeaving         = "MachineLeaving"
	ConditionWorkerReady        = "Ready"
	labelControlPlane           = "node-role.kubernetes.io/control-plane"
	annotationWorker            = "machines.openova.io/worker"
)

// The times of a join.
const (
	workerLook     = time.Minute      // between two looks at a join or a removal
	workerWatch    = 5 * time.Minute  // between two looks at a ready worker
	workerRetry    = 10 * time.Minute // after a Job that failed
	workerRecheck  = 30 * time.Minute // after a machine that does not fit
	workerRegister = 30 * time.Minute // a started agent has registered its Node by then
	workerGrantMin = 20 * time.Minute // the least time a join secret has left when a join starts
	workerGrantMax = 24 * time.Hour   // a join secret ends within a day
	workerSilent   = 5 * time.Minute  // a Node that is not ready for so long is silent, not cut off for a moment
	podNodeField   = "spec.nodeName"
)

// WorkerReconciler brings one MachineWorker to Ready and takes it out again. It
// writes Ready only from what it read: the Node, its machine ID, and the Pods of
// the parts that run on every node.
//
// The join secret of a machine is made by another controller, join-tokens, with
// an account of its own: this one asks for it in the status and ends it there,
// and it can make no token itself. A machine never gets the lasting secret of
// the cluster's own agents.
type WorkerReconciler struct {
	*RunReconciler
	// HostedRewrites are the rewrite rules of the registries the Sovereign hosts
	// itself, the same as the node registries of the platform get.
	HostedRewrites []byte
}

// SetupWithManager registers the controller.
func (r *WorkerReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("machine-worker").
		For(newObject(v1alpha1.MachineWorkerKind)).
		Watches(&batchv1.Job{}, handler.EnqueueRequestsFromMapFunc(jobWorker)).
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(nodeWorker)).
		Complete(r)
}

func jobWorker(_ context.Context, o client.Object) []reconcile.Request {
	namespace, name, ok := strings.Cut(o.GetAnnotations()[annotationWorker], "/")
	if !ok {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: namespace, Name: name}}}
}

func nodeWorker(_ context.Context, o client.Object) []reconcile.Request {
	name := o.GetLabels()[runner.WorkerLabel]
	if name == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: PlatformNamespace, Name: name}}}
}

// Reconcile makes one step.
func (r *WorkerReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	u := newObject(v1alpha1.MachineWorkerKind)
	if err := r.Client.Get(ctx, req.NamespacedName, u); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if u.GetDeletionTimestamp() == nil && controllerutil.AddFinalizer(u, v1alpha1.WorkerFinalizer) {
		return ctrl.Result{}, r.Client.Update(ctx, u) // its event brings the next step
	}
	if !controllerutil.ContainsFinalizer(u, v1alpha1.WorkerFinalizer) {
		return ctrl.Result{}, nil
	}
	w, err := v1alpha1.MachineWorkerFromUnstructured(u)
	if err != nil {
		return ctrl.Result{}, err
	}
	p := &workerPass{WorkerReconciler: r, w: w, u: u}
	if p.m, p.mu, err = r.machine(ctx, w.Spec.MachineRef.Namespace+"/"+w.Spec.MachineRef.Name); err != nil {
		return ctrl.Result{}, err
	}
	if u.GetDeletionTimestamp() != nil {
		return p.remove(ctx)
	}
	return p.join(ctx)
}

// workerPass is one step of one worker.
type workerPass struct {
	*WorkerReconciler
	w  *v1alpha1.MachineWorker
	u  *unstructured.Unstructured
	m  *v1alpha1.Machine // nil when the Machine is gone
	mu *unstructured.Unstructured
}

// say writes the status with the phase and the condition Ready, and gives the
// time of the next look.
func (p *workerPass) say(ctx context.Context, phase, reason, message string, next time.Duration) (ctrl.Result, error) {
	p.w.Status.Phase = phase
	status := metav1.ConditionFalse
	if phase == v1alpha1.WorkerReady {
		status = metav1.ConditionTrue
	}
	if len(message) > maxMessage {
		message = strings.ToValidUTF8(message[:maxMessage], "")
	}
	meta.SetStatusCondition(&p.w.Status.Conditions, metav1.Condition{Type: ConditionWorkerReady, Status: status, Reason: reason,
		Message: message, ObservedGeneration: p.w.Generation, LastTransitionTime: metav1.NewTime(p.now())})
	return ctrl.Result{RequeueAfter: next}, p.save(ctx)
}

// save writes the status when it changed.
func (p *workerPass) save(ctx context.Context) error {
	next, err := v1alpha1.MachineWorkerToUnstructured(p.w)
	if err != nil {
		return err
	}
	old, _, _ := unstructured.NestedMap(p.u.Object, "status")
	want, _, _ := unstructured.NestedMap(next.Object, "status")
	if equalJSON(old, want) {
		return nil
	}
	p.u.Object["status"] = want
	if err := p.Client.Status().Update(ctx, p.u); err != nil {
		return fmt.Errorf("write the status of MachineWorker %s: %w", p.w.Name, err)
	}
	return nil
}

func equalJSON(a, b any) bool {
	x, errA := json.Marshal(a)
	y, errB := json.Marshal(b)
	return errA == nil && errB == nil && string(x) == string(y)
}

// join brings the machine to Ready.
func (p *workerPass) join(ctx context.Context) (ctrl.Result, error) {
	s := &p.w.Status
	phase := v1alpha1.WorkerChecking
	if s.JoinStarted {
		phase = v1alpha1.WorkerJoining
	}
	if s.Job != nil {
		task := s.Job.Task
		doc, done, err := p.ended(ctx)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !done {
			return p.say(ctx, phase, WorkerReasonRunning, map[string]string{
				runner.TaskWorkerCheck: "the machine is read", runner.TaskWorkerJoin: "the machine is made an agent of the cluster"}[task], workerLook)
		}
		if !succeeded(doc.Outcome) {
			if task == runner.TaskWorkerJoin {
				// The next join gets a secret of its own: this one was on the
				// machine or on its way there, and ends with the run it was for.
				s.JoinRequestedAt = nil
			}
			return p.stopped(ctx, phase, doc)
		}
		if doc.Worker != nil {
			p.keep(doc.Worker)
		}
		if task == runner.TaskWorkerJoin {
			at := metav1.NewTime(p.now())
			s.JoinedAt = &at
		}
		// What was read is written before anything follows from it.
		if err := p.save(ctx); err != nil {
			return ctrl.Result{}, err
		}
	}
	if s.JoinedAt != nil {
		return p.readBack(ctx)
	}
	if s.RetryAt != nil && p.now().Before(s.RetryAt.Time) {
		return ctrl.Result{RequeueAfter: s.RetryAt.Sub(p.now())}, nil
	}
	if s.Facts == nil || s.RetryAt != nil {
		s.RetryAt = nil
		return p.start(ctx, phase, runner.TaskWorkerCheck, 0)
	}
	return p.joinWithSecret(ctx, phase)
}

// joinWithSecret asks for the join secret of the machine and starts the join
// with it once it is there.
func (p *workerPass) joinWithSecret(ctx context.Context, phase string) (ctrl.Result, error) {
	s, now := &p.w.Status, p.now()
	if p.m == nil || !Enrolled(p.m) {
		// Nobody could join with a secret now: none is asked for, and one that
		// waits is taken back. The gate of the next check says why.
		s.JoinRequestedAt = nil
		return p.start(ctx, phase, runner.TaskWorkerCheck, 0)
	}
	switch {
	case s.JoinRequestedAt == nil && s.Grant != nil:
		return p.say(ctx, phase, WorkerReasonNoGrant, "the join secret of an earlier run is being taken back", workerLook)
	case s.JoinRequestedAt == nil:
		at := metav1.NewTime(now)
		s.JoinRequestedAt = &at
		return p.say(ctx, phase, WorkerReasonNoGrant, "the machine fits; its join secret is being made", workerLook)
	case s.Grant == nil || s.Grant.Version == 0:
		return p.say(ctx, phase, WorkerReasonNoGrant, "the machine fits and waits since "+s.JoinRequestedAt.UTC().Format(time.RFC3339)+
			" for its join secret, which the controller join-tokens makes", workerLook)
	}
	if left := s.Grant.ExpiresAt.Sub(now); left < workerGrantMin || left > workerGrantMax {
		asked := s.JoinRequestedAt.Time
		s.JoinRequestedAt = nil
		if left > workerGrantMax || now.Sub(asked) < workerGrantMin {
			return p.refuse(ctx, WorkerReasonNoGrant, "the join secret made for the machine does not end within a day, or ends too soon for a join; it is taken back")
		}
		return p.say(ctx, phase, WorkerReasonNoGrant, "the join secret waited too long for its join; it is taken back and another one is made", workerLook)
	}
	s.JoinStarted = true
	if err := p.save(ctx); err != nil {
		return ctrl.Result{}, err
	}
	return p.start(ctx, v1alpha1.WorkerJoining, runner.TaskWorkerJoin, s.Grant.Version)
}

// keep holds what the check read of a machine that fits.
func (p *workerPass) keep(f *runresult.Worker) {
	p.w.Status.Facts = &v1alpha1.WorkerFacts{System: f.System, Architecture: f.Architecture, CPUs: f.CPUs,
		MemoryMiB: f.MemoryMiB, DiskMiB: f.DiskMiB, MachineID: f.MachineID}
}

// refuse says why the machine does not join, and looks again later.
func (p *workerPass) refuse(ctx context.Context, reason, message string) (ctrl.Result, error) {
	at := metav1.NewTime(p.now().Add(workerRecheck))
	p.w.Status.RetryAt = &at
	return p.say(ctx, v1alpha1.WorkerRefused, reason, message, workerRecheck)
}

// stopped says what ended a Job that did not succeed, and when the next starts.
func (p *workerPass) stopped(ctx context.Context, phase string, doc runresult.Document) (ctrl.Result, error) {
	if doc.Outcome == runresult.Refused && doc.Worker != nil && doc.Worker.Reason != "" && phase != v1alpha1.WorkerRemoving {
		return p.refuse(ctx, doc.Worker.Reason, doc.Message)
	}
	at := metav1.NewTime(p.now().Add(workerRetry))
	p.w.Status.RetryAt = &at
	return p.say(ctx, phase, WorkerReasonRunFailed, string(doc.Outcome)+": "+doc.Message+"; it is tried again", workerRetry)
}

// gate reads whether a Job may connect to the machine at all.
func (p *workerPass) gate(ctx context.Context) (reason, message string, err error) {
	ref := p.w.Spec.MachineRef.Namespace + "/" + p.w.Spec.MachineRef.Name
	switch {
	case p.m == nil:
		return WorkerReasonMachineNotFound, "there is no machine " + ref + " in this region", nil
	case p.m.Spec.Class == v1alpha1.ClassNode:
		return WorkerReasonNotEligible, "the machine " + ref + " is a node of this cluster already", nil
	case !Enrolled(p.m):
		return WorkerReasonNotEnrolled, "the machine " + ref + " is not enrolled: enrol it first", nil
	case !SSHEligible(p.mu, p.m, false), RemoteMode(p.m) != runner.ModeSSH, len(p.m.Status.HostKeys) == 0, !OSKnown(p.m):
		return WorkerReasonNotEligible, "the machine " + ref + " is not active, is quarantined, or is not reached over SSH with a pinned host key and a known system", nil
	case p.Settings.OpenBaoAddress == "":
		return WorkerReasonNotEligible, "runs over SSH are not configured on this Sovereign", nil
	case addressMessage(p.m.Status.PrimaryAddress) != "":
		return WorkerReasonAddress, "the address of the machine " + ref + " is not the address of one machine", nil
	}
	held, err := p.Settings.Migration.Held(p.m.Status.ProviderID)
	if err != nil {
		return "", "", err
	}
	if held {
		return WorkerReasonBusy, "the machine " + ref + " is under migration", nil
	}
	patch := &batchv1.Job{}
	err = p.Reader.Get(ctx, types.NamespacedName{Namespace: p.Settings.JobNamespace, Name: PatchJobName(ref)}, patch)
	if client.IgnoreNotFound(err) != nil {
		return "", "", err
	}
	if ended, _ := jobEnded(patch); err == nil && !ended {
		return WorkerReasonBusy, "the machine " + ref + " is patched by the run " + patch.Annotations[AnnotationRun], nil
	}
	return "", "", nil
}

// plan reads what the join needs from the cluster, and whether the cluster has
// room for this name, this address and this machine.
func (p *workerPass) plan(ctx context.Context) (plan runner.WorkerPlan, reason, message string, err error) {
	plan = runner.WorkerPlan{UID: string(p.w.UID), Node: p.w.Name}
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(v1alpha1.MachineWorkerKind.GroupVersion().WithKind(v1alpha1.MachineWorkerKind.Kind + "List"))
	if err := p.Client.List(ctx, list, client.InNamespace(p.w.Namespace)); err != nil {
		return plan, "", "", err
	}
	for i := range list.Items {
		o, err := v1alpha1.MachineWorkerFromUnstructured(&list.Items[i])
		if err != nil {
			return plan, "", "", err
		}
		first := o.CreationTimestamp.Before(&p.w.CreationTimestamp) || (o.CreationTimestamp.Equal(&p.w.CreationTimestamp) && o.Name < p.w.Name)
		if o.UID != p.w.UID && o.Spec == p.w.Spec && (first || o.Status.JoinStarted) {
			return plan, WorkerReasonTaken, "the machine is ordered by the worker " + o.Name + " already", nil
		}
	}
	nodes, services := &corev1.NodeList{}, &networkingv1.ServiceCIDRList{}
	if err := p.Reader.List(ctx, nodes); err != nil {
		return plan, "", "", err
	}
	if err := p.Reader.List(ctx, services); err != nil {
		return plan, "", "", err
	}
	own := ""
	for _, n := range nodes.Items {
		if n.Name == p.w.Name {
			if !p.w.Status.JoinStarted {
				return plan, WorkerReasonNodeName, "the cluster has a node " + n.Name + " already: give the worker another name", nil
			}
			own = n.Name
		}
	}
	if who := clusterHolds(p.m.Status.PrimaryAddress, own, nodes.Items, services.Items); who != "" {
		return plan, WorkerReasonAddress, "the address of the machine belongs to " + who, nil
	}
	if plan.K3sVersion, err = controlPlaneVersion(nodes.Items); err != nil {
		return plan, "", "", err
	}
	if plan.Encryption, reason, message, err = p.encryption(ctx, nodes.Items, false); err != nil || reason != "" {
		return plan, reason, message, err
	}
	apiServer := &discoveryv1.EndpointSlice{}
	if err := p.Reader.Get(ctx, types.NamespacedName{Namespace: metav1.NamespaceDefault, Name: "kubernetes"}, apiServer); err != nil {
		return plan, "", "", fmt.Errorf("read the addresses of the API server: %w", err)
	}
	for _, port := range apiServer.Ports {
		for _, e := range apiServer.Endpoints {
			if port.Port != nil && len(e.Addresses) > 0 {
				plan.Servers = append(plan.Servers, net.JoinHostPort(e.Addresses[0], strconv.Itoa(int(*port.Port))))
			}
		}
	}
	slices.Sort(plan.Servers)
	v, err := upstream.Load(ctx, p.Reader)
	if err != nil {
		return plan, "", "", fmt.Errorf("read the variables of the Sovereign: %w", err)
	}
	if v.Consume != "local" {
		return plan, WorkerReasonRegistry, "the nodes of the Sovereign do not take their images from its own registry yet; a machine joins after they do", nil
	}
	plan.RegistryHost, plan.NodeArtifacts = v.LocalRegistryHost, v.PathNodeArtifacts
	if plan.Registries, err = v.RegistriesYAML("", p.HostedRewrites); err != nil {
		return plan, "", "", fmt.Errorf("make the registry settings of a node: %w", err)
	}
	return plan, "", "", nil
}

// controlPlaneVersion is the lowest version of K3s the control plane runs: a
// kubelet is never newer than an API server it talks to.
func controlPlaneVersion(nodes []corev1.Node) (string, error) {
	lowest := ""
	for _, n := range nodes {
		v := n.Status.NodeInfo.KubeletVersion
		if _, ok := n.Labels[labelControlPlane]; !ok || !runner.ValidK3sVersion(v) {
			continue
		}
		if lowest == "" || version.MustParseSemantic(v).LessThan(version.MustParseSemantic(lowest)) {
			lowest = v
		}
	}
	if lowest == "" {
		return "", errors.New("no node of the control plane says which version of K3s it runs")
	}
	return lowest, nil
}

// start makes the Job of one task on the machine, or says why it does not.
func (p *workerPass) start(ctx context.Context, phase, task string, secretVersion int64) (ctrl.Result, error) {
	reason, message, err := p.gate(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}
	plan := runner.WorkerPlan{UID: string(p.w.UID), Node: p.w.Name}
	removing := phase == v1alpha1.WorkerRemoving
	if reason == "" && !removing {
		if plan, reason, message, err = p.plan(ctx); err != nil {
			return ctrl.Result{}, err
		}
	}
	if reason != "" {
		if !removing && !p.w.Status.JoinStarted {
			phase = v1alpha1.WorkerRefused
		}
		return p.say(ctx, phase, reason, message, workerLook)
	}
	plan.SecretVersion = secretVersion
	data, err := json.Marshal(plan)
	if err != nil {
		return ctrl.Result{}, err
	}
	// The name holds the UID and the number of the attempt: the Job of another
	// worker of this name, or of an earlier attempt, is never taken for this one.
	run := &v1alpha1.MachineRun{ObjectMeta: metav1.ObjectMeta{Namespace: p.w.Namespace,
		Name: "worker-" + string(p.w.UID) + "-" + strconv.FormatInt(p.w.Status.Attempt, 10)}}
	args, err := p.Settings.SSHTaskArgs(task, run, p.m, "", nil)
	if err != nil {
		return ctrl.Result{}, err
	}
	job := p.Settings.SSHJob(run, p.m, []Task{{Name: task, Args: append(args, "--worker="+string(data))}})
	job.Annotations[annotationWorker] = p.w.Namespace + "/" + p.w.Name
	t, at := &v1alpha1.RunTarget{}, metav1.NewTime(p.now())
	started, holder, err := p.startSSHJob(ctx, p.m, t, job, at)
	switch {
	case err != nil:
		return ctrl.Result{}, err
	case !started:
		return ctrl.Result{}, fmt.Errorf("the Job %s was not made: %s (holder %v)", job.Name, t.Message, holder != nil)
	}
	p.w.Status.Job = &v1alpha1.WorkerJob{Name: job.Name, Task: task, StartedAt: at}
	return p.say(ctx, phase, WorkerReasonRunning, "the task "+task+" runs on the machine", workerLook)
}

// ended reads the result of the Job of the status and clears it there. It
// reports false while the Job runs.
func (p *workerPass) ended(ctx context.Context) (runresult.Document, bool, error) {
	j := p.w.Status.Job
	job := &batchv1.Job{}
	err := p.Reader.Get(ctx, types.NamespacedName{Namespace: p.Settings.JobNamespace, Name: j.Name}, job)
	if client.IgnoreNotFound(err) != nil {
		return runresult.Document{}, false, err
	}
	doc := runresult.OrNoResult(nil)
	if err == nil {
		over, deadline := jobEnded(job)
		if !over {
			return doc, false, nil
		}
		states, err := p.terminated(ctx, job)
		if err != nil {
			return doc, false, err
		}
		if state := states[j.Task]; state != nil {
			doc = runresult.OrNoResult([]byte(state.Message))
		}
		switch {
		case succeeded(doc.Outcome) && !doc.Completed:
			doc = runresult.Document{Outcome: runresult.Incomplete, Message: MessageNoMarker}
		case deadline && !succeeded(doc.Outcome):
			doc = runresult.Document{Outcome: runresult.Timeout, Message: MessageDeadline}
		case p.m != nil && job.Annotations[AnnotationMachineUID] != string(p.m.UID):
			doc = runresult.Document{Outcome: runresult.Failed, Message: MessageMachineReplaced}
		}
	}
	if err := p.deleteEgress(ctx, j.Name); err != nil {
		return doc, false, err
	}
	p.w.Status.Job = nil
	p.w.Status.Attempt++
	return doc, true, nil
}

// node reads the Node of the worker. mine is whether it is this machine: the
// kubelet's machine ID is the one read over the pinned SSH session.
func (p *workerPass) node(ctx context.Context) (n *corev1.Node, mine bool, err error) {
	n = &corev1.Node{}
	if err := p.Reader.Get(ctx, types.NamespacedName{Name: p.w.Name}, n); err != nil {
		return nil, false, client.IgnoreNotFound(err)
	}
	f := p.w.Status.Facts
	return n, f != nil && f.MachineID != "" && n.Status.NodeInfo.MachineID == f.MachineID, nil
}

// readBack reads whether the joined machine works in the cluster.
func (p *workerPass) readBack(ctx context.Context) (ctrl.Result, error) {
	s := &p.w.Status
	phase := v1alpha1.WorkerJoining
	if s.Phase == v1alpha1.WorkerReady || s.Phase == v1alpha1.WorkerNotReady {
		phase = v1alpha1.WorkerNotReady
	}
	n, mine, err := p.node(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}
	if n == nil {
		if phase == v1alpha1.WorkerJoining && p.now().Sub(s.JoinedAt.Time) > workerRegister {
			// The next pass checks the machine and joins it again with a new secret.
			s.JoinRequestedAt = nil
			at := metav1.NewTime(p.now())
			s.JoinedAt, s.RetryAt = nil, &at
			return p.say(ctx, phase, WorkerReasonNodeMissing, "the agent did not register its Node within "+workerRegister.String()+"; the machine joins again", workerLook)
		}
		return p.say(ctx, phase, WorkerReasonNodeMissing, "the agent runs and the cluster has no Node "+p.w.Name, workerLook)
	}
	if !mine {
		return p.say(ctx, phase, WorkerReasonNodeOther, "the Node "+n.Name+" is another machine than the one that was read; nothing is changed on it", workerLook)
	}
	// The Node has a certificate of its own now: the join secret has done its work.
	if _, err := p.takeBack(ctx); err != nil {
		return ctrl.Result{}, err
	}
	if err := p.keepApart(ctx, n, false); err != nil {
		return ctrl.Result{}, err
	}
	if arch := n.Labels[corev1.LabelArchStable]; arch != s.Facts.Architecture {
		return p.say(ctx, phase, WorkerReasonNodeNotReady, "the Node has the architecture label "+strconv.Quote(arch)+", the machine is "+s.Facts.Architecture, workerLook)
	}
	if !nodeReady(n) {
		return p.say(ctx, phase, WorkerReasonNodeNotReady, "the Node is not ready", workerLook)
	}
	missing, err := p.missingParts(ctx, n)
	if err != nil {
		return ctrl.Result{}, err
	}
	if len(missing) > 0 {
		return p.say(ctx, phase, WorkerReasonParts, "these parts of every node do not run there yet: "+strings.Join(missing, ", "), workerLook)
	}
	nodes := &corev1.NodeList{}
	if err := p.Reader.List(ctx, nodes); err != nil {
		return ctrl.Result{}, err
	}
	mode, reason, message, err := p.encryption(ctx, nodes.Items, true)
	if err != nil {
		return ctrl.Result{}, err
	}
	if reason != "" {
		return p.say(ctx, phase, reason, message, workerLook)
	}
	s.Facts.K3sVersion = n.Status.NodeInfo.KubeletVersion
	return p.say(ctx, v1alpha1.WorkerReady, WorkerReasonReady, "the Node and the parts that run on every node are ready; the traffic between the nodes is encrypted with "+mode, workerWatch)
}

// takeBack has the join secret of the machine ended, and reports whether it
// opens nothing any more: it was taken back, or its own end has passed.
func (p *workerPass) takeBack(ctx context.Context) (bool, error) {
	s := &p.w.Status
	if s.JoinRequestedAt != nil {
		s.JoinRequestedAt = nil
		if err := p.save(ctx); err != nil {
			return false, err
		}
	}
	return s.Grant == nil || !p.now().Before(s.Grant.ExpiresAt.Time), nil
}

// keepApart sets the taint and the label of a joined machine when they are
// missing, and with cordon stops the scheduler from placing anything there.
func (p *workerPass) keepApart(ctx context.Context, n *corev1.Node, cordon bool) error {
	old := n.DeepCopy()
	taint := corev1.Taint{Key: runner.WorkerLabel, Value: runner.WorkerTaintValue, Effect: corev1.TaintEffectNoSchedule}
	if !slices.ContainsFunc(n.Spec.Taints, func(t corev1.Taint) bool { return t.MatchTaint(&taint) && t.Value == taint.Value }) {
		n.Spec.Taints = append(slices.DeleteFunc(n.Spec.Taints, func(t corev1.Taint) bool { return t.MatchTaint(&taint) }), taint)
	}
	if n.Labels == nil {
		n.Labels = map[string]string{}
	}
	n.Labels[runner.WorkerLabel] = p.w.Name
	n.Spec.Unschedulable = n.Spec.Unschedulable || cordon
	if equalJSON(old, n) {
		return nil
	}
	if err := p.Client.Patch(ctx, n, client.MergeFromWithOptions(old, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("set the taint and the label of the Node %s: %w", n.Name, err)
	}
	return nil
}

func nodeReady(n *corev1.Node) bool {
	return slices.ContainsFunc(n.Status.Conditions, func(c corev1.NodeCondition) bool {
		return c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue
	})
}

// silent reports whether the Node has not been ready for longer than a cut of
// its network that passes. Only then may what runs there count as lost.
func (p *workerPass) silent(n *corev1.Node) bool {
	since := n.CreationTimestamp
	for _, c := range n.Status.Conditions {
		if c.Type != corev1.NodeReady {
			continue
		}
		if c.Status == corev1.ConditionTrue {
			return false
		}
		since = c.LastTransitionTime
	}
	return p.now().Sub(since.Time) >= workerSilent
}

// missingParts names the DaemonSets that belong on the Node and have no ready
// Pod there: each that places a Pod on every node, whatever its taints, and each
// that placed one there.
func (p *workerPass) missingParts(ctx context.Context, n *corev1.Node) ([]string, error) {
	sets := &appsv1.DaemonSetList{}
	if err := p.Reader.List(ctx, sets); err != nil {
		return nil, fmt.Errorf("list the DaemonSets: %w", err)
	}
	pods, err := p.podsOn(ctx, n.Name)
	if err != nil {
		return nil, err
	}
	missing := map[string]bool{}
	for _, d := range sets.Items {
		if onEveryNode(&d.Spec.Template.Spec, n) {
			missing[d.Namespace+"/"+d.Name] = true
		}
	}
	ready := map[string]bool{}
	for i := range pods {
		owner := metav1.GetControllerOf(&pods[i])
		if owner == nil || owner.Kind != "DaemonSet" || pods[i].DeletionTimestamp != nil {
			continue
		}
		name := pods[i].Namespace + "/" + owner.Name
		missing[name] = true
		ready[name] = ready[name] || slices.ContainsFunc(pods[i].Status.Conditions, func(c corev1.PodCondition) bool {
			return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
		})
	}
	var out []string
	for name := range missing {
		if !ready[name] {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out, nil
}

// onEveryNode reports whether a DaemonSet with this Pod template places a Pod on
// the Node for sure: its node selector fits, it has no affinity, and it
// tolerates every taint.
func onEveryNode(spec *corev1.PodSpec, n *corev1.Node) bool {
	for k, v := range spec.NodeSelector {
		if n.Labels[k] != v {
			return false
		}
	}
	return (spec.Affinity == nil || spec.Affinity.NodeAffinity == nil) && slices.ContainsFunc(spec.Tolerations, func(t corev1.Toleration) bool {
		return t.Key == "" && t.Operator == corev1.TolerationOpExists && (t.Effect == "" || t.Effect == corev1.TaintEffectNoSchedule)
	})
}

func (p *workerPass) podsOn(ctx context.Context, node string) ([]corev1.Pod, error) {
	pods := &corev1.PodList{}
	if err := p.Reader.List(ctx, pods, client.MatchingFields{podNodeField: node}); err != nil {
		return nil, fmt.Errorf("list the Pods of the Node %s: %w", node, err)
	}
	return pods.Items, nil
}
