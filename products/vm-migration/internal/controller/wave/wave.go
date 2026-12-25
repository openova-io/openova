// Package wave reconciles MigrationWave objects. It counts the machines of the
// wave's Migrations by stage, reports an order entry that names no Migration
// of the wave, reports a window that closed while a machine had not begun its
// cutover, and says when the gateway of the wave's network extension may move
// to the Sovereign.
//
// The wave only reports. The Migration controller reads the wave to decide
// when a group of machines may begin its cutover.
package wave

import (
	"context"
	"fmt"
	"net/netip"
	"sort"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
)

// Config is the part of the controller's configuration the wave reads.
type Config struct {
	// Namespace is the one namespace the controller works in.
	Namespace string
}

// Reconciler writes the status of a MigrationWave.
type Reconciler struct {
	// Client is the manager's client: cached reads and the status write.
	Client client.Client
	Config Config
	// Now is the clock; nil is time.Now.
	Now func() time.Time
}

// SetupWithManager registers the reconciler with mgr. A change of any
// Migration, MigrationPlan or NetworkMap of the namespace looks at every wave
// again: a Migration may have left a wave, and the gateway of a wave depends on
// Migrations that are not in it.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).Named("migrationwave").
		For(&migrationv1alpha1.MigrationWave{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&migrationv1alpha1.Migration{}, handler.EnqueueRequestsFromMapFunc(r.waves)).
		Watches(&migrationv1alpha1.MigrationPlan{}, handler.EnqueueRequestsFromMapFunc(r.waves)).
		Watches(&migrationv1alpha1.NetworkMap{}, handler.EnqueueRequestsFromMapFunc(r.waves)).
		Complete(r)
}

// waves maps an object to every wave of its namespace.
func (r *Reconciler) waves(ctx context.Context, obj client.Object) []reconcile.Request {
	if obj.GetNamespace() != r.Config.Namespace {
		return nil
	}
	list := &migrationv1alpha1.MigrationWaveList{}
	if err := r.Client.List(ctx, list, client.InNamespace(obj.GetNamespace())); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "listing the waves", "object", obj.GetName())
		return nil
	}
	requests := make([]reconcile.Request, 0, len(list.Items))
	for i := range list.Items {
		w := &list.Items[i]
		requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: w.Namespace, Name: w.Name}})
	}
	return requests
}

func (r *Reconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// Reconcile writes the status of one wave and asks to be called again when its
// window opens or closes.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if req.Namespace != r.Config.Namespace {
		return ctrl.Result{}, nil
	}
	w := &migrationv1alpha1.MigrationWave{}
	if err := r.Client.Get(ctx, req.NamespacedName, w); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if w.DeletionTimestamp != nil {
		return ctrl.Result{}, nil
	}
	migs := &migrationv1alpha1.MigrationList{}
	if err := r.Client.List(ctx, migs, client.InNamespace(w.Namespace)); err != nil {
		return ctrl.Result{}, fmt.Errorf("listing the migrations: %w", err)
	}
	plans := &migrationv1alpha1.MigrationPlanList{}
	if err := r.Client.List(ctx, plans, client.InNamespace(w.Namespace)); err != nil {
		return ctrl.Result{}, fmt.Errorf("listing the migration plans: %w", err)
	}
	nets := &migrationv1alpha1.NetworkMapList{}
	if err := r.Client.List(ctx, nets, client.InNamespace(w.Namespace)); err != nil {
		return ctrl.Result{}, fmt.Errorf("listing the network maps: %w", err)
	}

	now := metav1.NewTime(r.now())
	members := membersOf(w, migs.Items)
	want := w.Status.DeepCopy()
	want.ObservedGeneration = w.Generation
	want.Counts = count(members)
	meta.SetStatusCondition(&want.Conditions, readyCondition(w, members, now))
	meta.SetStatusCondition(&want.Conditions, missedCondition(w, members, now))
	want.ReadyForGatewayMove = gatewayMove(w, migs.Items, plans.Items, nets.Items)
	if !equality.Semantic.DeepEqual(*want, w.Status) {
		w.Status = *want
		if err := r.Client.Status().Update(ctx, w); err != nil {
			return ctrl.Result{}, fmt.Errorf("writing the status of wave %s: %w", w.Name, err)
		}
	}
	return ctrl.Result{RequeueAfter: next(w, now.Time)}, nil
}

// membersOf is the Migrations that name the wave, by name.
func membersOf(w *migrationv1alpha1.MigrationWave, all []migrationv1alpha1.Migration) []*migrationv1alpha1.Migration {
	var members []*migrationv1alpha1.Migration
	for i := range all {
		m := &all[i]
		if m.Spec.Wave == w.Name && m.DeletionTimestamp == nil {
			members = append(members, m)
		}
	}
	sort.Slice(members, func(a, b int) bool { return members[a].Name < members[b].Name })
	return members
}

