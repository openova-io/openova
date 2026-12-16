package maps

import (
	"context"
	"fmt"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
	"github.com/openova-io/openova/products/vm-migration/internal/jobs"
)

// NetworkMapReconciler reconciles NetworkMap objects.
type NetworkMapReconciler struct {
	Client client.Client
	// Pods reads the pods of describe-refs Jobs: the manager's API reader.
	// SetupWithManager refuses a reconciler without it.
	Pods   client.Reader
	Config Config
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// SetupWithManager indexes NetworkMaps by provider and registers the
// reconciler: it runs on a change of a map's spec, of a Job a map owns and of
// a provider a map names.
func (r *NetworkMapReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := needPods("NetworkMap", r.Pods); err != nil {
		return err
	}
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &migrationv1alpha1.NetworkMap{}, ProviderField, mapProvider); err != nil {
		return fmt.Errorf("index %s: %w", ProviderField, err)
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("networkmap").
		For(&migrationv1alpha1.NetworkMap{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Owns(&batchv1.Job{}).
		Watches(&migrationv1alpha1.SourceProvider{}, handler.EnqueueRequestsFromMapFunc(r.forProvider)).
		Complete(r)
}

// forProvider are the NetworkMaps that name a provider.
func (r *NetworkMapReconciler) forProvider(ctx context.Context, o client.Object) []reconcile.Request {
	return requests(ctx, r.Client, &migrationv1alpha1.NetworkMapList{}, r.Config.Namespace, ProviderField, o)
}

// Reconcile implements reconcile.Reconciler.
func (r *NetworkMapReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if req.Namespace != r.Config.Namespace {
		return ctrl.Result{}, nil
	}
	nm := &migrationv1alpha1.NetworkMap{}
	if err := r.Client.Get(ctx, req.NamespacedName, nm); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !nm.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	before := nm.Status.DeepCopy()
	if err := r.resolve(ctx, nm); err != nil {
		return ctrl.Result{}, err
	}
	nm.Status.ObservedGeneration = nm.Generation
	if !equality.Semantic.DeepEqual(before, &nm.Status) {
		if err := r.Client.Status().Update(ctx, nm); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{}, nil
}

// resolve writes the Ready condition and status.resolved of nm.
func (r *NetworkMapReconciler) resolve(ctx context.Context, nm *migrationv1alpha1.NetworkMap) error {
	s := newShared(r.Client, r.Pods, r.Config, r.Now)
	verdict := func(status metav1.ConditionStatus, reason, message string, resolved []migrationv1alpha1.ResolvedNetwork) {
		s.set(&nm.Status.Conditions, nm.Generation, status, reason, message)
		nm.Status.Resolved = resolved
	}
	sp, why, err := s.provider(ctx, nm.Namespace, nm.Spec.Provider)
	if err != nil {
		return err
	}
	if sp == nil {
		verdict(metav1.ConditionFalse, migrationv1alpha1.ReasonProviderNotReady, why, nil)
		return nil
	}
	if sp.Spec.Type != migrationv1alpha1.SourceProviderTypeVSphere {
		verdict(metav1.ConditionFalse, migrationv1alpha1.ReasonSourceNetworkNotFound,
			fmt.Sprintf("provider %s is of type %s: it has no vSphere networks to look up", sp.Name, sp.Spec.Type), nil)
		return nil
	}
	key := refsKey("networkmap", nm, sp)
	name := jobs.JobName(key, refsStep)
	if settled(nm.Status.Conditions, name) {
		return nil
	}
	ids := make([]string, 0, len(nm.Spec.Map))
	for _, e := range nm.Spec.Map {
		ids = append(ids, e.Source.ID)
	}
	data, reason, message, err := s.describeRefs(ctx, nm, sp, key, refsArgs(sp, "--network", ids))
	if err != nil {
		return err
	}
	if data == nil {
		verdict(metav1.ConditionUnknown, reason, message, nil)
		return nil
	}
	var missing, extensions []string
	for _, id := range ids {
		vlan, ok := data.Networks[id]
		if !ok || vlan < unknownVLAN || vlan > maxVLAN {
			verdict(metav1.ConditionUnknown, ReasonSourceUnreadable,
				fmt.Sprintf("the describe-refs Job %s gave no VLAN for network %s", name, id), nil)
			return nil
		}
		if vlan == unknownVLAN {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		verdict(metav1.ConditionFalse, migrationv1alpha1.ReasonSourceNetworkNotFound,
			answered(name)+"networks not found in vSphere: "+strings.Join(missing, ", "), nil)
		return nil
	}
	resolved := make([]migrationv1alpha1.ResolvedNetwork, 0, len(nm.Spec.Map))
	for _, e := range nm.Spec.Map {
		entry := migrationv1alpha1.ResolvedNetwork{SourceID: e.Source.ID}
		if vlan := data.Networks[e.Source.ID]; vlan != 0 {
			entry.VLAN = &vlan
		}
		if e.Destination.Type == migrationv1alpha1.NetworkDestinationSubnet {
			entry.SubnetID, entry.CIDR = e.Destination.SubnetID, e.Destination.CIDR
		} else {
			extensions = append(extensions, e.Source.ID+" to "+e.Destination.ExtensionRef)
		}
		resolved = append(resolved, entry)
	}
	if len(extensions) > 0 {
		verdict(metav1.ConditionFalse, migrationv1alpha1.ReasonExtensionNotReady,
			answered(name)+"every source network exists; a NetworkExtension destination is not resolved yet: "+strings.Join(extensions, ", "), resolved)
		return nil
	}
	verdict(metav1.ConditionTrue, ReasonReady, answered(name)+"every source network exists", resolved)
	return nil
}
