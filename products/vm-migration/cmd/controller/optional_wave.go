package main

// MigrationWave is an optional kind of the controller. An install through the
// Application path does not apply a new definition on upgrade, so an upgraded
// controller can run where the API server does not serve MigrationWave; a
// watch of a kind that is not served fails the cache sync and stops the
// manager, and with it every other controller.
//
// The controller does what catalyst-api does for the optional kinds of its kind
// table (k8scache Kind.Optional): it asks discovery once at start and, when the
// kind is not served, starts without the wave controller and without the wave
// watch of the Migration controller and says so in its log. It watches the one
// definition of the kind and takes both up when that definition is
// established. There is no timer and no retry probe: the watch of the
// definition is the only trigger.

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/discovery"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
	"github.com/openova-io/openova/products/vm-migration/internal/controller/migration"
	"github.com/openova-io/openova/products/vm-migration/internal/controller/wave"
)

const (
	// waveResource is the resource of MigrationWave and waveDefinition the
	// name of its CustomResourceDefinition.
	waveResource   = "migrationwaves"
	waveDefinition = waveResource + "." + "migration.openova.io"
	// discoveryTimeout bounds the one discovery request at start.
	discoveryTimeout = 5 * time.Second
)

// wavesServed reports whether the API server serves MigrationWave. A group
// version the server does not know is an answer (not served), not an error.
func wavesServed(disc discovery.DiscoveryInterface) (bool, error) {
	gv := migrationv1alpha1.GroupVersion.String()
	list, err := disc.ServerResourcesForGroupVersion(gv)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("discovery of %s: %w", gv, err)
	}
	for _, r := range list.APIResources {
		if r.Name == waveResource {
			return true, nil
		}
	}
	return false, nil
}

// waveTakeUp adds what watches waves once the kind is served: the wave watch of
// the Migration controller, when that controller runs, and the wave
// controller. Each is added once, and one that failed is tried again at the
// next event of the definition.
type waveTakeUp struct {
	mgr   ctrl.Manager
	waves *wave.Reconciler
	// migrations is nil when the Migration controller does not run.
	migrations *migration.MigrationReconciler
	log        *slog.Logger

	mu         sync.Mutex
	watched    bool
	controller bool
}

func (t *waveTakeUp) takeUp() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.watched && t.controller {
		return nil
	}
	if t.migrations != nil && !t.watched {
		if err := t.migrations.WatchWaves(t.mgr.GetCache()); err != nil {
			return fmt.Errorf("the wave watch of the migration controller: %w", err)
		}
	}
	t.watched = true
	if !t.controller {
		if err := t.waves.SetupWithManager(t.mgr); err != nil {
			return fmt.Errorf("migration wave reconciler: %w", err)
		}
		t.controller = true
	}
	t.log.Info("the API server serves MigrationWave now: the controller watches waves", "definition", waveDefinition)
	return nil
}

// waveDefinitionReconciler watches the definition of MigrationWave and takes
// the waves up once it is established and serves the version the controller
// reads.
type waveDefinitionReconciler struct {
	client client.Client
	takeUp func() error
}

func (r *waveDefinitionReconciler) SetupWithManager(mgr ctrl.Manager) error {
	named := predicate.NewPredicateFuncs(func(o client.Object) bool { return o.GetName() == waveDefinition })
	return ctrl.NewControllerManagedBy(mgr).Named("migrationwave-definition").
		For(&apiextensionsv1.CustomResourceDefinition{}, builder.WithPredicates(named)).
		Complete(r)
}

func (r *waveDefinitionReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if req.Name != waveDefinition {
		return ctrl.Result{}, nil
	}
	crd := &apiextensionsv1.CustomResourceDefinition{}
	if err := r.client.Get(ctx, req.NamespacedName, crd); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !servesWaves(crd) {
		return ctrl.Result{}, nil
	}
	return ctrl.Result{}, r.takeUp()
}

// servesWaves reports whether the definition is established and serves the
// version the controller reads.
func servesWaves(crd *apiextensionsv1.CustomResourceDefinition) bool {
	established := false
	for _, c := range crd.Status.Conditions {
		if c.Type == apiextensionsv1.Established && c.Status == apiextensionsv1.ConditionTrue {
			established = true
		}
	}
	if !established {
		return false
	}
	for _, v := range crd.Spec.Versions {
		if v.Name == migrationv1alpha1.GroupVersion.Version && v.Served {
			return true
		}
	}
	return false
}
