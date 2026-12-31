// organization-controller — slice C1 of EPIC-0 #1095.
//
// Production entry point. Reads configuration from environment vars,
// constructs the controller-runtime manager, and starts the
// Organization reconciler with leader election. SIGTERM / SIGINT are
// honored via signals.SetupSignalHandler() so a Pod-eviction triggers
// a clean shutdown of the reconciler queue.
//
// Per Inviolable Principle #4 every knob is an env var — no
// hardcoded URLs/versions/regions in code.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/selection"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/openova-io/openova/core/controllers/organization/internal/controller"
	"github.com/openova-io/openova/core/controllers/organization/internal/gitops"
	"github.com/openova-io/openova/core/controllers/organization/internal/hooks"
	"github.com/openova-io/openova/core/controllers/organization/internal/iacbootstrap"
	"github.com/openova-io/openova/core/controllers/organization/internal/intentroot"
	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	"github.com/openova-io/openova/core/controllers/organization/internal/sourcehandover"
	pcapi "github.com/openova-io/openova/core/controllers/pkg/apis/partnerclient/v1alpha1"
	"github.com/openova-io/openova/core/controllers/pkg/fluxsource"
	"github.com/openova-io/openova/core/controllers/pkg/gitea"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/natsbus"
	"github.com/openova-io/openova/core/controllers/pkg/regions"
	"github.com/openova-io/openova/core/controllers/pkg/storetls"
)

var scheme = runtime.NewScheme()

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(orgapi.AddToScheme(scheme))
	utilruntime.Must(pcapi.AddToScheme(scheme))
}

// managerOptions are the manager's scheme and what it caches.
//
// The only ConfigMaps this program watches are the declarations of Git clients
// (SVC-638); every other one is read directly, never cached.
//
// Secrets are never cached: the program gets the few it needs by name, each
// under a Role of one namespace. A cached read would list and watch every
// Secret of the cluster, for which the program has no right, and would then
// wait for that list without an end.
func managerOptions() (ctrl.Options, error) {
	gitClientDeclared, err := labels.NewRequirement(controller.GitClientLabel, selection.Exists, nil)
	if err != nil {
		return ctrl.Options{}, err
	}
	return ctrl.Options{
		Scheme: scheme,
		Cache: cache.Options{ByObject: map[client.Object]cache.ByObject{
			&corev1.ConfigMap{}: {Label: labels.NewSelector().Add(*gitClientDeclared)},
		}},
		Client: client.Options{Cache: &client.CacheOptions{DisableFor: []client.Object{&corev1.Secret{}}}},
	}, nil
}

