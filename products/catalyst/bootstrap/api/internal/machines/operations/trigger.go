package operations

import (
	"context"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
)

// ReasonMachineCreated is spec.reason of the run the trigger starts.
const ReasonMachineCreated = "machine-created"

// TriggerWindow is how long a ready Machine still gets the runs of the trigger: from the
// time its condition Enrolled turned true, or, for a node, from its creation. A Machine
// past it gets none: neither from the initial list of a controller start, nor when it
// turns Active again after Stale.
const TriggerWindow = time.Hour

// Trigger starts one scan run for a Machine when it first becomes ready to be scanned (see
// MachineReady), for every ScanPolicy that selects it and carries the trigger
// machine-created.
type Trigger struct {
	Client client.Client
	// Retention is how long a finished run is kept (Settings.Retention). The window of
	// the trigger is TriggerWindow, cut to Retention when that is shorter, so the run of a
	// policy for a Machine still exists while the window lasts; zero means TriggerWindow.
	Retention time.Duration
	// Now is the clock; nil is time.Now.
	Now func() time.Time
}

// SetupWithManager registers the controller with the events of Predicate.
func (g *Trigger) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("scan-trigger").
		For(newObject(v1alpha1.MachineKind), builder.WithPredicates(g.Predicate())).
		Complete(g)
}

// Predicate passes a Machine that is created ready and an update that makes a Machine
// ready, each only while the Machine is within the window (see TriggerWindow). The
// initial list of every controller start comes as create events: a Machine still
// within the window may have missed its update while no controller ran, and its run of
// a policy, if any, still exists, so it gets no second one. Delete and generic events
// are dropped.
func (g *Trigger) Predicate() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc:  func(e event.CreateEvent) bool { return g.due(e.Object) },
		UpdateFunc:  func(e event.UpdateEvent) bool { return g.due(e.ObjectNew) && !MachineReady(e.ObjectOld) },
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// MachineReady reports whether the object is a Machine in the phase Active with a known OS
// (see OSKnown) that a scan can reach: a node that is not quarantined, or any other
// Machine with the condition Enrolled true.
func MachineReady(o client.Object) bool {
	m, ok := machineOf(o)
	if !ok {
		return false
	}
	_, ready := readySince(m)
	return ready
}

// machineOf reads the object as a Machine.
func machineOf(o client.Object) (*v1alpha1.Machine, bool) {
	u, ok := o.(*unstructured.Unstructured)
	if !ok {
		return nil, false
	}
	m, err := v1alpha1.MachineFromUnstructured(u)
	return m, err == nil
}

// readySince reports whether the Machine is ready (see MachineReady) and the time its
// window starts. The scan the trigger starts needs the OS, so the trigger fires only once
// it is there. A Machine reached over SSH gets its OS and the condition Enrolled from its
// facts run. The scan of a node is a Job on that node: it needs no pinned identity, no run
// before it ever sets Enrolled, and the inventory writes the OS the node reports, so the
// window of a node starts at its creation.
func readySince(m *v1alpha1.Machine) (time.Time, bool) {
	if m.Status.Phase != v1alpha1.PhaseActive || !OSKnown(m) {
		return time.Time{}, false
	}
	if m.Spec.Class == v1alpha1.ClassNode {
		return m.CreationTimestamp.Time, !meta.IsStatusConditionTrue(m.Status.Conditions, v1alpha1.ConditionQuarantined)
	}
	enrolled := meta.FindStatusCondition(m.Status.Conditions, v1alpha1.ConditionEnrolled)
	if enrolled == nil || enrolled.Status != metav1.ConditionTrue {
		return time.Time{}, false
	}
	return enrolled.LastTransitionTime.Time, true
}

// due reports whether the object is a ready Machine whose window started less than its
// length ago.
func (g *Trigger) due(o client.Object) bool {
	m, ok := machineOf(o)
	if !ok {
		return false
	}
	since, ready := readySince(m)
	if !ready {
		return false
	}
	now, window := time.Now(), TriggerWindow
	if g.Now != nil {
		now = g.Now()
	}
	if g.Retention > 0 {
		window = min(window, g.Retention)
	}
	return now.Sub(since) < window
}

// Reconcile creates the run of each policy that selects the Machine while it is ready
// and within the window.
func (g *Trigger) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	u := newObject(v1alpha1.MachineKind)
	if err := g.Client.Get(ctx, req.NamespacedName, u); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !g.due(u) {
		return ctrl.Result{}, nil
	}
	m, err := v1alpha1.MachineFromUnstructured(u)
	if err != nil {
		return ctrl.Result{}, err
	}
	namespaces := []string{m.Namespace}
	if m.Namespace != PlatformNamespace {
		namespaces = append(namespaces, PlatformNamespace)
	}
	for _, ns := range namespaces {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(v1alpha1.ScanPolicyKind.GroupVersion().WithKind(v1alpha1.ScanPolicyKind.Kind + "List"))
		if err := g.Client.List(ctx, list, client.InNamespace(ns)); err != nil {
			return ctrl.Result{}, fmt.Errorf("list ScanPolicies of %s: %w", ns, err)
		}
		for i := range list.Items {
			p, err := v1alpha1.ScanPolicyFromUnstructured(&list.Items[i])
			if err != nil || !Selects(p, m) {
				continue
			}
			if err := g.createRun(ctx, p, m); err != nil {
				return ctrl.Result{}, err
			}
		}
	}
	return ctrl.Result{}, nil
}

// Selects reports whether the policy starts a run on machine-created for the Machine: a
// valid policy that is not suspended, carries the trigger, covers the Machine's
// namespace and whose selector matches its labels.
func Selects(p *v1alpha1.ScanPolicy, m *v1alpha1.Machine) bool {
	plan, err := PlanOf(p)
	if err != nil || p.Spec.Suspended || !p.Spec.HasTrigger(v1alpha1.TriggerMachineCreated) {
		return false
	}
	covered := false
	for _, ns := range plan.Namespaces {
		covered = covered || ns == m.Namespace
	}
	selector, err := metav1.LabelSelectorAsSelector(&p.Spec.MachineSelector)
	return covered && err == nil && selector.Matches(labels.Set(m.Labels))
}

// TriggerRunName is the name of the run a policy starts for one Machine: the same policy
// and Machine always give the same name. The run is kept for the retention, which is at
// least the window of the trigger, so a Machine gets at most one run per policy.
func TriggerRunName(p *v1alpha1.ScanPolicy, m *v1alpha1.Machine) string {
	return RunName(p.Name, string(p.UID)+"/"+ReasonMachineCreated+"/"+string(m.UID), m.CreationTimestamp.Time)
}

// createRun creates the run of one policy for one Machine. A run that exists already is
// that run and is left as it is.
func (g *Trigger) createRun(ctx context.Context, p *v1alpha1.ScanPolicy, m *v1alpha1.Machine) error {
	run := &v1alpha1.MachineRun{
		ObjectMeta: metav1.ObjectMeta{Name: TriggerRunName(p, m), Namespace: p.Namespace},
		Spec: v1alpha1.MachineRunSpec{
			Kind:        v1alpha1.RunKindScan,
			PolicyRef:   v1alpha1.PolicyRef{Kind: v1alpha1.ScanPolicyKind.Kind, Name: p.Name},
			Targets:     []string{m.Namespace + "/" + m.Name},
			RequestedBy: v1alpha1.RequestedByController,
			Reason:      ReasonMachineCreated,
		},
	}
	return createPolicyRun(ctx, g.Client, run)
}
