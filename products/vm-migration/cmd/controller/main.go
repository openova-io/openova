// Command vm-migration-controller runs the reconcilers of the migration kinds.
//
// The controller holds no source login and no cloud credential. A helper Job
// that mounts the source login from OpenBao signs in for it and leaves its
// verdict in its termination message.
//
// Configuration, from the environment the chart's Deployment sets:
//
//	POD_NAMESPACE    the controller's namespace; it reconciles only there
//	WRITER_REGION    the region code of the cluster it runs in
//	REGISTRY_HOST    the Sovereign's own registry
//	WORKER_IMAGE     the vmcopy image, by digest
//	WORKER_POOL      the node pool worker pods select
//	LANDING_JSON     the chart's landing values as JSON
//	OPENBAO_ADDRESS  the OpenBao service (default the in-cluster service)
//
// It serves the internal endpoint on :8080 (a bearer token of audience
// vm-migration, checked by a TokenReview), metrics on :8081 and health on
// :8082. One replica writes at a time, through the Lease
// vm-migration-controller.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
	"github.com/openova-io/openova/products/vm-migration/internal/controller/maps"
	"github.com/openova-io/openova/products/vm-migration/internal/controller/provider"
)

// LeaseName is the Lease through which one replica is elected to write.
const LeaseName = "vm-migration-controller"

const (
	internalAddress = ":8080"
	metricsAddress  = ":8081"
	probeAddress    = ":8082"
	// libraryTimeout bounds one disk-library check against the registry.
	libraryTimeout = 30 * time.Second
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	ctrl.SetLogger(logr.FromSlogHandler(log.Handler()))
	if err := run(ctrl.SetupSignalHandler(), os.Getenv, log); err != nil {
		log.Error("vm-migration-controller stopped", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, getenv func(string) string, log *slog.Logger) error {
	cfg, err := loadConfig(getenv)
	if err != nil {
		return err
	}
	scheme, err := newScheme()
	if err != nil {
		return err
	}
	restConfig, err := ctrl.GetConfig()
	if err != nil {
		return fmt.Errorf("kubernetes client configuration: %w", err)
	}
	mgr, err := ctrl.NewManager(restConfig, managerOptions(scheme, cfg.Namespace))
	if err != nil {
		return fmt.Errorf("manager: %w", err)
	}
	if err := setupManager(mgr, cfg, log); err != nil {
		return err
	}
	log.Info("vm-migration-controller starting", "namespace", cfg.Namespace, "writerRegion", cfg.WriterRegion)
	return mgr.Start(ctx)
}

// setupManager adds the reconcilers, the health and readiness checks and the
// internal server that checks callers with the TokenReview audience Audience.
func setupManager(mgr ctrl.Manager, cfg config, log *slog.Logger) error {
	if err := registerReconcilers(mgr, cfg); err != nil {
		return err
	}
	if err := mgr.AddHealthzCheck("ping", healthz.Ping); err != nil {
		return err
	}
	if err := mgr.AddReadyzCheck("ping", healthz.Ping); err != nil {
		return err
	}
	reviewer := tokenReviewer{Client: mgr.GetClient(), Audience: Audience}
	return mgr.Add(internalServer{addr: internalAddress, handler: internalHandler(reviewer, log)})
}

// newScheme knows the built-in kinds and the migration kinds.
func newScheme() (*runtime.Scheme, error) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return nil, err
	}
	if err := migrationv1alpha1.AddToScheme(scheme); err != nil {
		return nil, err
	}
	return scheme, nil
}

// managerOptions elects one writer through the Lease LeaseName in the
// controller's namespace and watches namespaced objects only there.
func managerOptions(scheme *runtime.Scheme, namespace string) ctrl.Options {
	return ctrl.Options{
		Scheme:                        scheme,
		Metrics:                       metricsserver.Options{BindAddress: metricsAddress},
		HealthProbeBindAddress:        probeAddress,
		LeaderElection:                true,
		LeaderElectionID:              LeaseName,
		LeaderElectionNamespace:       namespace,
		LeaderElectionReleaseOnCancel: true,
		Cache:                         cache.Options{DefaultNamespaces: map[string]cache.Config{namespace: {}}},
	}
}

// registerReconcilers is the one place a reconciler joins the manager.
func registerReconcilers(mgr ctrl.Manager, cfg config) error {
	if err := providerReconciler(mgr.GetClient(), cfg).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("source provider reconciler: %w", err)
	}
	networkMaps, storageMaps := mapReconcilers(mgr, cfg)
	if err := networkMaps.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("network map reconciler: %w", err)
	}
	if err := storageMaps.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("storage map reconciler: %w", err)
	}
	return nil
}

// mapReconcilers check NetworkMaps and StorageMaps. They read the pods of
// their helper Jobs through the API reader, so the pod of a Job seen finished
// is read as the API server has it, never from a cache that lags the Job.
func mapReconcilers(mgr ctrl.Manager, cfg config) (*maps.NetworkMapReconciler, *maps.StorageMapReconciler) {
	mc := maps.Config{Namespace: cfg.Namespace, WorkerImage: cfg.WorkerImage, WorkerPool: cfg.WorkerPool}
	return &maps.NetworkMapReconciler{Client: mgr.GetClient(), Pods: mgr.GetAPIReader(), Config: mc},
		&maps.StorageMapReconciler{Client: mgr.GetClient(), Pods: mgr.GetAPIReader(), Config: mc}
}

func providerReconciler(c client.Client, cfg config) *provider.Reconciler {
	return &provider.Reconciler{
		Client: c,
		Config: provider.Config{
			Namespace:      cfg.Namespace,
			RegistryHost:   cfg.RegistryHost,
			WorkerImage:    cfg.WorkerImage,
			WorkerPool:     cfg.WorkerPool,
			OpenBaoAddress: cfg.OpenBaoAddress,
		},
		Library: provider.Registry{HTTP: &http.Client{Timeout: libraryTimeout}},
	}
}
