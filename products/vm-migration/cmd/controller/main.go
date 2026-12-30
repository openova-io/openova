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
//	LANDING_JSON     the chart's landing values as JSON; with landing off
//	                 the Migration reconciler lands no new machine and
//	                 still rolls back what landed, and landing enabled
//	                 without landing.image is refused at start
//	OPENBAO_ADDRESS  the OpenBao service (default the in-cluster service)
//	DATABASE_NAME_PATTERN  the regular expression of database machine names
//	                 (default validate.DefaultDatabasePattern)
//
// Run as `vm-migration-controller function-test`, it is the chart's function
// test instead (functiontest.go).
//
// It serves the internal endpoint, which lists the machines of a source
// provider, on :8080 (a bearer token of audience vm-migration, checked by a
// TokenReview), metrics on :8081 and health on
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
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
	"github.com/openova-io/openova/products/vm-migration/internal/controller/maps"
	"github.com/openova-io/openova/products/vm-migration/internal/controller/migration"
	"github.com/openova-io/openova/products/vm-migration/internal/controller/plan"
	"github.com/openova-io/openova/products/vm-migration/internal/controller/provider"
	"github.com/openova-io/openova/products/vm-migration/internal/controller/wave"
	"github.com/openova-io/openova/products/vm-migration/internal/validate"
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
	if len(os.Args) > 1 && os.Args[1] == "function-test" {
		os.Exit(runFunctionTest(ctrl.SetupSignalHandler(), os.Args[2:], os.Getenv, os.Stdout,
			functionTestDeps{client: clusterClient, now: time.Now, sleep: pause}))
	}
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
	probe := rest.CopyConfig(restConfig)
	probe.Timeout = discoveryTimeout
	disc, err := discovery.NewDiscoveryClientForConfig(probe)
	if err != nil {
		return fmt.Errorf("discovery client: %w", err)
	}
	if err := setupManager(mgr, cfg, disc, log); err != nil {
		return err
	}
	log.Info("vm-migration-controller starting", "namespace", cfg.Namespace, "writerRegion", cfg.WriterRegion)
	return mgr.Start(ctx)
}

// setupManager adds the reconcilers, the health and readiness checks and the
// internal server that checks callers with the TokenReview audience Audience.
// disc says which optional kinds the API server serves.
func setupManager(mgr ctrl.Manager, cfg config, disc discovery.DiscoveryInterface, log *slog.Logger) error {
	if err := registerReconcilers(mgr, cfg, disc, log); err != nil {
		return err
	}
	if err := mgr.AddHealthzCheck("ping", healthz.Ping); err != nil {
		return err
	}
	if err := mgr.AddReadyzCheck("ping", healthz.Ping); err != nil {
		return err
	}
	asker, err := planAsker(mgr, cfg)
	if err != nil {
		return err
	}
	reviewer := tokenReviewer{Client: mgr.GetClient(), Audience: Audience}
	return mgr.Add(internalServer{addr: internalAddress, handler: internalHandler(reviewer, machinesOf(mgr, asker, log), log)})
}

// machinesOf is the machines endpoint. It reads the provider through the API
// reader, so a provider just created is found without waiting for a cache.
func machinesOf(mgr ctrl.Manager, asker plan.Asker, log *slog.Logger) machinesHandler {
	return machinesHandler{Client: mgr.GetAPIReader(), Asker: asker, Log: log, Now: time.Now, Sleep: sleep}
}

// planAsker runs the Jobs that read a source for the plan reconciler and the
// machines endpoint. It reads their pods through the API reader and their logs
// through the Kubernetes API.
func planAsker(mgr ctrl.Manager, cfg config) (plan.Asker, error) {
	clientset, err := kubernetes.NewForConfig(mgr.GetConfig())
	if err != nil {
		return plan.Asker{}, fmt.Errorf("kubernetes clientset: %w", err)
	}
	return plan.Asker{
		Client: mgr.GetClient(),
		Pods:   mgr.GetAPIReader(),
		Logs:   plan.PodLogs{Clientset: clientset},
		Config: plan.Config{
			Namespace:    cfg.Namespace,
			WorkerImage:  cfg.WorkerImage,
			WorkerPool:   cfg.WorkerPool,
			WriterRegion: cfg.WriterRegion,
			RegistryHost: cfg.RegistryHost,
			Landing: validate.Landing{
				Enabled:           cfg.Landing.Enabled,
				Image:             cfg.Landing.Image,
				MaxDisksPerWorker: cfg.Landing.MaxDisksPerWorker,
				Firmware:          cfg.Landing.Firmware,
			},
			Database: cfg.Database,
		},
	}, nil
}

// planReconciler validates MigrationPlans with the Jobs of asker.
func planReconciler(asker plan.Asker) *plan.MigrationPlanReconciler {
	return &plan.MigrationPlanReconciler{Client: asker.Client, Pods: asker.Pods, Logs: asker.Logs, Config: asker.Config}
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
	if err := apiextensionsv1.AddToScheme(scheme); err != nil {
		return nil, err
	}
	return scheme, nil
}

