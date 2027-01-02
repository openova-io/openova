// application-controller — slice C4 of EPIC-0 #1095.
//
// Watches `Application.apps.openova.io/v1` CRs and reconciles each
// Application to:
//
//  1. Resolve parents (Environment + Organization).
//  2. Fetch the Blueprint at spec.blueprintRef.
//  3. Validate spec.parameters against Blueprint.spec.configSchema
//     using the canonical JSON Schema validator
//     (github.com/santhosh-tekuri/jsonschema/v5).
//  4. Resolve placement → per-region work plan.
//  5. Render + commit per-region kustomization.yaml + helmrelease.yaml
//     to the per-Org Gitea repo at <org>/<app> on the env-type-mapped
//     branch (develop|staging|main per NAMING §11.2).
//  6. Update Application.status with phase / primaryRegion /
//     regions[] / giteaRepo / installedBlueprint / conditions.
//
// Configuration is environment-only — per Inviolable Principle #4
// (never hardcode), nothing is built into the binary that an operator
// can't override per-Sovereign:
//
//	GITEA_API_URL          API base URL (default
//	                       http://gitea-http.gitea.svc.cluster.local:3000)
//	GITEA_TOKEN            personal-access token with repo + write:repository
//	GITEA_PUBLIC_URL       externally-visible Gitea base URL stamped on
//	                       Application.status.giteaRepo
//	COMMIT_AUTHOR_NAME     default: application-controller
//	COMMIT_AUTHOR_EMAIL    default: application-controller@openova.io
//	SOURCE_NAMESPACE       Flux source CR namespace inside vCluster
//	                       (default: flux-system)
//	HELMRELEASE_INTERVAL   per-HelmRelease reconcile interval seconds
//	                       (default: 600)
//	HELMRELEASE_TIMEOUT_SECONDS
//	                       HelmRelease spec.timeout — the deadline for ONE
//	                       Helm install/upgrade (default: 900). #3988: left
//	                       unset, helm-controller applies 5m and a per-Org
//	                       Application that needs longer fails with
//	                       `context deadline exceeded`.
//	HELMRELEASE_INSTALL_RETRIES
//	HELMRELEASE_UPGRADE_RETRIES
//	                       spec.{install,upgrade}.remediation.retries
//	                       (default: 3; negative = retry forever). #3988: 0
//	                       means the FIRST failure sets Stalled=True /
//	                       RetriesExceeded and the release never self-heals.
//	CATALOG_SOURCE_REF     Flux source ref name when Blueprint omits one
//	                       (default: openova-catalog)
//	CATALYST_VCLUSTER_IMAGE_REGISTRY
//	                       the origin's image registry host. After the cutover a
//	                       release value that names it is written with the
//	                       Sovereign's own host, which the controller reads from
//	                       flux-system/sovereign-variables (no default:
//	                       the hosts that document names are replaced with or
//	                       without it)
//	METRICS_ADDR           default :8080
//	HEALTH_ADDR            default :8081
//	LEADER_ELECT           true|false (default true)
//	LEADER_ELECT_NS        default: in-cluster pod namespace; falls
//	                       back to "openova-system"
//	LOG_LEVEL              debug|info|warn|error (default info)
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"syscall"

	"github.com/go-logr/logr"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/openova-io/openova/core/controllers/application/internal/controller"
	"github.com/openova-io/openova/core/controllers/pkg/gitea"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/regions"
	"github.com/openova-io/openova/core/controllers/pkg/storetls"
)

