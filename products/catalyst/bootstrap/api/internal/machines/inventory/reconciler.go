package inventory

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	crsource "sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/source"
)

// Reconciler keeps the Machines of one MachineSource per reconcile. It is the only
// writer of Machine objects. Reader lists what a source reads; in the manager it is
// the manager's client, so Nodes come from the Node informer and VirtualMachines and
// the facts are read from the API server.
type Reconciler struct {
	Client client.Client
	Reader client.Reader
	Now    func() time.Time

	// watchVirtualMachines starts the watch of the VirtualMachines of one
	// namespace; nil watches nothing. SetupWithManager sets it.
	watchVirtualMachines func(namespace string) error
	// startWatch runs a long-lived function until the manager stops; nil runs
	// nothing. SetupWithManager sets it.
	startWatch func(run func(context.Context)) error
	// cloudHook, when set, sees every cloud-account source before it is read (tests).
	cloudHook func(*source.CloudAccount)
	// hypervisorHook, when set, sees every hypervisor source before it is read (tests).
	hypervisorHook func(*source.Hypervisor)
	// events receives one event per change a cloud account pushes.
	events chan event.GenericEvent

	mu           sync.Mutex
	vmNamespaces map[string]bool
	cloudWatches map[types.NamespacedName]*cloudWatch
}

// cloudWatch is the watch of one cloud-account MachineSource at one generation.
type cloudWatch struct {
	generation int64
	stop       context.CancelFunc
	done       bool
}

// SetupWithManager registers the controller: one reconcile per MachineSource when its
// spec changes or a person asks for a refresh (rule 16), one reconcile of every
// MachineSource of type nodes when a Node is added, removed or changes a fact a
// Machine records, one reconcile of the declared MachineSources of a namespace when
// one of its VirtualMachines changes, and one reconcile of a cloud-account
// MachineSource when its cloud account pushes a change or the declared machines
// change.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.events = make(chan event.GenericEvent, 64)
	c, err := ctrl.NewControllerManagedBy(mgr).
		Named("inventory").
		For(newObject(v1alpha1.MachineSourceKind), builder.WithPredicates(predicate.Or[client.Object](predicate.GenerationChangedPredicate{}, RefreshAsked()))).
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(r.NodeSources), builder.WithPredicates(NodeFactsChanged())).
		WatchesRawSource(crsource.Channel[client.Object](r.events, &handler.EnqueueRequestForObject{})).
		Build(r)
	if err != nil {
		return err
	}
	r.startWatch = func(run func(context.Context)) error {
		return mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
			run(ctx)
			return nil
		}))
	}
	r.watchVirtualMachines = func(namespace string) error {
		vms, err := cache.New(mgr.GetConfig(), cache.Options{
			HTTPClient:        mgr.GetHTTPClient(),
			Scheme:            mgr.GetScheme(),
			Mapper:            mgr.GetRESTMapper(),
			DefaultNamespaces: map[string]cache.Config{namespace: {}},
		})
		if err != nil {
			return fmt.Errorf("the cache of the VirtualMachines of %s: %w", namespace, err)
		}
		if err := mgr.Add(vms); err != nil {
			return fmt.Errorf("start the cache of the VirtualMachines of %s: %w", namespace, err)
		}
		return c.Watch(crsource.Kind[client.Object](vms, newObject(source.VirtualMachineKind), handler.EnqueueRequestsFromMapFunc(r.DeclaredSources)))
	}
	return nil
}

// NodeSources maps a Node event to every MachineSource of type nodes.
func (r *Reconciler) NodeSources(ctx context.Context, _ client.Object) []reconcile.Request {
	return r.sourcesOfType(ctx, source.TypeNodes)
}

// DeclaredSources maps a VirtualMachine event to every MachineSource of type
// declared in the VirtualMachine's namespace.
func (r *Reconciler) DeclaredSources(ctx context.Context, vm client.Object) []reconcile.Request {
	return r.sourcesOfType(ctx, source.TypeDeclared, client.InNamespace(vm.GetNamespace()))
}