func main() {
	// CTL-208 — the chart's pre-upgrade hook runs this image with the
	// subcommand to hand the per-Organization objects over from the retired
	// org-tenants Flux source before Helm deletes it (sourcehandover).
	if len(os.Args) > 1 && os.Args[1] == sourcehandover.Command {
		os.Exit(sourcehandover.Main(os.Args[2:], ctrl.GetConfig, os.Stdout))
	}
	var (
		metricsAddr             string
		probeAddr               string
		enableLeaderElection    bool
		orgFenceAllowNamespaces string
		agentSpace              bool
		agentSpaceEnabled       bool
	)
	// AIP-204 — the per-Organization space on the agent platform is written by
	// a Deployment of its own running this binary with --agent-space, so the
	// Organization controller never mounts the agent platform's certificates
	// and an Organization is created whether the agent platform is installed,
	// healthy or neither.
	flag.BoolVar(&agentSpace, "agent-space", false,
		"Run only the agent-space reconciler (needs CATALYST_AGENT_SPACE_API_URL and the agent platform's mounted certificates).")
	// Whether that Deployment is installed (the chart's
	// controllers.organization.agentSpace.enabled). Off: no one else removes
	// the agent-space finalizer, so this controller drops it after its own
	// teardown when an Organization is deleted. On: the agent-space Deployment
	// owns it and this controller waits, with the wait in the status.
	flag.BoolVar(&agentSpaceEnabled, "agent-space-enabled", true,
		"The agent-space Deployment is installed and owns the agent-space finalizer; false makes this controller drop that finalizer on delete.")
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "The address the metric endpoint binds to.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", true,
		"Enable leader election for controller manager. Defaults to true so HA replicas don't double-write.")
	// NET-170 — the namespaces outside its own that a pod synced out of an
	// Organization's vCluster may reach; the org-fence egress deny exempts them.
	flag.StringVar(&orgFenceAllowNamespaces, "org-fence-allow-namespaces", gitops.DefaultOrgFenceAllowNamespaces,
		"Comma-separated namespaces outside its own that a pod synced out of an Organization vCluster may reach.")

	opts := zap.Options{Development: false}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	log := ctrl.Log.WithName("organization-controller")

	if agentSpace {
		os.Exit(runAgentSpace(metricsAddr, probeAddr, enableLeaderElection))
	}

	fenceNamespaces, fenceErr := gitops.ParseOrgFenceAllowNamespaces(orgFenceAllowNamespaces)
	if fenceErr != nil {
		log.Error(fenceErr, "invalid --org-fence-allow-namespaces")
		os.Exit(1)
	}

	// Required env.
	kcAddr := mustEnv("CATALYST_KC_ADDR", log)
	kcRealm := envOr("CATALYST_KC_REALM", "sovereign")
	kcSAID := mustEnv("CATALYST_KC_SA_CLIENT_ID", log)
	kcSASecret := mustEnv("CATALYST_KC_SA_CLIENT_SECRET", log)

	giteaURL := mustEnv("CATALYST_GITEA_URL", log)
	giteaToken := mustEnv("CATALYST_GITEA_TOKEN", log)

	// ADR-0069: every Organization has a realm of its own, kept by this
	// controller with the client CATALYST_KC_REALMS_CLIENT_ID of realm master,
	// whose secret is the mounted file CATALYST_KC_REALMS_SECRET_FILE. The chart
	// sets all three. Without the switch no realm is made and the status says so;
	// the client is needed all the same, because a realm made earlier is removed
	// with its Organization.
	perOrgRealmEnabled := envBoolDefaultFalse("CATALYST_PER_ORG_REALM_ENABLED")
	realmsClientID := envOr("CATALYST_KC_REALMS_CLIENT_ID", "organization-realms")
	realmsSecretFile := mustEnv("CATALYST_KC_REALMS_SECRET_FILE", log)

	hostCluster := mustEnv("CATALYST_HOST_CLUSTER", log)
	// Issue #4077 — seed values for the single region of the Environment CR
	// the controller auto-ensures per Org. The provider is CLOUD_PROVIDER,
	// the provider pack of the Sovereign this controller runs on (the chart
	// sets it from global.cloud.provider); it has no default. Region code
	// keeps a CRD-valid default (mee), no building block; the real host
	// cluster is bound via the explicit hostCluster override (=
	// CATALYST_HOST_CLUSTER), and a canonical
	// `{provider}-{region}-{bb}-{envType}` host-cluster name overrides these
	// at runtime. Per Inviolable Principle #4, env-driven.
	envRegionProvider := strings.TrimSpace(os.Getenv("CLOUD_PROVIDER"))
	envRegionCode := envOr("CATALYST_ENV_REGION_CODE", "mee")
	chartVer := envOr("CATALYST_VCLUSTER_CHART_VERSION", "0.33.401")
	helmRepoName := envOr("CATALYST_VCLUSTER_HELMREPO_NAME", "loft")
	helmRepoNs := envOr("CATALYST_VCLUSTER_HELMREPO_NAMESPACE", "vcluster-system")
	// #3760 (Refs #3376 #3754): the registry host the per-Org vCluster images
	// pull through (proxy-cache). Without proxying, the harbor-proxy-pull
	// Kyverno ClusterPolicy DENIES the StatefulSet. After the cutover the
	// variables document names the Sovereign's own host instead
	// (internal/controller/image_registry.go).
	vclusterImageRegistry := envOr("CATALYST_VCLUSTER_IMAGE_REGISTRY", "harbor.openova.io")
	branch := envOr("CATALYST_GITEA_BRANCH", "main")
	// PR #3700 §4.3 — per-Org vCluster Flux loop. The in-cluster Gitea URL
	// the per-Org Flux GitRepository clones from. Defaults to the same
	// in-cluster Service the application-controller's GiteaInClusterURL +
	// the chart's Flux sources use. When this resolves empty the loop is
	// skipped (vclusterReadiness keeps reporting Pending) — but the default
	// ensures a fresh prov wires it automatically with zero operator action.
	giteaInClusterURL := envOr("CATALYST_GITEA_INCLUSTER_URL", "http://gitea-http.gitea.svc.cluster.local:3000")
	fluxNamespace := envOr("CATALYST_FLUX_NAMESPACE", "flux-system")
	fluxIntervalSeconds := envIntOr("CATALYST_FLUX_INTERVAL_SECONDS", fluxsource.DefaultIntervalSeconds)
	// Flux basic-auth Secret (in fluxNamespace) holding the Gitea PAT the
	// per-Org GitRepository uses to clone (bp-gitea REQUIRE_SIGNIN_VIEW=true
	// → anonymous clone 401s). Empty == anonymous, matching the
	// application-controller's FLUX_GITEA_SECRET_REF default.
	fluxGiteaSecretRef := envOr("CATALYST_FLUX_GITEA_SECRET_REF", "")
	// ADR-0015 D3 — the ONE region registry. A malformed list is fatal: the
	// per-Org Flux objects are committed once per region and no region may
	// be guessed.
	regionRegistry, err := regions.FromEnv()
	if err != nil {
		log.Error(err, "region registry")
		os.Exit(1)
	}
	ownRegion := strings.TrimSpace(os.Getenv(regions.EnvRegionID))
	sovereignFQDN := envOr("SOVEREIGN_FQDN", hostCluster)
	sovereignRegionRepoOwner := envOr("SOVEREIGN_REGION_REPO_OWNER", "openova")
	sovereignRegionRepo := envOr("SOVEREIGN_REGION_REPO", "sovereign-regions")
	// Slice F2 (#1098): namespace where federation client-secret K8s
	// Secrets live. The chart's value federationSecretNamespace sets it and
	// gives the controller its right to get Secrets there; without the value
	// the controller has no such right.
	fedSecretNs := envOr("CATALYST_FEDERATION_SECRET_NAMESPACE", "catalyst-controllers")
	// Namespace where per-Org UserAccess Claim CRs are written. Defaults
	// to `catalyst-system` per the qa-fixtures convention. Per Inviolable
	// Principle #4 the deployment env can override this for non-canonical
	// installs.
	uaNs := envOr("CATALYST_USERACCESS_NAMESPACE", "catalyst-system")

	// #4075 — per-pool console TLS. The dedicated console Cilium Gateway
	// (#4053) the per-Org console HTTPRoute attaches to + the per-pool
	// `*.<parentDomain>` wildcard listener/Certificate are appended to.
	// Defaults match clusters/_template/sovereign-tls/cilium-gateway-
	// console.yaml + the own-zone DNS-01 ClusterIssuer of
	// bp-cert-manager-powerdns-webhook, which answers in the Sovereign's
	// own PowerDNS for every Organization pool domain (SOV-330); the
	// parent's issuer pair is not rendered on a Sovereign (SOV-311). Per
	// Inviolable Principle #4 all four knobs are env-overridable for
	// non-canonical installs.
	consoleGatewayName := envOr("CATALYST_CONSOLE_GATEWAY_NAME", "cilium-gateway-console")
	consoleGatewayNs := envOr("CATALYST_CONSOLE_GATEWAY_NAMESPACE", "kube-system")
	consoleTLSIssuer := envOr("CATALYST_CONSOLE_TLS_CLUSTER_ISSUER", "letsencrypt-dns01-prod-own-zone")
	consoleTLSCertNs := envOr("CATALYST_CONSOLE_TLS_CERT_NAMESPACE", "kube-system")

	// #4186 — per-Org console HTTPRoute backends. The console host
	// (console.<slug>.<pool>) is served by catalyst-ui + catalyst-api in
	// catalyst-system; the route + backendRefs share that namespace so they
	// resolve without a ReferenceGrant. Defaults match the catalyst chart
	// Service names/ports; env-overridable per Inviolable Principle #4.
	// #5246 — per-Org console listeners span EVERY region. The secondary
	// regions' kubeconfigs already exist in-cluster as the #5359 bridge Secret
	// (`<regionKey>.yaml` per secondary CP); the Cilium ClusterMesh config
	// Secret is the independent witness of how many other regions this
	// Sovereign has, so "no kubeconfigs wired" can never silently read as "no
	// secondary regions". Defaults match the shipping chart; per Inviolable
	// Principle #4 all four are env-overridable.
	secondaryKubeconfigSecret := envOr("CATALYST_SECONDARY_REGION_KUBECONFIG_SECRET", "cutover-secondary-kubeconfigs")
	secondaryKubeconfigSecretNs := envOr("CATALYST_SECONDARY_REGION_KUBECONFIG_SECRET_NAMESPACE", "catalyst")
	clusterMeshSecret := envOr("CATALYST_CLUSTERMESH_SECRET", "cilium-clustermesh")
	clusterMeshSecretNs := envOr("CATALYST_CLUSTERMESH_SECRET_NAMESPACE", "kube-system")

	// #6027 — the SECOND region witness. The ClusterMesh Secret above does not
	// exist until the mesh is ESTABLISHED, so on a 2-region Sovereign whose
	// mesh has not come up it is indistinguishable from a single-region one and
	// the shortfall check silently expects zero secondaries. `configuredRegions`
	// is written at bootstrap by the catalyst-platform chart and is independent
	// of both ClusterMesh and the cutover chart that produces the kubeconfig
	// bridge, so it is decidable in exactly that window. Injected by the chart
	// as a `configMapKeyRef` on catalyst-system/sovereign-fqdn (optional:true),
	// which is why an empty value is normal on Catalyst-Zero and legacy
	// Sovereigns and simply leaves the ClusterMesh witness deciding alone.
	configuredRegions := envOr("CATALYST_CONFIGURED_REGIONS", "")

	consoleRouteNs := envOr("CATALYST_CONSOLE_ROUTE_NAMESPACE", "catalyst-system")
	consoleAPISvc := envOr("CATALYST_CONSOLE_API_SERVICE", "catalyst-api")
	consoleUISvc := envOr("CATALYST_CONSOLE_UI_SERVICE", "catalyst-ui")
	consoleAPIPort := int32(envIntOr("CATALYST_CONSOLE_API_PORT", 8080))
	consoleUIPort := int32(envIntOr("CATALYST_CONSOLE_UI_PORT", 80))

	// #4236 — per-Org name A-record write. The org-controller writes
	// `console.<slug>.<parentDomain>` + the per-Org wildcard to the Sovereign's
	// own PowerDNS (tenant_dns.go); the Sovereign holds no key to the parent's
	// PowerDNS (SOV-311).
	//
	// tenantConsoleLBIPv4 — the dedicated console-ELB EIP (#4053) the per-Org
	// console host resolves to. tenantPrimaryLBIPv4 — the primary/shared LB IP
	// fallback for a single-LB / pre-#4053 Sovereign. Both empty → the write is
	// skipped (logged), never a hard error.
	tenantConsoleLBIPv4 := strings.TrimSpace(os.Getenv("CATALYST_TENANT_CONSOLE_LB_IPV4"))
	tenantPrimaryLBIPv4 := strings.TrimSpace(os.Getenv("CATALYST_OTECH_INGRESS_IPV4"))

	options, err := managerOptions()
	if err != nil {
		log.Error(err, "git client label")
		os.Exit(1)
	}
	options.Metrics = metricsserver.Options{BindAddress: metricsAddr}
	options.HealthProbeBindAddress = probeAddr
	options.LeaderElection = enableLeaderElection
	options.LeaderElectionID = "organization-controller.orgs.openova.io"
	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), options)
	if err != nil {
		log.Error(err, "manager init")
		os.Exit(1)
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		log.Error(err, "healthz")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		log.Error(err, "readyz")
		os.Exit(1)
	}

	// Decision record 0027 R2: every repository, and the system webhook, on each follower region too.
	giteaClient := gitea.MustNewWithFollowers(giteaURL, giteaToken, os.Getenv)
	// The follower reconcile, the safety net of that copy: every repository of
	// the writer on every follower with its push mirror, once per interval (the
	// chart sets GITEA_FOLLOWER_RECONCILE_INTERVAL), on the leader only.
	followerInterval, err := gitea.FollowerReconcileIntervalFromEnv(os.Getenv)
	if err != nil {
		log.Error(err, "follower reconcile interval")
		os.Exit(2)
	}
	if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		giteaClient.RunFollowerReconcile(ctx, followerInterval)
		return nil
	})); err != nil {
		log.Error(err, "follower reconcile")
		os.Exit(1)
	}

	// Robot bootstrap: the same Gitea client, and the robot tokens in
	// OpenBao, where catalyst-api reads them at run time. The store logs in
	// with Kubernetes auth (role iacbootstrap.Role, the projected token of
	// audience openbao); no OpenBao token is read from the environment.
	// The address and the listener CA come from the chart (SEC-330): the
	// address follows the store's listener stage, the CA is ca.crt of the
	// ConfigMap openbao-listener-ca. Neither the stage nor the address given
	// refuses the start: there is no default (storetls.Listener).
	openbaoStage, openbaoAddr, err := storetls.Listener(
		strings.TrimSpace(os.Getenv("OPENBAO_LISTENER_STAGE")), strings.TrimSpace(os.Getenv("OPENBAO_ADDR")))
	if err != nil {
		log.Error(err, "the store's listener")
		os.Exit(1)
	}
	baoCfg := iacbootstrap.OpenBaoConfig{
		Addr:      openbaoAddr,
		Role:      iacbootstrap.Role,
		TokenFile: iacbootstrap.TokenFile,
		CAFile:    envOr("OPENBAO_CA_FILE", storetls.DefaultCAFile),
	}
	iacTokens := iacbootstrap.NewOpenBaoStore(baoCfg)
	// The administrator's token creates the robots; each robot mints its
	// own token by Basic auth (Gitea refuses a token on that route).
	iacGitea := iacbootstrap.Gitea{Client: giteaClient}
	// The fleet robot, on the leader: the fleet repository may not exist
	// yet on a new Sovereign, so a failed try is logged and tried again.
	if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		for wait := 5 * time.Second; ; wait = min(2*wait, 5*time.Minute) {
			err := iacbootstrap.EnsureFleetRobot(ctx, iacGitea, iacTokens, sovereignFQDN, sovereignRegionRepoOwner, sovereignRegionRepo)
			if err == nil {
				log.Info("fleet robot: user, write access and token in place", "robot", iacbootstrap.FleetRobot)
				return nil
			}
			log.Error(err, "fleet robot: not in place; trying again", "robot", iacbootstrap.FleetRobot, "wait", wait.String())
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(wait):
			}
		}
	})); err != nil {
		log.Error(err, "fleet robot")
		os.Exit(1)
	}

	// The commit library: every Git write of the reconciler and the intent
	// root below go through it, with the same token (the shared robot).
	gitWriter, err := gitwrite.New(gitwrite.Config{
		BaseURL:     giteaURL,
		Tokens:      gitwrite.SharedTokenSource(giteaToken),
		RobotDomain: "robots." + sovereignFQDN,
	})
	if err != nil {
		log.Error(err, "commit library")
		os.Exit(1)
	}

	liveKC := controller.NewLiveKeycloak(kcAddr, kcRealm, kcSAID, kcSASecret)
	realms := controller.NewLiveOrganizationRealms(liveKC, realmsClientID, realmsSecretFile,
		"https://auth."+sovereignFQDN, iacbootstrap.NewRegistrarStore(iacTokens, ownRegion, nil), ownRegion, regionRegistry.IDs())
	r := &controller.Reconciler{
		Client:                    mgr.GetClient(),
		PodReader:                 mgr.GetAPIReader(),
		DNSItemsReader:            mgr.GetAPIReader(),
		ControllerServiceAccount:  strings.TrimSpace(os.Getenv("CATALYST_ORG_CONTROLLER_SERVICE_ACCOUNT")),
		ControllerNamespace:       strings.TrimSpace(os.Getenv("POD_NAMESPACE")),
		Log:                       log.WithName("reconciler"),
		Keycloak:                  liveKC,
		PerOrgRealmEnabled:        perOrgRealmEnabled,
		Realms:                    realms,
		AgentSpaceEnabled:         agentSpaceEnabled,
		GiteaClient:               giteaClient,
		GitWriter:                 gitWriter,
		HostCluster:               hostCluster,
		EnvRegionProvider:         envRegionProvider,
		EnvRegionCode:             envRegionCode,
		VClusterChartVersion:      chartVer,
		VClusterHelmRepoName:      helmRepoName,
		VClusterHelmRepoNamespace: helmRepoNs,
		VClusterImageRegistry:     vclusterImageRegistry,
		OrgFenceAllowNamespaces:   fenceNamespaces,
		OpenBaoAddr:               openbaoAddr,
		OpenBaoListenerStage:      openbaoStage,
		OrgKeycloakChartVersion:   strings.TrimSpace(os.Getenv("CATALYST_ORG_BP_KEYCLOAK_VER")),
		Branch:                    branch,
		GiteaInClusterURL:         giteaInClusterURL,
		FluxNamespace:             fluxNamespace,
		FluxIntervalSeconds:       fluxIntervalSeconds,
		FluxGiteaSecretRef:        fluxGiteaSecretRef,
		Regions:                   regionRegistry,
		SovereignFQDN:             sovereignFQDN,
		SovereignRegionRepoOwner:  sovereignRegionRepoOwner,
		SovereignRegionRepo:       sovereignRegionRepo,
		FederationSecretNamespace: fedSecretNs,
		UserAccessNamespace:       uaNs,
		IacBootstrapGitea:         iacGitea,
		IacBootstrapTokens:        iacTokens,
		ConsoleGatewayName:        consoleGatewayName,
		ConsoleGatewayNamespace:   consoleGatewayNs,
		ConsoleTLSClusterIssuer:   consoleTLSIssuer,
		ConsoleTLSCertNamespace:   consoleTLSCertNs,
		ConsoleRouteNamespace:     consoleRouteNs,
		ConsoleAPIService:         consoleAPISvc,
		ConsoleUIService:          consoleUISvc,
		ConsoleAPIPort:            consoleAPIPort,
		ConsoleUIPort:             consoleUIPort,
		TenantConsoleLBIPv4:       tenantConsoleLBIPv4,
		TenantPrimaryLBIPv4:       tenantPrimaryLBIPv4,

		SecondaryRegionKubeconfigSecretName:      secondaryKubeconfigSecret,
		SecondaryRegionKubeconfigSecretNamespace: secondaryKubeconfigSecretNs,
		ClusterMeshSecretName:                    clusterMeshSecret,
		ClusterMeshSecretNamespace:               clusterMeshSecretNs,
		ConfiguredRegions:                        configuredRegions,
	}
	if err := r.SetupWithManager(mgr); err != nil {
		log.Error(err, "setup reconciler")
		os.Exit(1)
	}
	// A partner's client at the Organization's realm is made only here, from constants, on a
	// PartnerClient request in the Organization's namespace: the requester holds no credential
	// at the sign-in service.
	if perOrgRealmEnabled {
		pcr := &controller.PartnerClientReconciler{Client: mgr.GetClient(), Keycloak: realms.Partners(), Log: log.WithName("partnerclient")}
		if err := pcr.SetupWithManager(mgr); err != nil {
			log.Error(err, "setup partnerclient")
			os.Exit(1)
		}
	}

	// SVC-638 — a product's client at the Git server of every region, from the
	// declaration its Blueprint ships; its id and secret go into the store of
	// the same region. Off by default: a consent gives the product the person's
	// whole right at the Git server (docs/SECURITY.md section 5.5).
	if envBoolDefaultFalse("CATALYST_GIT_CLIENTS_ENABLED") {
		gitClients := controller.NewGitClientReconciler(r, giteaClient,
			iacbootstrap.NewGitClientStore(iacTokens, ownRegion, nil),
			log.WithName("gitclient"))
		if err := gitClients.SetupWithManager(mgr); err != nil {
			log.Error(err, "setup gitclient")
			os.Exit(1)
		}
	}

	// CTL-130 — the one Gitea system webhook that pushes every commit to the
	// Flux Receiver flux-system/sovereign-gitea of this cluster. Without the
	// Receiver kind no hook is kept and the sources' interval delivers.
	hookReconciler := &hooks.Reconciler{
		Client:  mgr.GetClient(),
		Secrets: mgr.GetAPIReader(),
		Gitea:   giteaClient,
		Log:     log.WithName("gitea-system-hook"),
	}
	if err := hookReconciler.SetupWithManager(mgr); err != nil {
		if !errors.Is(err, hooks.ErrNoReceiverKind) {
			log.Error(err, "setup gitea-system-hook")
			os.Exit(1)
		}
		log.Info("gitea-system-hook: not started; commits reach Flux by the sources' interval only", "reason", err.Error())
	}

	// #4236 — surface where the per-Org name A-records go so a sovereign-admin
	// can tell at a glance whether fresh-signup console hosts will resolve.
	// Logged once at startup. Only the Sovereign's own PowerDNS is written
	// (CATALYST_ORG_DNS=local); otherwise the step refuses (SOV-311).
	log.Info("tenant-dns: Organization names go to the Sovereign's own PowerDNS only",
		"org_dns", strings.TrimSpace(os.Getenv("CATALYST_ORG_DNS")),
		"console_lb_ipv4", tenantConsoleLBIPv4,
		"primary_lb_ipv4_fallback", tenantPrimaryLBIPv4)

	// D35 consume-leg — subscribe to the two canonical Catalyst NATS
	// subjects so a `tenant.created` / `order.placed` envelope nudges
	// the matching Organization CR into a fresh Reconcile within ~50ms
	// of the publish. Best-effort wiring: when NATS_URL is unset (e.g.
	// Catalyst-Zero contabo path where NATS is not deployed) we log
	// "NATS not wired" and continue — the existing 30s informer
	// requeue fallback inside r.Reconcile keeps the controller correct.
	natsURL := strings.TrimSpace(os.Getenv("NATS_URL"))
	if natsURL != "" {
		// #5364 — publish leg: the reconciler emits the canonical
		// `tenant.deleted` event on Org-CR finalizer teardown; the notification
		// service removes on it what it keeps of the Organization. The
		// publisher waits for a broker that starts later than this Pod (the
		// kit orders no slot 07 before slot 13). An address that is no address
		// logs + leaves the publisher nil, never fatal: the finalizer path
		// does not need the bus.
		if pub, err := natsbus.NewWaitingPublisher(natsURL); err != nil {
			log.Error(err, "natsbus: no publisher — tenant.deleted emit-on-finalizer disabled (#5364); Org deletes still run the org-controller-half teardown",
				"nats_url", natsURL)
		} else {
			r.TenantEventPublisher = pub
			defer pub.Close()
			log.Info("natsbus: tenant.deleted publish-leg wired (#5364)",
				"nats_url", natsURL, "subject", natsbus.SubjectTenantDeleted)
		}

		if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
			sub, err := natsbus.Connect(natsURL)
			if err != nil {
				log.Error(err, "natsbus: connect failed — D35 consume-leg disabled",
					"nats_url", natsURL)
				return nil // non-fatal — informer requeue is the canonical fallback
			}
			bridge := &controller.NATSBridge{
				Client: mgr.GetClient(),
				Log:    log.WithName("natsbridge"),
			}
			// Only events from the first start on: the informer has reconciled
			// every Organization there is, and the stream keeps 14 days of older
			// ones, also about Organizations whose name another one has since.
			newOnly := natsbus.SubscribeOptions{NewOnly: true}
			if err := sub.Subscribe(ctx,
				natsbus.SubjectTenantCreated,
				"organization-controller-tenant-created",
				bridge.HandleTenantCreated,
				newOnly,
			); err != nil {
				log.Error(err, "natsbus: subscribe tenant.created failed")
			}
			if err := sub.Subscribe(ctx,
				natsbus.SubjectOrderPlaced,
				"organization-controller-order-placed",
				bridge.HandleOrderPlaced,
				newOnly,
			); err != nil {
				log.Error(err, "natsbus: subscribe order.placed failed")
			}
			<-ctx.Done()
			sub.Close()
			return nil
		})); err != nil {
			log.Error(err, "natsbus: add runnable failed")
			os.Exit(1)
		}
		log.Info("natsbus: D35 consume-leg wired",
			"nats_url", natsURL,
			"subjects", []string{natsbus.SubjectTenantCreated, natsbus.SubjectOrderPlaced},
		)
	} else {
		log.Info("natsbus: NATS_URL unset — D35 consume-leg disabled (informer-requeue fallback only)")
	}

	// CTL-120 — the placeholder of the fleet intent path. The Kustomization
	// sovereign-intent (clusters/_template/sovereign-region/base/
	// intent-kustomization.yaml) applies clusters/<fqdn>/intent/ of the
	// Sovereign region repo in the writer region, and Flux fails on a missing
	// path. This controller runs in the writer region only (a follower's
	// platform release is suspended), so it commits the placeholder there,
	// once, through gitwrite with the scope fleet-intent. The call starts
	// before the manager and does not hold it: on a new Sovereign the
	// repository may not exist yet, so a failed try is logged and tried again
	// until it lands or the process stops.
	ctx := ctrl.SetupSignalHandler()
	intentRepo := gitwrite.Repo{Owner: sovereignRegionRepoOwner, Name: sovereignRegionRepo, Branch: branch}
	go func() {
		if err := intentroot.EnsureRetrying(ctx, gitWriter, intentRepo, sovereignFQDN, intentroot.DefaultRetry, log.WithName("intent-root")); err != nil && ctx.Err() == nil {
			log.Error(err, "intent-root: the placeholder of the fleet intent path cannot be committed; the Kustomization sovereign-intent stays not Ready",
				"path", intentroot.Path(sovereignFQDN))
		}
	}()

	log.Info("starting manager",
		"host_cluster", hostCluster,
		"keycloak_addr", kcAddr,
		"keycloak_realm", kcRealm,
		"gitea_url", giteaURL,
		"vcluster_chart_version", chartVer,
	)
	if err := mgr.Start(ctx); err != nil {
		log.Error(err, "manager start")
		os.Exit(1)
	}
}

