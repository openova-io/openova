package maps

import (
	"context"
	"fmt"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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

// StorageMapReconciler reconciles StorageMap objects.
type StorageMapReconciler struct {
	Client client.Client
	// Pods reads the pods of describe-refs Jobs: the manager's API reader.
	// SetupWithManager refuses a reconciler without it.
	Pods   client.Reader
	Config Config
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// SetupWithManager indexes StorageMaps by provider and by StorageClass and
// registers the reconciler: it runs on a change of a map's spec, of a Job a
// map owns, of a provider a map names and of a StorageClass a map names.
func (r *StorageMapReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := needPods("StorageMap", r.Pods); err != nil {
		return err
	}
	indexer := mgr.GetFieldIndexer()
	if err := indexer.IndexField(context.Background(), &migrationv1alpha1.StorageMap{}, ProviderField, mapProvider); err != nil {
		return fmt.Errorf("index %s: %w", ProviderField, err)
	}
	if err := indexer.IndexField(context.Background(), &migrationv1alpha1.StorageMap{}, StorageClassField, storageClasses); err != nil {
		return fmt.Errorf("index %s: %w", StorageClassField, err)
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("storagemap").
		For(&migrationv1alpha1.StorageMap{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Owns(&batchv1.Job{}).
		Watches(&migrationv1alpha1.SourceProvider{}, handler.EnqueueRequestsFromMapFunc(r.forProvider)).
		Watches(&storagev1.StorageClass{}, handler.EnqueueRequestsFromMapFunc(r.forStorageClass)).
		Complete(r)
}

// forProvider are the StorageMaps that name a provider.
func (r *StorageMapReconciler) forProvider(ctx context.Context, o client.Object) []reconcile.Request {
	return requests(ctx, r.Client, &migrationv1alpha1.StorageMapList{}, r.Config.Namespace, ProviderField, o)
}

// forStorageClass are the StorageMaps that name a StorageClass.
func (r *StorageMapReconciler) forStorageClass(ctx context.Context, o client.Object) []reconcile.Request {
	return requests(ctx, r.Client, &migrationv1alpha1.StorageMapList{}, r.Config.Namespace, StorageClassField, o)
}

// Reconcile implements reconcile.Reconciler.
func (r *StorageMapReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if req.Namespace != r.Config.Namespace {
		return ctrl.Result{}, nil
	}
	sm := &migrationv1alpha1.StorageMap{}
	if err := r.Client.Get(ctx, req.NamespacedName, sm); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !sm.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	before := sm.Status.DeepCopy()
	if err := r.check(ctx, sm); err != nil {
		return ctrl.Result{}, err
	}
	sm.Status.ObservedGeneration = sm.Generation
	if !equality.Semantic.DeepEqual(before, &sm.Status) {
		if err := r.Client.Status().Update(ctx, sm); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{}, nil
}

// check writes the Ready condition of sm.
func (r *StorageMapReconciler) check(ctx context.Context, sm *migrationv1alpha1.StorageMap) error {
	s := newShared(r.Client, r.Pods, r.Config, r.Now)
	verdict := func(status metav1.ConditionStatus, reason, message string) {
		s.set(&sm.Status.Conditions, sm.Generation, status, reason, message)
	}
	sp, why, err := s.provider(ctx, sm.Namespace, sm.Spec.Provider)
	if err != nil {
		return err
	}
	if sp == nil {
		verdict(metav1.ConditionFalse, migrationv1alpha1.ReasonProviderNotReady, why)
		return nil
	}
	if sp.Spec.Type != migrationv1alpha1.SourceProviderTypeVSphere {
		verdict(metav1.ConditionFalse, migrationv1alpha1.ReasonDatastoreNotFound,
			fmt.Sprintf("provider %s is of type %s: it has no vSphere datastores to look up", sp.Name, sp.Spec.Type))
		return nil
	}
	// The StorageClasses are read before a settled answer is kept: a class
	// deleted after the source answered turns the map not Ready.
	var missing []string
	for _, class := range storageClasses(sm) {
		if err := r.Client.Get(ctx, client.ObjectKey{Name: class}, &storagev1.StorageClass{}); err != nil {
			if !apierrors.IsNotFound(err) {
				return err
			}
			missing = append(missing, class)
		}
	}
	if len(missing) > 0 {
		verdict(metav1.ConditionFalse, migrationv1alpha1.ReasonStorageClassNotFound,
			"storage classes not found in the cluster: "+strings.Join(missing, ", "))
		return nil
	}
	key := refsKey("storagemap", sm, sp)
	name := jobs.JobName(key, refsStep)
	if settled(sm.Status.Conditions, name) {
		return nil
	}
	ids := make([]string, 0, len(sm.Spec.Map))
	for _, e := range sm.Spec.Map {
		ids = append(ids, e.Source.ID)
	}
	data, reason, message, err := s.describeRefs(ctx, sm, sp, key, refsArgs(sp, "--datastore", ids))
	if err != nil {
		return err
	}
	if data == nil {
		verdict(metav1.ConditionUnknown, reason, message)
		return nil
	}
	var absent []string
	for _, id := range ids {
		exists, ok := data.Datastores[id]
		if !ok {
			verdict(metav1.ConditionUnknown, ReasonSourceUnreadable,
				fmt.Sprintf("the describe-refs Job %s gave no answer for datastore %s", name, id))
			return nil
		}
		if !exists {
			absent = append(absent, id)
		}
	}
	if len(absent) > 0 {
		verdict(metav1.ConditionFalse, migrationv1alpha1.ReasonDatastoreNotFound,
			answered(name)+"datastores not found in vSphere: "+strings.Join(absent, ", "))
		return nil
	}
	verdict(metav1.ConditionTrue, ReasonReady, answered(name)+"every source datastore exists")
	return nil
}