func (r *Reconciler) sourcesOfType(ctx context.Context, sourceType string, opts ...client.ListOption) []reconcile.Request {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(v1alpha1.MachineSourceListKind)
	if err := r.Client.List(ctx, list, opts...); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "list MachineSources for an event", "type", sourceType)
		return nil
	}
	var out []reconcile.Request
	for i := range list.Items {
		if t, _, _ := unstructured.NestedString(list.Items[i].Object, "spec", "type"); t == sourceType {
			out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: list.Items[i].GetNamespace(), Name: list.Items[i].GetName()}})
		}
	}
	return out
}

// NodeFactsChanged passes every Node that is added or removed, and an update only when
// the Sighting made from the Node changes. Status heartbeats pass no event.
func NodeFactsChanged() predicate.Funcs {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldNode, ok1 := e.ObjectOld.(*corev1.Node)
			newNode, ok2 := e.ObjectNew.(*corev1.Node)
			return !ok1 || !ok2 || !reflect.DeepEqual(source.NodeSighting(oldNode), source.NodeSighting(newNode))
		},
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// RefreshAsked passes an update of a MachineSource whose annotation
// machines.openova.io/refresh-requested-at asks for an enumeration now (rule 16),
// and nothing else.
func RefreshAsked() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc: func(event.CreateEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			if e.ObjectOld == nil || e.ObjectNew == nil {
				return false
			}
			return RefreshRequested(e.ObjectOld.GetAnnotations()[v1alpha1.AnnotationRefreshRequested], e.ObjectNew.GetAnnotations()[v1alpha1.AnnotationRefreshRequested])
		},
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// hypervisorNamespace is the platform's namespace, the one the console writes
// the machine sources in.
const hypervisorNamespace = AccessNamespace

// SourceFor returns the Source that reads a MachineSource.
func (r *Reconciler) SourceFor(ms *v1alpha1.MachineSource) (source.Source, error) {
	switch ms.Spec.Type {
	case source.TypeNodes:
		return &source.Nodes{Reader: r.Reader, Now: r.Now}, nil
	case source.TypeDeclared:
		return &source.Declared{Reader: r.Reader, Namespace: ms.Namespace, Now: r.Now}, nil
	case source.TypeCloudAccount:
		if ms.Spec.Provider == "" || ms.Spec.CloudRegion == "" {
			return nil, errors.New("a source of type cloud-account needs spec.provider and spec.cloudRegion")
		}
		ca := &source.CloudAccount{Reader: r.Reader, Provider: ms.Spec.Provider, CloudRegion: ms.Spec.CloudRegion, Now: r.Now}
		if r.cloudHook != nil {
			r.cloudHook(ca)
		}
		return ca, nil
	case source.TypeHypervisor:
		if ms.Spec.Hypervisor == nil || ms.Spec.Hypervisor.Provider == "" {
			return nil, errors.New("a source of type hypervisor needs spec.hypervisor.provider")
		}
		// Every SourceProvider is the platform's, in the one namespace of the
		// migration controller. A source of another namespace would list the
		// platform's hypervisors into that namespace, so it is refused.
		if ms.Namespace != hypervisorNamespace {
			return nil, fmt.Errorf("a source of type hypervisor is accepted in the namespace %s only", hypervisorNamespace)
		}
		hv := &source.Hypervisor{Provider: ms.Spec.Hypervisor.Provider, Now: r.Now}
		if r.hypervisorHook != nil {
			r.hypervisorHook(hv)
		}
		return hv, nil
	}
	return nil, fmt.Errorf("spec.type %q is not a source type of this controller", ms.Spec.Type)
}