// runAgentSpace runs the agent-space reconciler alone (AIP-204): it reads
// only CATALYST_AGENT_SPACE_API_URL and the agent platform's certificates the
// chart mounts into its own Pod, under a leader-election lease of its own.
func runAgentSpace(metricsAddr, probeAddr string, enableLeaderElection bool) int {
	log := ctrl.Log.WithName("organization-agent-space")
	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "organization-agent-space.orgs.openova.io",
	})
	if err != nil {
		log.Error(err, "manager init")
		return 1
	}
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		log.Error(err, "healthz")
		return 1
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		log.Error(err, "readyz")
		return 1
	}
	if err := (&controller.AgentSpaceReconciler{
		Client: mgr.GetClient(),
		Log:    log,
	}).SetupWithManager(mgr); err != nil {
		log.Error(err, "agent-space reconciler setup")
		return 1
	}
	log.Info("organization agent-space reconciler starting",
		"agent_space_api_url", os.Getenv(controller.AgentSpaceAPIURLEnv))
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		log.Error(err, "manager start")
		return 1
	}
	return 0
}

func mustEnv(key string, log interface {
	Error(err error, msg string, kvs ...any)
},
) string {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		log.Error(fmt.Errorf("missing env"), "required env var unset", "key", key)
		os.Exit(2)
	}
	return v
}

func envOr(key, fallback string) string {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	return v
}

// envIntOr reads a positive-integer env var, falling back to `fallback`
// when unset, empty, or unparseable / non-positive (a 0 or negative
// interval would make Flux reject the CR). Per Inviolable Principle #4 the
// knob is operator-overridable but defended against a fat-fingered value.
func envIntOr(key string, fallback int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return fallback
	}
	return n
}

// envBoolDefaultFalse reads a boolean env var that defaults to FALSE when
// unset/empty (opt-in). Only the explicit strings "true"/"1"/"yes"/"on"
// (case-insensitive) enable it — every other value (including unset)
// is false. Modeled to avoid the Sprig-style false-is-empty trap
// (memory feedback_sprig_default_bool_unsafe.md): we branch on the
// enable-tokens, NOT on emptiness, so a missing var correctly stays off.
func envBoolDefaultFalse(key string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "true", "1", "yes", "on":
		return true
	default:
		return false
	}
}