func main() {
	var (
		metricsAddr          string
		probeAddr            string
		enableLeaderElection bool
		leaderElectNS        string
	)
	flag.StringVar(&metricsAddr, "metrics-bind-address", env("METRICS_ADDR", ":8080"), "Address the metric endpoint binds to.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", env("HEALTH_ADDR", ":8081"), "Address the probe endpoint binds to.")
	// Chart contract: products/catalyst/chart/templates/controllers/application-controller-deployment.yaml
	// passes --leader-elect={{ .Values.controllers.application.leaderElection.enabled }}
	// and LEADER_ELECT_NS (the Pod's namespace). With leader election on,
	// any number of replicas run and exactly one — the holder of the Lease
	// controller.LeaseName in that namespace — reconciles; the chart's Role
	// grants get, create and update on leases there.
	flag.BoolVar(&enableLeaderElection, "leader-elect", envBool("LEADER_ELECT", true), "Enable leader election: one replica, the holder of the Lease, reconciles.")
	flag.StringVar(&leaderElectNS, "leader-elect-namespace", env("LEADER_ELECT_NS", podNamespace()), "Namespace of the leader-election Lease.")
	flag.Parse()

	level := parseLogLevel(env("LOG_LEVEL", "info"))
	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	slog.SetDefault(logger)

	// Log startup args verbatim so operators (and the qa-loop matrix
	// at TC-181) can confirm the flag set the binary actually parsed
	// matches the chart's args block. Per
	// docs/INVIOLABLE-PRINCIPLES.md #2 visible state beats inferred
	// state — the alternative ("read /proc/<pid>/cmdline") is racy on
	// pod restart.
	logger.Info("application-controller startup args parsed",
		"leader-elect", enableLeaderElection,
		"leader-elect-namespace", leaderElectNS,
		"metrics-bind-address", metricsAddr,
		"health-probe-bind-address", probeAddr)

	// The library's own logs (leader election, "Reconciler error", a
	// recovered panic with its stack) go to the same JSON log.
	ctrl.SetLogger(logr.FromSlogHandler(logger.Handler()))

	cfg := loadConfigFromEnv()
	if err := checkListenerStage(cfg.OpenBaoListenerStage); err != nil {
		logger.Error("the store's listener stage", "err", err)
		os.Exit(1)
	}
	logger.Info("starting application-controller",
		"giteaPublicURL", cfg.GiteaPublicURL,
		"sourceNamespace", cfg.SourceNamespace,
		"helmReleaseIntervalSeconds", cfg.HelmReleaseIntervalSeconds)

	restCfg, err := buildRestConfig()
	if err != nil {
		logger.Error("rest config", "err", err)
		os.Exit(1)
	}

	dyn, err := dynamic.NewForConfig(restCfg)
	if err != nil {
		logger.Error("dynamic client", "err", err)
		os.Exit(1)
	}

	// Decision record 0027 R2: every repository is created on each follower region too.
	giteaClient := gitea.MustNewWithFollowers(env("GITEA_API_URL", "http://gitea-http.gitea.svc.cluster.local:3000"), os.Getenv("GITEA_TOKEN"), os.Getenv)

	r := controller.New(dyn, giteaClient, giteaClassifier{}, cfg, logger)
	// Every Git write of the reconciler goes through the commit library, with
	// the same token (the shared robot).
	r.Git, err = gitwrite.New(gitwrite.Config{
		BaseURL:     env("GITEA_API_URL", "http://gitea-http.gitea.svc.cluster.local:3000"),
		Tokens:      gitwrite.SharedTokenSource(os.Getenv("GITEA_TOKEN")),
		RobotDomain: "robots." + cfg.SovereignFQDN,
	})
	if err != nil {
		logger.Error("commit library", "err", err)
		os.Exit(1)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	// The manager serves /healthz, /readyz and /metrics, elects the one
	// writer and runs the work queue (controller.Runner, reconcile_serial.go).
	mgr, err := ctrl.NewManager(restCfg, managerOptions(metricsAddr, probeAddr, enableLeaderElection, leaderElectNS))
	if err != nil {
		logger.Error("manager", "err", err)
		os.Exit(1)
	}
	if err := (&controller.Runner{R: r}).SetupWithManager(mgr); err != nil {
		logger.Error("controller setup", "err", err)
		os.Exit(1)
	}
	if err := mgr.AddHealthzCheck("ping", healthz.Ping); err != nil {
		logger.Error("health check", "err", err)
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("informers", controller.ReadyCheck(mgr.Elected(), mgr.GetCache().WaitForCacheSync)); err != nil {
		logger.Error("readiness check", "err", err)
		os.Exit(1)
	}

	// #3969 — the placement ValidatingWebhook. Disabled unless
	// PLACEMENT_WEBHOOK_ADDR is set, so this is byte-additive for existing
	// deployments. When enabled it rejects an invalid desired-state placement
	// (multi-primary on a primary+standby Blueprint, etc.) synchronously at
	// admission rather than silently at reconcile. Every replica serves it.
	maybeRunPlacementWebhook(ctx, dyn, logger)

	if err := mgr.Start(ctx); err != nil {
		logger.Error("controller exited", "err", err)
		os.Exit(1)
	}
}

// managerOptions is the manager of the application-controller: the Lease
// controller.LeaseName in leaderElectNS when leader election is on (released
// when the process stops, so a rolling update hands over at once), the
// library's default resync period, and the two listen addresses.
func managerOptions(metricsAddr, probeAddr string, leaderElect bool, leaderElectNS string) ctrl.Options {
	return ctrl.Options{
		Metrics:                       metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress:        probeAddr,
		LeaderElection:                leaderElect,
		LeaderElectionID:              controller.LeaseName,
		LeaderElectionNamespace:       leaderElectNS,
		LeaderElectionReleaseOnCancel: true,
	}
}

// checkListenerStage refuses a start without a known store listener stage
// (SEC-330). Every release this controller renders is written the stage; with
// none, each release's store clients would fall to their chart's own default
// without anyone having chosen it, so the start fails and names the value.
func checkListenerStage(stage string) error {
	if stage == "" {
		return errors.New("OPENBAO_LISTENER_STAGE is not set: the store's listener stage written into every Application release")
	}
	_, err := storetls.ServedPorts(stage)
	return err
}

func loadConfigFromEnv() controller.Config {
	return controller.Config{
		// The API records beside this controller, in the release's namespace.
		PlatformNamespace:          env("LEADER_ELECT_NS", podNamespace()),
		GiteaPublicURL:             os.Getenv("GITEA_PUBLIC_URL"),
		CommitAuthorName:           env("COMMIT_AUTHOR_NAME", "application-controller"),
		CommitAuthorEmail:          env("COMMIT_AUTHOR_EMAIL", "application-controller@openova.io"),
		SourceNamespace:            env("SOURCE_NAMESPACE", "flux-system"),
		HelmReleaseIntervalSeconds: envInt("HELMRELEASE_INTERVAL", 600),
		// #3988 (UAT row 222) — spec.timeout + install/upgrade remediation
		// on every rendered HelmRelease. Unset, helm-controller applies a
		// 5m timeout and retries=0, so the first `context deadline exceeded`
		// stalls the release permanently and the Application never converges.
		HelmReleaseTimeoutSeconds: envInt("HELMRELEASE_TIMEOUT_SECONDS", 900),
		HelmReleaseInstallRetries: envInt("HELMRELEASE_INSTALL_RETRIES", 3),
		HelmReleaseUpgradeRetries: envInt("HELMRELEASE_UPGRADE_RETRIES", 3),
		CatalogSourceRef:          env("CATALOG_SOURCE_REF", "openova-catalog"),
		OriginImageRegistry:       env("CATALYST_VCLUSTER_IMAGE_REGISTRY", ""),
		// SEC-330: the store's listener stage, handed to every release.
		OpenBaoListenerStage: env("OPENBAO_LISTENER_STAGE", ""),
		// qa-loop iter-8 Fix #42 bug 3: host-side Flux bootstrap so the
		// per-Application manifests we commit to Gitea actually get
		// pulled by Flux on the host cluster. Without these the
		// Application reaches Provisioning + Ready=True but no Pod
		// is ever scheduled.
		HostFluxNamespace:       env("HOST_FLUX_NAMESPACE", "flux-system"),
		GiteaInClusterURL:       env("GITEA_IN_CLUSTER_URL", "http://gitea-http.gitea.svc.cluster.local:3000"),
		HostFluxIntervalSeconds: envInt("HOST_FLUX_INTERVAL_SECONDS", 60),
		FluxGiteaSecretRef:      env("FLUX_GITEA_SECRET_REF", ""),
		// G93.2 (Refs #2667) — Sovereign-wide BCP topology. Stamped
		// from cloud-init by the G93.1 (Refs #2666) chain:
		// var.bcp_topology → SOVEREIGN_BCP_TOPOLOGY (Kustomization
		// postBuild.substitute) → bp-catalyst-platform chart slot 13 →
		// catalyst-api Pod env. The application-controller reads this
		// once at startup; the value is Sovereign-wide invariant for
		// the life of the prov (changing it requires a wipe + fresh
		// prov per ADR-0001 §A4). Empty = unset, treated as
		// single-region by placement.EffectiveDefault.
		SovereignBcpTopology: env("SOVEREIGN_BCP_TOPOLOGY", ""),
		// ADR-0015 D3 — the ONE region registry (sovereign-fqdn/regionsJson)
		// and the id of the region this controller runs in. A malformed
		// list is fatal at startup: no placement can be translated
		// without it, and guessing a region is what D3 forbids.
		Regions:                 mustRegions(),
		LocalRegionID:           env(regions.EnvRegionID, ""),
		PeerObserverURLTemplate: env("PEER_OBSERVER_URL_TEMPLATE", ""),
		// ADR-0015 D8 — platform Applications (bootstrap-kit slot installs)
		// are delivered from the Sovereign region repo, the same repo the
		// organization-controller commits every region's Org Flux objects to.
		SovereignFQDN:            env("SOVEREIGN_FQDN", ""),
		SovereignRegionRepoOwner: env("SOVEREIGN_REGION_REPO_OWNER", "openova"),
		SovereignRegionRepo:      env("SOVEREIGN_REGION_REPO", "sovereign-regions"),
		// ADR-0015 D1 — the per-Org repo every region's Flux reads.
		TenantRepoName: env("TENANT_REPO_NAME", "catalyst-tenant"),
	}
}

// mustRegions reads the Sovereign region registry from the environment.
func mustRegions() regions.Registry {
	reg, err := regions.FromEnv()
	if err != nil {
		slog.Error("region registry", "err", err)
		os.Exit(1)
	}
	return reg
}

// giteaClassifier adapts the gitea package's typed errors to the
// Reconciler's GiteaErrorClassifier interface. Keeps the controller
// package transport-agnostic for testability.
type giteaClassifier struct{}

func (giteaClassifier) IsNotFound(err error) bool    { return gitea.IsNotFound(err) }
func (giteaClassifier) IsOrgNotFound(err error) bool { return errors.Is(err, gitea.ErrOrgNotFound) }

func buildRestConfig() (*rest.Config, error) {
	if cfg, err := rest.InClusterConfig(); err == nil {
		return cfg, nil
	}
	// Fallback for `go run` against a local k3s — picks up KUBECONFIG
	// or ~/.kube/config.
	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
	configOverrides := &clientcmd.ConfigOverrides{}
	kubeconfig := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, configOverrides)
	return kubeconfig.ClientConfig()
}

func parseLogLevel(s string) slog.Level {
	switch s {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func env(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return fallback
}

func envInt(key string, fallback int) int {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return fallback
}

// envBool reads a bool env var; the empty value or invalid input
// returns the fallback. Mirrors useraccess-controller for consistency.
func envBool(key string, fallback bool) bool {
	v, ok := os.LookupEnv(key)
	if !ok {
		return fallback
	}
	switch v {
	case "true", "1", "yes":
		return true
	case "false", "0", "no":
		return false
	default:
		return fallback
	}
}

// podNamespace reads /var/run/secrets/kubernetes.io/serviceaccount/namespace
// (the in-cluster ServiceAccount projection). When run out of cluster
// (`go run ./cmd`) it falls back to "openova-system" — the canonical
// home for Catalyst control-plane components per
// docs/EPICS-1-6-unified-design.md §1.2.
func podNamespace() string {
	const path = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"
	b, err := os.ReadFile(path)
	if err != nil {
		return "openova-system"
	}
	return string(b)
}