// Reconcile enumerates one MachineSource and brings its Machines in line with it.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	key := req.NamespacedName
	u := newObject(v1alpha1.MachineSourceKind)
	if err := r.Client.Get(ctx, key, u); err != nil {
		if apierrors.IsNotFound(err) {
			r.stopCloudWatch(key)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	ms, err := v1alpha1.MachineSourceFromUnstructured(u)
	if err != nil {
		return ctrl.Result{}, err
	}
	refuse := func(reason, message string) (ctrl.Result, error) {
		r.stopCloudWatch(key)
		return ctrl.Result{}, r.writeSource(ctx, ms, false, reason, message)
	}
	settings, err := SettingsOf(ms.Spec.Stale)
	if err != nil {
		return refuse("InvalidSpec", err.Error())
	}
	interval, err := IntervalOf(ms.Spec)
	if err != nil {
		return refuse("InvalidSpec", err.Error())
	}
	if ms.Spec.Suspended {
		return refuse("Suspended", "spec.suspended is true: nothing is enumerated")
	}
	src, err := r.SourceFor(ms)
	if err != nil {
		return refuse("InvalidSpec", err.Error())
	}
	watchErr := r.watch(ms, src)

	now := r.now()
	e, enumErr := src.Enumerate(ctx)
	// Rules 2, 8 and 10 read the Machines of every source. A failed read counts as
	// a failed enumeration, and no recorded finding changes.
	all, allErr := r.allMachines(ctx, "rules 2, 8 and 10")
	if enumErr == nil {
		enumErr = allErr
	}
	var declared map[string]bool
	if enumErr == nil {
		declared = DeclaredProviderIDs(all)
		e.Sightings = dropDeclared(ms.Spec.Type, e.Sightings, declared)
	}
	if enumErr != nil {
		e = source.Enumeration{StartedAt: now, FinishedAt: r.now()}
	}
	e.ID = NewULID(now)

	machines, err := r.listMachines(ctx, ms)
	if err != nil {
		return ctrl.Result{}, err
	}
	// A Machine of this source that a declared machine shadows (rule 2) is
	// deleted, whichever source enumerated first; it is no stale machine and
	// counts for no hold.
	purge := map[string]bool{}
	var active []string
	before := make([]*v1alpha1.Machine, 0, len(machines))
	for id, m := range machines {
		before = append(before, m.Machine)
		switch {
		case ShadowedByDeclared(ms.Spec.Type, m.Status.ProviderID, declared):
			purge[id] = true
		case m.Status.Phase == v1alpha1.PhaseActive:
			active = append(active, id)
		}
	}
	declaredBefore := DeclaredProviderIDs(before)
	sweep := DecideSweep(settings, e, enumErr, active, ms.Status.Held, now)
	ms.Status.Held = sweep.Held

	seen := metav1.NewTime(e.FinishedAt)
	listed := map[string]bool{}
	tags := map[string]map[string]string{}
	var created int32
	for _, sight := range e.Sightings {
		listed[sight.ExternalID] = true
		m := machines[sight.ExternalID]
		if m == nil {
			created++
			m = newMachine(ms, sight, seen)
			machines[sight.ExternalID] = m
		}
		observe(ms, m, sight, e.ID, seen)
		tags[sight.ExternalID] = sight.Tags
	}
	for _, id := range sweep.Mark {
		m := machines[id]
		m.Status.Phase, m.Status.StaleSince = v1alpha1.PhaseStale, &seen
	}
	var next time.Time
	for id, m := range machines {
		if listed[id] || purge[id] {
			continue
		}
		// The fence holds the clock: a fenced machine that is not listed stays
		// stale from now, so lifting the fence never retires or purges it at once.
		if MigrationFenced(ms.Spec.Type, m.Annotations) {
			if m.Status.StaleSince != nil {
				m.Status.StaleSince = &seen
			}
			continue
		}
		step, due := Age(settings, m.Status, now)
		switch step {
		case Retire:
			m.Status.Phase = v1alpha1.PhaseRetired
		case Purge:
			purge[id] = true
		}
		if !due.IsZero() && (next.IsZero() || due.Before(next)) {
			next = due
		}
	}

	ids := make([]string, 0, len(machines))
	var kept []*v1alpha1.Machine
	for id, m := range machines {
		ids = append(ids, id)
		if !purge[id] {
			kept = append(kept, m.Machine)
		}
	}
	sort.Strings(ids)
	// Rules 8 and 10 hold across sources: the Machines of every other source take
	// part, and a source whose record of a finding is now wrong runs again.
	var others []*v1alpha1.Machine
	for _, m := range all {
		if m.Namespace != ms.Namespace || m.Spec.SourceRef.Name != ms.Name {
			others = append(others, m)
		}
	}
	findings := Quarantine(append(kept, others...))
	r.enqueue(ctx, staleFindings(others, findings, now))
	for _, id := range ids {
		m := machines[id]
		if purge[id] {
			if err := r.deleteMachine(ctx, m); err != nil {
				return ctrl.Result{}, err
			}
			continue
		}
		var finding *Finding
		if f, ok := findings[types.NamespacedName{Namespace: m.Namespace, Name: m.Name}]; ok {
			finding = &f
		}
		if allErr == nil {
			SetQuarantine(&m.Status, finding, now)
		}
		t, ok := tags[id]
		if !ok {
			t = tagsOf(m.Labels)
		}
		if err := r.putMachine(ctx, m, m.obj == nil, LabelsOf(m.Machine, ms.Spec.LabelRules, t)); err != nil {
			return ctrl.Result{}, err
		}
	}
	// Rule 2 holds in either order: when the declared machines change, every
	// cloud-account source runs again and deletes what is now declared.
	if ms.Spec.Type == source.TypeDeclared && !maps.Equal(declaredBefore, DeclaredProviderIDs(kept)) {
		r.enqueue(ctx, r.sourcesOfType(ctx, source.TypeCloudAccount))
	}

	ms.Status.LastEnumeration = lastEnumeration(e, created, int32(len(sweep.Mark))) // #nosec G115 -- a count of Machines in one namespace
	reason, message, ready := "Enumerated", fmt.Sprintf("enumeration %s listed %d machines", e.ID, len(e.Sightings)), true
	if enumErr != nil {
		reason, message, ready = "EnumerationFailed", enumErr.Error(), false
	} else if !e.Complete {
		reason, message, ready = "Incomplete", fmt.Sprintf("enumeration %s did not read every scope: no Machine was marked stale", e.ID), false
	}
	if err := r.writeSource(ctx, ms, ready, reason, message, MayMarkStale(e, enumErr)); err != nil {
		return ctrl.Result{}, err
	}
	if enumErr != nil {
		return ctrl.Result{}, enumErr
	}
	if watchErr != nil {
		return ctrl.Result{}, watchErr
	}
	if interval > 0 {
		if due := now.Add(interval); next.IsZero() || due.Before(next) {
			next = due
		}
	}
	if next.IsZero() {
		return ctrl.Result{}, nil
	}
	return ctrl.Result{RequeueAfter: next.Sub(now)}, nil
}

func (r *Reconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// watch starts what tells the controller that the source changed: the
// VirtualMachines of the namespace for a declared source, the pushes of the cloud
// account for a cloud-account source. A source of another type stops a cloud watch
// the MachineSource had.
func (r *Reconciler) watch(ms *v1alpha1.MachineSource, src source.Source) error {
	key := types.NamespacedName{Namespace: ms.Namespace, Name: ms.Name}
	switch s := src.(type) {
	case *source.CloudAccount:
		return r.watchAccount(key, ms.Generation, s)
	case *source.Declared:
		r.stopCloudWatch(key)
		return r.watchNamespace(ms.Namespace)
	}
	r.stopCloudWatch(key)
	return nil
}

// watchNamespace watches the VirtualMachines of a namespace, once per namespace.
func (r *Reconciler) watchNamespace(namespace string) error {
	if r.watchVirtualMachines == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.vmNamespaces[namespace] {
		return nil
	}
	if err := r.watchVirtualMachines(namespace); err != nil {
		return err
	}
	if r.vmNamespaces == nil {
		r.vmNamespaces = map[string]bool{}
	}
	r.vmNamespaces[namespace] = true
	return nil
}

// watchAccount keeps one watch of the cloud account per MachineSource and
// generation. A pack that pushes nothing has no watch: the interval reads it. A
// watch that ended, or a new generation, starts a new watch. Each change the
// account pushes enqueues the MachineSource; no event is published.
func (r *Reconciler) watchAccount(key types.NamespacedName, generation int64, ca *source.CloudAccount) error {
	if r.startWatch == nil || !ca.Pushes() {
		r.stopCloudWatch(key)
		return nil
	}
	r.mu.Lock()
	if w := r.cloudWatches[key]; w != nil {
		if w.generation == generation && !w.done {
			r.mu.Unlock()
			return nil
		}
		w.stop()
	}
	stopped, stop := context.WithCancel(context.Background())
	w := &cloudWatch{generation: generation, stop: stop}
	if r.cloudWatches == nil {
		r.cloudWatches = map[types.NamespacedName]*cloudWatch{}
	}
	r.cloudWatches[key] = w
	r.mu.Unlock()
	finish := func() {
		r.mu.Lock()
		w.done = true
		r.mu.Unlock()
	}
	err := r.startWatch(func(ctx context.Context) {
		defer finish()
		wctx, cancel := context.WithCancel(ctx)
		defer cancel()
		defer context.AfterFunc(stopped, cancel)()
		err := ca.Watch(wctx, func(source.Change) {
			obj := newObject(v1alpha1.MachineSourceKind)
			obj.SetNamespace(key.Namespace)
			obj.SetName(key.Name)
			select {
			case r.events <- event.GenericEvent{Object: obj}:
			case <-wctx.Done():
			}
		})
		if err != nil && wctx.Err() == nil {
			ctrl.Log.WithName("inventory").Error(err, "the watch of the cloud account ended; the interval reads it until the next reconcile starts a new watch", "machineSource", key.String())
		}
	})
	if err != nil {
		finish()
		return fmt.Errorf("start the watch of the cloud account of %s: %w", key, err)
	}
	return nil
}

// stopCloudWatch stops the cloud watch of a MachineSource, if it has one.
func (r *Reconciler) stopCloudWatch(key types.NamespacedName) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if w := r.cloudWatches[key]; w != nil {
		w.stop()
		delete(r.cloudWatches, key)
	}
}

// dropDeclared applies rule 2 to the sightings of a source: a sighting whose
// provider id is the provider id of a declared machine of any namespace gets no
// Machine; declared holds the provider ids of the declared machines.
func dropDeclared(sourceType string, sightings []source.Sighting, declared map[string]bool) []source.Sighting {
	out := make([]source.Sighting, 0, len(sightings))
	for _, s := range sightings {
		if !ShadowedByDeclared(sourceType, s.ProviderID, declared) {
			out = append(out, s)
		}
	}
	return out
}

// allMachines reads the Machines of every namespace; why names the rule the read
// is for in its error.
func (r *Reconciler) allMachines(ctx context.Context, why string) ([]*v1alpha1.Machine, error) {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(v1alpha1.MachineListKind)
	if err := r.Client.List(ctx, list); err != nil {
		return nil, fmt.Errorf("list the Machines of every namespace for %s: %w", why, err)
	}
	all := make([]*v1alpha1.Machine, 0, len(list.Items))
	for i := range list.Items {
		m, err := v1alpha1.MachineFromUnstructured(&list.Items[i])
		if err != nil {
			return nil, err
		}
		all = append(all, m)
	}
	return all, nil
}

// staleFindings is the sources, once each and in order, of the Machines of others
// whose condition Quarantined differs from what findings holds for them. others
// are copies read for this one decision; their status is changed in place.
func staleFindings(others []*v1alpha1.Machine, findings map[types.NamespacedName]Finding, now time.Time) []reconcile.Request {
	seen := map[types.NamespacedName]bool{}
	var out []reconcile.Request
	for _, m := range others {
		var finding *Finding
		if f, ok := findings[types.NamespacedName{Namespace: m.Namespace, Name: m.Name}]; ok {
			finding = &f
		}
		src := types.NamespacedName{Namespace: m.Namespace, Name: m.Spec.SourceRef.Name}
		if SetQuarantine(&m.Status, finding, now) && !seen[src] {
			seen[src] = true
			out = append(out, reconcile.Request{NamespacedName: src})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return out
}

// enqueue reconciles each MachineSource of reqs through the channel of pushed
// changes; without the channel (no manager) it does nothing.
func (r *Reconciler) enqueue(ctx context.Context, reqs []reconcile.Request) {
	if r.events == nil {
		return
	}
	for _, req := range reqs {
		obj := newObject(v1alpha1.MachineSourceKind)
		obj.SetNamespace(req.Namespace)
		obj.SetName(req.Name)
		select {
		case r.events <- event.GenericEvent{Object: obj}:
		case <-ctx.Done():
			return
		}
	}
}

// machine is one Machine with the object it was read from, so that a write carries
// the resourceVersion it read. obj is nil for a Machine not created yet.
type machine struct {
	*v1alpha1.Machine
	obj *unstructured.Unstructured
}

func (r *Reconciler) listMachines(ctx context.Context, ms *v1alpha1.MachineSource) (map[string]*machine, error) {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(v1alpha1.MachineListKind)
	if err := r.Client.List(ctx, list, client.InNamespace(ms.Namespace), client.MatchingLabels{v1alpha1.LabelSource: ms.Name}); err != nil {
		return nil, fmt.Errorf("list Machines of %s/%s: %w", ms.Namespace, ms.Name, err)
	}
	out := map[string]*machine{}
	for i := range list.Items {
		m, err := v1alpha1.MachineFromUnstructured(&list.Items[i])
		if err != nil {
			return nil, err
		}
		if m.Spec.SourceRef.Name == ms.Name {
			out[m.Spec.ExternalID] = &machine{Machine: m, obj: &list.Items[i]}
		}
	}
	return out, nil
}

// newMachine is the Machine of a sighting no Machine holds yet.
func newMachine(ms *v1alpha1.MachineSource, sight source.Sighting, seen metav1.Time) *machine {
	class := string(sight.Class)
	return &machine{Machine: &v1alpha1.Machine{
		ObjectMeta: metav1.ObjectMeta{Name: MachineName(ms.Name, class, sight.ExternalID), Namespace: ms.Namespace},
		Spec:       v1alpha1.MachineSpec{SourceRef: v1alpha1.SourceRef{Name: ms.Name}, ExternalID: sight.ExternalID, Class: class},
		Status:     v1alpha1.MachineStatus{Phase: v1alpha1.PhaseActive, FirstSeen: &seen},
	}}
}

// observe records a sighting on its Machine.
func observe(ms *v1alpha1.MachineSource, m *machine, sight source.Sighting, enumeration string, seen metav1.Time) {
	st := &m.Status
	Revive(st)
	st.DisplayName, st.ProviderID, st.PowerState, st.Parent = sight.DisplayName, sight.ProviderID, string(sight.PowerState), sight.Parent
	st.Addresses, st.PrimaryAddress = nil, source.PrimaryAddress(sight.Addresses)
	for _, a := range sight.Addresses {
		st.Addresses = append(st.Addresses, v1alpha1.Address{Type: a.Type, IP: a.IP, MAC: a.MAC, Network: a.Network})
	}
	st.Fingerprint = &v1alpha1.Fingerprint{FirmwareUUID: sight.Fingerprint.FirmwareUUID, InstanceUUID: sight.Fingerprint.InstanceUUID, Serial: sight.Fingerprint.Serial, MachineID: sight.Fingerprint.MachineID}
	// A source that gives an OS is its writer; one that gives none keeps the OS the
	// operations controller's facts run wrote (see MachineStatus.OS).
	if sight.OSFamily != "" || sight.OSVersion != "" || sight.Arch != "" || sight.Kernel != "" {
		st.OS = &v1alpha1.OS{Family: sight.OSFamily, Version: sight.OSVersion, Arch: sight.Arch, Kernel: sight.Kernel}
	}
	st.Shape = nil
	if sight.Flavor != "" || sight.VCPU != 0 || sight.MemoryMiB != 0 {
		st.Shape = &v1alpha1.Shape{Flavor: sight.Flavor, VCPU: int32(sight.VCPU), MemoryMiB: int32(sight.MemoryMiB)} // #nosec G115 -- a machine's vCPUs and MiB of memory
	}
	st.Ownership, st.OwnerRef = OwnershipOf(ms.Spec.Type, sight, m.Annotations, ms.Namespace)
	st.LastSeen, st.LastEnumerationID = &seen, enumeration
}

// tagsOf are the labels of a Machine outside the group machines.openova.io: the
// tags of a machine this enumeration did not list are the ones it carries.
func tagsOf(labels map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range labels {
		if !strings.HasPrefix(k, v1alpha1.Group+"/") {
			out[k] = v
		}
	}
	return out
}

// putMachine writes a Machine with the labels given: its labels first, then its
// status. Nothing is sent for a part that did not change.
func (r *Reconciler) putMachine(ctx context.Context, m *machine, isNew bool, labels map[string]string) error {
	if isNew {
		m.Labels = labels
		obj, err := v1alpha1.MachineToUnstructured(m.Machine)
		if err != nil {
			return err
		}
		unstructured.RemoveNestedField(obj.Object, "status")
		if err := r.Client.Create(ctx, obj); err != nil {
			return fmt.Errorf("create Machine %s/%s: %w", m.Namespace, m.Name, err)
		}
		m.obj, m.ResourceVersion = obj, obj.GetResourceVersion()
	} else if !reflect.DeepEqual(m.obj.GetLabels(), labels) {
		m.obj.SetLabels(labels)
		if err := r.Client.Update(ctx, m.obj); err != nil {
			return fmt.Errorf("update the labels of Machine %s/%s: %w", m.Namespace, m.Name, err)
		}
		m.ResourceVersion = m.obj.GetResourceVersion()
	}
	m.Labels = labels
	obj, err := v1alpha1.MachineToUnstructured(m.Machine)
	if err != nil {
		return err
	}
	if !isNew && reflect.DeepEqual(obj.Object["status"], m.obj.Object["status"]) {
		return nil
	}
	if err := r.Client.Status().Update(ctx, obj); err != nil {
		return fmt.Errorf("update the status of Machine %s/%s: %w", m.Namespace, m.Name, err)
	}
	m.obj = obj
	return nil
}

func (r *Reconciler) deleteMachine(ctx context.Context, m *machine) error {
	if err := r.Client.Delete(ctx, m.obj, client.Preconditions{UID: &m.UID}); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("delete Machine %s/%s: %w", m.Namespace, m.Name, err)
	}
	return nil
}

// writeSource sets the conditions of a MachineSource and writes its status. complete
// is given only after an enumeration; without it, Complete and StaleHold are left as they are.
func (r *Reconciler) writeSource(ctx context.Context, ms *v1alpha1.MachineSource, ready bool, reason, message string, complete ...bool) error {
	set := func(kind string, ok bool, why, text string) {
		status := metav1.ConditionFalse
		if ok {
			status = metav1.ConditionTrue
		}
		meta.SetStatusCondition(&ms.Status.Conditions, metav1.Condition{Type: kind, Status: status, Reason: why, Message: text, ObservedGeneration: ms.Generation})
	}
	set(v1alpha1.ConditionReady, ready, reason, message)
	if len(complete) == 1 {
		if complete[0] {
			set(v1alpha1.ConditionComplete, true, "AllScopesRead", "the last enumeration read every scope")
		} else {
			set(v1alpha1.ConditionComplete, false, "Incomplete", "the last enumeration did not read every scope; nothing was marked stale")
		}
		if h := ms.Status.Held; h != nil {
			set(v1alpha1.ConditionStaleHold, true, "TooManyMissing", fmt.Sprintf("%d of %d active machines are missing; set spec.stale.releaseHoldFor to %s to mark them stale", h.WouldMarkStale, h.Live, h.EnumerationID))
		} else {
			set(v1alpha1.ConditionStaleHold, false, "NotHeld", "no sweep is held")
		}
	}
	obj, err := v1alpha1.MachineSourceToUnstructured(ms)
	if err != nil {
		return err
	}
	if err := r.Client.Status().Update(ctx, obj); err != nil {
		return fmt.Errorf("update the status of MachineSource %s/%s: %w", ms.Namespace, ms.Name, err)
	}
	return nil
}

func lastEnumeration(e source.Enumeration, created, marked int32) *v1alpha1.LastEnumeration {
	out := &v1alpha1.LastEnumeration{
		ID: e.ID, StartedAt: metav1.NewTime(e.StartedAt), FinishedAt: metav1.NewTime(e.FinishedAt),
		Complete: e.Complete, Sightings: int32(len(e.Sightings)), Created: created, MarkedStale: marked, // #nosec G115 -- a count of machines one source lists
	}
	for _, s := range e.Scopes {
		out.Scopes = append(out.Scopes, v1alpha1.ScopeStatus{Name: s.Name, Readable: s.Readable, Error: s.Error, Count: int32(s.Count)}) // #nosec G115 -- a count of machines one scope lists
	}
	return out
}

func newObject(gvk schema.GroupVersionKind) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvk)
	return u
}

// NewULID returns a ULID for the time t: 48 bits of milliseconds and 80 random bits,
// in the Crockford base-32 alphabet, 26 characters.
func NewULID(t time.Time) string {
	const alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	var b [16]byte
	binary.BigEndian.PutUint64(b[:8], uint64(t.UnixMilli())<<16) // #nosec G115 -- times after 1970
	if _, err := rand.Read(b[6:]); err != nil {
		panic(err)
	}
	hi, lo := binary.BigEndian.Uint64(b[:8]), binary.BigEndian.Uint64(b[8:])
	out := make([]byte, 26)
	for i := 25; i >= 0; i-- {
		out[i] = alphabet[lo&31]
		lo = lo>>5 | hi<<59
		hi >>= 5
	}
	return string(out)
}