// count is the machines of the members by stage.
func count(members []*migrationv1alpha1.Migration) migrationv1alpha1.WaveCounts {
	var c migrationv1alpha1.WaveCounts
	for _, m := range members {
		for i := range m.Status.VMs {
			c.Total++
			switch phase := m.Status.VMs[i].Phase; {
			case waiting(phase):
				c.Awaiting++
			case cuttingOver(phase):
				c.CuttingOver++
			case phase == migrationv1alpha1.MachinePhaseLanded:
				c.Landed++
			case phase == migrationv1alpha1.MachinePhaseAccepted:
				c.Accepted++
			case phase == migrationv1alpha1.MachinePhaseFailed:
				c.Failed++
			case phase == migrationv1alpha1.MachinePhaseRolledBack:
				c.RolledBack++
			}
		}
	}
	return c
}

// waiting is a machine that has not begun its cutover.
func waiting(phase migrationv1alpha1.MachinePhase) bool {
	switch phase {
	case "", migrationv1alpha1.MachinePhasePending, migrationv1alpha1.MachinePhaseInitialCopy,
		migrationv1alpha1.MachinePhaseSyncing, migrationv1alpha1.MachinePhaseAwaitingCutover:
		return true
	}
	return false
}

// cuttingOver is a machine between its fence and its probe.
func cuttingOver(phase migrationv1alpha1.MachinePhase) bool {
	switch phase {
	case migrationv1alpha1.MachinePhaseFencing, migrationv1alpha1.MachinePhaseFinalSync,
		migrationv1alpha1.MachinePhaseConverting, migrationv1alpha1.MachinePhaseLanding,
		migrationv1alpha1.MachinePhaseValidating:
		return true
	}
	return false
}

// ended is a Migration that moves no machine any more.
func ended(phase migrationv1alpha1.MigrationPhase) bool {
	switch phase {
	case migrationv1alpha1.MigrationPhaseAccepted, migrationv1alpha1.MigrationPhaseFailed,
		migrationv1alpha1.MigrationPhaseCanceled, migrationv1alpha1.MigrationPhaseRolledBack:
		return true
	}
	return false
}

// readyCondition is False while an order entry names no Migration of the wave.
func readyCondition(w *migrationv1alpha1.MigrationWave, members []*migrationv1alpha1.Migration, now metav1.Time) metav1.Condition {
	known := map[string]bool{}
	for _, m := range members {
		known[m.Name] = true
	}
	var unknown []string
	for _, o := range w.Spec.Order {
		if !known[string(o)] {
			unknown = append(unknown, string(o))
		}
	}
	c := metav1.Condition{
		Type: migrationv1alpha1.ConditionReady, Status: metav1.ConditionTrue, Reason: migrationv1alpha1.ReasonWaveReady,
		Message:            fmt.Sprintf("the wave has %d Migrations", len(members)),
		ObservedGeneration: w.Generation, LastTransitionTime: now,
	}
	if len(unknown) > 0 {
		c.Status, c.Reason = metav1.ConditionFalse, migrationv1alpha1.ReasonOrderUnknown
		c.Message = "the order names " + strings.Join(unknown, ", ") + ", which name no Migration of the wave"
	}
	return c
}

// missedCondition is True once the window has closed while a machine of a
// running Migration of the wave had not begun its cutover. A rehearsal never
// cuts over and is not counted. A miss is fixed at the close: a machine canceled
// or failed afterwards does not turn it into a kept window, while the window of
// the same generation stays closed.
func missedCondition(w *migrationv1alpha1.MigrationWave, members []*migrationv1alpha1.Migration, now metav1.Time) metav1.Condition {
	closed, left := !now.Before(&w.Spec.Window.NotAfter), 0
	if closed {
		if old := meta.FindStatusCondition(w.Status.Conditions, migrationv1alpha1.ConditionWindowMissed); old != nil &&
			old.Status == metav1.ConditionTrue && old.ObservedGeneration == w.Generation {
			return *old
		}
		for _, m := range members {
			if m.Spec.Rehearsal || ended(m.Status.Phase) {
				continue
			}
			for i := range m.Status.VMs {
				if waiting(m.Status.VMs[i].Phase) {
					left++
				}
			}
		}
	}
	c := metav1.Condition{
		Type: migrationv1alpha1.ConditionWindowMissed, Status: metav1.ConditionFalse, Reason: migrationv1alpha1.ReasonWindowKept,
		Message:            "the window is still open",
		ObservedGeneration: w.Generation, LastTransitionTime: now,
	}
	switch {
	case left > 0:
		c.Status, c.Reason = metav1.ConditionTrue, migrationv1alpha1.ReasonWindowMissed
		c.Message = fmt.Sprintf("%d of the wave's machines had not begun their cutover when the window closed at %s",
			left, w.Spec.Window.NotAfter.UTC().Format(time.RFC3339))
	case closed:
		c.Message = "no machine of the wave was left before its cutover when the window closed"
	}
	return c
}