// managerOptions elects one writer through the Lease LeaseName in the
// controller's namespace and watches namespaced objects only there. Of the
// definitions it caches only the one of MigrationWave, which it watches while
// the kind is not served.
func managerOptions(scheme *runtime.Scheme, namespace string) ctrl.Options {
	return ctrl.Options{
		Scheme:                        scheme,
		Metrics:                       metricsserver.Options{BindAddress: metricsAddress},
		HealthProbeBindAddress:        probeAddress,
		LeaderElection:                true,
		LeaderElectionID:              LeaseName,
		LeaderElectionNamespace:       namespace,
		LeaderElectionReleaseOnCancel: true,
		Cache: cache.Options{
			DefaultNamespaces: map[string]cache.Config{namespace: {}},
			ByObject: map[client.Object]cache.ByObject{
				&apiextensionsv1.CustomResourceDefinition{}: {Field: fields.OneTermEqualSelector("metadata.name", waveDefinition)},
			},
		},
	}
}

// registerReconcilers is the one place a reconciler joins the manager. disc
// says whether the API server serves MigrationWave; when it does not, or does
// not answer, the controller starts without waves, logs why, and takes them up
// when the definition of the kind is established (optional_wave.go).
func registerReconcilers(mgr ctrl.Manager, cfg config, disc discovery.DiscoveryInterface, log *slog.Logger) error {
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
	asker, err := planAsker(mgr, cfg)
	if err != nil {
		return err
	}
	if err := planReconciler(asker).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("migration plan reconciler: %w", err)
	}
	served, err := wavesServed(disc)
	switch {
	case err != nil:
		log.Warn("discovery did not say whether MigrationWave is served: the controller starts without waves and takes them up once the definition is seen established",
			"definition", waveDefinition, "error", err.Error())
	case !served:
		log.Warn("the API server does not serve MigrationWave: the controller starts without waves and takes them up once the definition is installed",
			"definition", waveDefinition)
	}
	waves := &wave.Reconciler{Client: mgr.GetClient(), Config: wave.Config{Namespace: cfg.Namespace}, Now: time.Now}
	later := &waveTakeUp{mgr: mgr, waves: waves, log: log}
	if served {
		if err := waves.SetupWithManager(mgr); err != nil {
			return fmt.Errorf("migration wave reconciler: %w", err)
		}
	} else {
		definition := &waveDefinitionReconciler{client: mgr.GetClient(), takeUp: later.takeUp}
		if err := definition.SetupWithManager(mgr); err != nil {
			return fmt.Errorf("migration wave definition reconciler: %w", err)
		}
	}
	// The Migration reconciler runs whatever the landing switch says: with
	// landing off it lands no new machine and still rolls back, cancels and
	// accepts what landed (landing on without its image never gets here:
	// loadConfig refuses it).
	migrations := migrationReconciler(mgr, cfg)
	migrations.WavesLater = !served
	if err := migrations.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("migration reconciler: %w", err)
	}
	later.migrations = migrations
	return nil
}

// migrationReconciler moves Migrations from Pending to AwaitingCutover. It
// reads Jobs, pods, claims, volumes and Workspaces through the API reader.
func migrationReconciler(mgr ctrl.Manager, cfg config) *migration.MigrationReconciler {
	return &migration.MigrationReconciler{
		Client:   mgr.GetClient(),
		Reader:   mgr.GetAPIReader(),
		Recorder: mgr.GetEventRecorderFor("vm-migration-controller"),
		Config:   migrationConfig(cfg),
	}
}

// migrationConfig maps the controller's configuration to the Migration
// reconciler's.
func migrationConfig(cfg config) migration.Config {
	return migration.Config{
		Namespace:           cfg.Namespace,
		WorkerImage:         cfg.WorkerImage,
		WorkerPool:          cfg.WorkerPool,
		DeadlineSeconds:     cfg.DeadlineSeconds,
		StaleAfterMinutes:   cfg.StaleAfterMinutes,
		ModuleSource:        cfg.Landing.ModuleSource,
		VarFiles:            cfg.Landing.VarFiles,
		VolumeMode:          corev1.PersistentVolumeMode(cfg.Landing.VolumeMode),
		MaxDisksPerWorker:   cfg.Landing.MaxDisksPerWorker,
		SecurityGroupIDs:    cfg.Landing.SecurityGroupIDs,
		RehearsalSubnetID:   cfg.Landing.RehearsalSubnetID,
		ApplyTimeoutSeconds: cfg.Landing.ApplyTimeoutSeconds,
		Image:               cfg.Landing.Image,
		MachineImages:       cfg.Landing.MachineImages,
		FixedAddress:        cfg.Landing.FixedAddress,
		LandingOff:          !cfg.Landing.Enabled,
	}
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