// next is when the window opens or closes, whichever comes first from now.
func next(w *migrationv1alpha1.MigrationWave, now time.Time) time.Duration {
	if t := w.Spec.Window.NotBefore.Time; now.Before(t) {
		return t.Sub(now)
	}
	if t := w.Spec.Window.NotAfter.Time; now.Before(t) {
		return t.Sub(now)
	}
	return 0
}

// gatewayMove says whether the gateway of the wave's extension may move to the
// Sovereign: every machine a network map puts onto the extension is Accepted
// and no machine of a running Migration still has a source address inside the
// extension's range. Anything not known yet (a range not resolved, no machine
// mapped) is not ready.
func gatewayMove(w *migrationv1alpha1.MigrationWave, migs []migrationv1alpha1.Migration,
	plans []migrationv1alpha1.MigrationPlan, nets []migrationv1alpha1.NetworkMap) bool {
	if w.Spec.ExtensionRef == "" {
		return false
	}
	// No range onto the extension leaves no machine mapped, which is not ready.
	sources, ranges, ok := extensionNetworks(w.Spec.ExtensionRef, nets)
	if !ok {
		return false
	}
	accepted := map[string]bool{}
	for i := range migs {
		for _, vm := range migs[i].Status.VMs {
			if vm.Phase == migrationv1alpha1.MachinePhaseAccepted {
				accepted[migs[i].Spec.Plan+"/"+vm.ID] = true
			}
		}
	}
	byName := map[string]*migrationv1alpha1.MigrationPlan{}
	mapped := 0
	for i := range plans {
		p := &plans[i]
		byName[p.Name] = p
		onto := sources[p.Spec.Map.Network]
		for _, vm := range p.Status.VMs {
			if !attached(vm, onto) {
				continue
			}
			mapped++
			if !accepted[p.Name+"/"+vm.ID] {
				return false
			}
		}
	}
	if mapped == 0 {
		return false
	}
	for i := range migs {
		m := &migs[i]
		p := byName[m.Spec.Plan]
		if ended(m.Status.Phase) || p == nil {
			continue
		}
		for _, id := range machinesOf(m, p) {
			if accepted[p.Name+"/"+id] {
				continue
			}
			if inside(p, id, ranges) {
				return false
			}
		}
	}
	return true
}

// extensionNetworks is, by network map, the source networks the map puts onto
// the extension, and the ranges they land in. ok is false when a range is not
// resolved yet or cannot be read.
func extensionNetworks(ext string, nets []migrationv1alpha1.NetworkMap) (map[string]map[string]bool, []netip.Prefix, bool) {
	sources := map[string]map[string]bool{}
	var ranges []netip.Prefix
	for i := range nets {
		n := &nets[i]
		for _, e := range n.Spec.Map {
			if e.Destination.Type != migrationv1alpha1.NetworkDestinationExtension || e.Destination.ExtensionRef != ext {
				continue
			}
			prefix, ok := resolved(n, e.Source.ID)
			if !ok {
				return nil, nil, false
			}
			if sources[n.Name] == nil {
				sources[n.Name] = map[string]bool{}
			}
			sources[n.Name][e.Source.ID] = true
			ranges = append(ranges, prefix)
		}
	}
	return sources, ranges, true
}

// resolved is the range the map resolved for a source network.
func resolved(n *migrationv1alpha1.NetworkMap, source string) (netip.Prefix, bool) {
	for _, r := range n.Status.Resolved {
		if r.SourceID != source {
			continue
		}
		prefix, err := netip.ParsePrefix(r.CIDR)
		if err != nil {
			return netip.Prefix{}, false
		}
		return prefix.Masked(), true
	}
	return netip.Prefix{}, false
}

// attached says whether a machine has a network card on one of the source
// networks.
func attached(vm migrationv1alpha1.PlanVMStatus, onto map[string]bool) bool {
	for _, nic := range vm.NICs {
		if onto[nic.NetworkID] {
			return true
		}
	}
	return false
}

// machinesOf is the machines a Migration moves: the ones it names, or every
// machine of its plan.
func machinesOf(m *migrationv1alpha1.Migration, p *migrationv1alpha1.MigrationPlan) []string {
	if len(m.Spec.VMs) > 0 {
		return m.Spec.VMs
	}
	ids := make([]string, 0, len(p.Spec.VMs))
	for _, vm := range p.Spec.VMs {
		ids = append(ids, vm.ID)
	}
	return ids
}

// inside says whether a source address of the machine may lie in one of the
// ranges. A machine the plan has not reported, or an address that cannot be
// read, may: the gateway does not move on what is not known.
func inside(p *migrationv1alpha1.MigrationPlan, id string, ranges []netip.Prefix) bool {
	for _, vm := range p.Status.VMs {
		if vm.ID != id {
			continue
		}
		for _, nic := range vm.NICs {
			if nic.IP == "" {
				continue
			}
			addr, err := netip.ParseAddr(nic.IP)
			if err != nil {
				return true
			}
			for _, r := range ranges {
				if r.Contains(addr) {
					return true
				}
			}
		}
		return false
	}
	return true
}
