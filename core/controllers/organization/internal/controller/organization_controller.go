// Package controller hosts the Organization reconciler. Per ADR-0001
// §2.1 (Flux is the only deployment path) and §2.2 (Crossplane is
// cloud-only — K8s-to-K8s reconciliation is in-cluster controllers'
// job), the reconciler:
//
//  1. Ensures a Keycloak group exists at /<slug> with attributes
//     {org=[<slug>], tier=[<tier>]}.
//  2. Ensures a Gitea Org exists with username=<slug>.
//  3. Renders + writes a vCluster HelmRelease into the per-Org Gitea
//     repo (auto-created if absent).
//  3b. Find-or-creates the host-cluster Flux GitRepository + Kustomization
//     that reconcile that per-Org repo's ./vcluster tree onto the host
//     cluster (per_org_flux.go, PR #3700 §4.3). This is what makes the
//     vCluster manifest from step 3 actually get APPLIED — previously the
//     design assumed a manual one-off `clusters/<host>/tenants/<slug>/`
//     Kustomization the Sovereign-admin set up by hand, which never ran on
//     a fresh prov, leaving the manifest as orphaned bytes (Pending).
//  4. Reads the access of each spec.owners[] entry back: the UserAccess,
//     which catalyst-api commits to Git and Flux applies, and the RoleBinding
//     slice C5's useraccess-controller makes from it. It writes neither.
//  5. Updates Organization.status with the reconciled IDs/paths +
//     conditions + observedGeneration.
//
// The reconciler is idempotent: running on a steady-state CR is a
// no-op (every "ensure" is a find-or-create, and the commit library makes
// no commit when every file is byte-equal).

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openova-io/openova/core/controllers/organization/internal/gitops"
	"github.com/openova-io/openova/core/controllers/organization/internal/iacbootstrap"
	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	"github.com/openova-io/openova/core/controllers/pkg/gitea"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/orgend"
	"github.com/openova-io/openova/core/controllers/pkg/orgruntime"
	"github.com/openova-io/openova/core/controllers/pkg/regions"
	"github.com/openova-io/openova/core/controllers/pkg/upstreamwatch"
)

// userAccessGVR is the CLUSTER-scoped UserAccess CR group/version/kind
// the reconciler reads per Org owner (catalyst-api commits it). Defined in
// platform/crossplane-claims/chart/templates/crds/useraccess.yaml as
// access.openova.io/v1alpha1.
//
// NOTE on scope (Refs #4773): UserAccess is a plain CLUSTER-scoped CRD.
// The former Crossplane-Claim coupling (which made the Claim namespaced)
// is gone; more importantly the resource MUST be cluster-scoped because
// the useraccess-controller materializes RoleBindings into the Org's own
// namespace (≠ wherever the CR lives) and ClusterRoleBindings for
// wildcard grants, owning each via an ownerReference — a namespaced
// owner cannot own a cross-namespace RoleBinding (the GC would delete it)
// nor a cluster-scoped ClusterRoleBinding (invalid ownerRef). So the CR
// is cluster-scoped: NO metadata.namespace, and Get routes to the cluster
// path. This mirrors Organization itself being cluster-
// scoped so it can own children across namespaces.
var userAccessGVR = schema.GroupVersionResource{
	Group:    "access.openova.io",
	Version:  "v1alpha1",
	Resource: "useraccesses",
}

// userAccessGVK is the matching kind (used for unstructured.Object).
var userAccessGVK = schema.GroupVersionKind{
	Group:   "access.openova.io",
	Version: "v1alpha1",
	Kind:    "UserAccess",
}

// Reconciler reconciles Organization CRs. The fields are
// dependency-injected from cmd/main.go (live) or controller_test.go
// (fakes). Per the package doc, all "ensure" operations are
// idempotent.
type Reconciler struct {
	client.Client
	Log logr.Logger

	// PodReader is the UNCACHED reader the #7067 classless platform credit lists the
	// Organization namespace's pods with (platform_scope_gate.go) —
	// mgr.GetAPIReader() in production, so no cluster-wide pod informer is
	// started (the controller may read pods only per Org namespace). It also
	// reads the realm profile ConfigMap (per_org_realm.go), which the
	// controller may get by name in one namespace, never list. Nil = the
	// cached Client (tests).
	PodReader client.Reader

	// DNSItemsReader is the uncached reader of the DNS items, the one
	// ConfigMap that says which names of an Organization the DNS engine writes
	// (tenant_dns_items.go, CTL-824): mgr.GetAPIReader() in production. Nil =
	// no name is claimed (tests).
	DNSItemsReader client.Reader

	// agentPlatform tells the watch of the WorkerPools that this installation
	// has the agent platform (agent_workers_watch.go). SetupWithManager sets it;
	// nil has no watch to tell.
	agentPlatform *platformSeen

	// consoleFront tells the watch of the console Gateway's firewall object that
	// the Gateway stands behind it, or is on its way (tenant_console_move.go).
	// Nil without SetupWithManager.
	consoleFront *platformSeen

	// ControllerServiceAccount / ControllerNamespace are this controller's own
	// ServiceAccount, bound per Org namespace for that read (empty = the
	// chart defaults, gitops.DefaultControllerServiceAccount / Namespace).
	ControllerServiceAccount string
	ControllerNamespace      string

	// Now is the clock the BSS spend-limit stop is read against
	// (spec.overageStoppedUntil, overageStop); nil = time.Now. Tests pin it.
	Now func() time.Time

	// Keycloak is the Keycloak Admin client (interface for testability).
	Keycloak KeycloakClient

	// Ends is the outbox the deletion path records the end of an Organization
	// in; OrganizationEndReconciler sends it as `tenant.deleted`. The event is a
	// REPORT, not an order: the provisioning service cancels the running install
	// waits of the Organization's record, the tenant service drops the record's
	// member rows and the notification service removes the rows it keeps by the
	// Organization's name; none calls the control plane for it. The
	// Organization's own files are not its business: catalyst-api removes them
	// on the tenant service's event. Nil without a bus (NATS_URL unset): there is
	// no service to tell, and nothing is recorded.
	Ends *orgend.Outbox

	// PerOrgRealmEnabled turns the Organization's own realm on (ADR-0069):
	// Reconcile then keeps the realm named after the slug through Realms, and
	// the finalizer erases it when the Organization is deleted. When false the
	// controller surfaces status.perOrgRealm.state=Disabled, and an
	// Organization that asks for a realm profile gets
	// RealmProfileApplied=False, RealmDisabled.
	PerOrgRealmEnabled bool

	// Realms writes and reads back the realms of Organizations. Required when
	// PerOrgRealmEnabled is true.
	Realms OrganizationRealms

	// AgentSpaceEnabled says whether the agent-space Deployment
	// (AgentSpaceReconciler, AIP-204) is installed: the chart passes
	// --agent-space-enabled=controllers.organization.agentSpace.enabled. On, that
	// Deployment owns the finalizer AgentSpaceFinalizer and the delete path
	// waits for it with condition Deleting, reason WaitingForAgentSpace. Off,
	// nothing else removes the finalizer, so the delete path drops it after
	// this reconciler's own teardown. The flag defaults to true; the zero
	// value here (tests) is off.
	AgentSpaceEnabled bool

	// GiteaClient is the Gitea Admin client.
	GiteaClient *gitea.Client

	// GitSignInSource is the id of the single sign-on source at the Git
	// server (git_members.go); 0 is DefaultGitSignInSource.
	GitSignInSource int64

	// gitMembersChanged tells the Git clients of the products who came or
	// left (git_client.go); nil without them.
	gitMembersChanged *offerEvents

	// GitWriter is the commit library every Git write of the reconciler
	// goes through (production: gitwrite.Client with the shared token).
	GitWriter gitwrite.Writer

	// HostCluster is the canonical host-cluster name (e.g.
	// hz-fsn-rtz-prod) — drives the openova.io/host-cluster label and
	// the Organization.status.vcluster.hostCluster field.
	HostCluster string

	// EnvRegionProvider and EnvRegionCode are set by cmd/main.go from
	// CLOUD_PROVIDER and CATALYST_ENV_REGION_CODE and read by nothing: the
	// controller writes no Environment since CTL-182, and catalyst-api
	// computes the region of the Environment it commits for an Org
	// (products/catalyst/bootstrap/api/internal/intent/environments.go).
	EnvRegionProvider string
	EnvRegionCode     string

	// VClusterChartVersion is the vcluster chart SemVer constraint.
	// Per Inviolable Principle #4 it's read from env, never
	// hardcoded.
	VClusterChartVersion string

	// VClusterHelmRepoName / Namespace identify the Flux
	// HelmRepository used to source the vcluster chart. Defaults:
	// loft / vcluster-system (matches clusters/contabo-mkt/tenants/
	// test/).
	VClusterHelmRepoName      string
	VClusterHelmRepoNamespace string

	// VClusterImageRegistry is the configured registry host the per-Org
	// vCluster images pull through (env CATALYST_VCLUSTER_IMAGE_REGISTRY): the
	// origin's. It holds until the cutover has moved this region to the
	// Sovereign's own registry; Registry says when. See gitops.Inputs for the
	// harbor-proxy-pull admission rationale (#3760).
	VClusterImageRegistry string

	// Registry answers the registry host a reconcile renders
	// (image_registry.go). SetupWithManager sets the watch of
	// flux-system/sovereign-variables when it is nil; nil in a test reads
	// VClusterImageRegistry.
	Registry upstreamwatch.Source

	// OrgFenceAllowNamespaces are the namespaces outside its own that a pod
	// synced out of an Organization's vCluster may reach (flag
	// --org-fence-allow-namespaces, see gitops.Inputs). Empty = the default
	// gitops.DefaultOrgFenceAllowNamespaces.
	OrgFenceAllowNamespaces []string

	// OpenBaoAddr is the address of this region's OpenBao at the listener
	// stage (env OPENBAO_ADDR, SEC-330), the address the Organization's
	// SecretStore dials. Empty is the address of the stage; neither given
	// fails the render (storetls.Listener).
	OpenBaoAddr string

	// OpenBaoListenerStage is the listener stage that address derives from
	// (env OPENBAO_LISTENER_STAGE, the chart's same value, SEC-330): the
	// Organization's releases get it and its egress admits the stage's ports.
	// Empty = read from OpenBaoAddr (gitops.Inputs.OpenBaoListenerStage).
	OpenBaoListenerStage string

	// OrgKeycloakChartVersion (CTL-208) OVERRIDES the bp-keycloak version of an
	// Organization's own Keycloak (env
	// CATALYST_ORG_BP_KEYCLOAK_VER, empty by default). Empty is the normal
	// state: the version is read from the bootstrap kit's HelmRelease
	// flux-system/bp-keycloak (keycloakChartVersion), the one source. A range
	// fails the render with a readable error.
	OrgKeycloakChartVersion string

	// signIns are the changes of a sign-in that Flux has not shown yet, by slug
	// (sign_in_turn.go).
	signIns map[string]signInChange

	// LookupCNAME (CTL-208) reads the CNAME of an own-domain Organization's
	// console host for the OwnDomainValidated condition; nil = the system
	// resolver. Tests pin it.
	LookupCNAME func(ctx context.Context, host string) (string, error)

	// Branch is the Gitea branch the controller writes manifests to.
	// Defaults to "main".
	Branch string

	// GiteaInClusterURL is the in-cluster Gitea base URL the per-Org Flux
	// GitRepository clones from (e.g.
	// http://gitea-http.gitea.svc.cluster.local:3000). Drives the
	// per-Org vCluster Flux loop (per_org_flux.go, PR #3700 §4.3). When
	// empty the loop is skipped (vclusterReadiness keeps reporting
	// Pending) — a unit-test Reconciler that only exercises the
	// Keycloak/Gitea code leaves it empty. Per Inviolable Principle #4
	// it is read from env (CATALYST_GITEA_INCLUSTER_URL), never hardcoded.
	GiteaInClusterURL string

	// FluxNamespace is where the per-Org Flux GitRepository + Kustomization
	// CRs are created. Defaults to "flux-system" (matches the
	// application-controller's HostFluxNamespace + the chart's
	// catalog-sovereign / org-tenants Flux sources).
	FluxNamespace string

	// FluxIntervalSeconds is the reconcile interval stamped on the per-Org
	// Flux GitRepository + Kustomization. Defaults to 600
	// (fluxsource.DefaultIntervalSeconds); the Kustomizations retry a failed
	// apply after fluxsource.DefaultRetryIntervalSeconds. Per Inviolable
	// Principle #4 it is operator-overridable (env).
	FluxIntervalSeconds int

	// FluxGiteaSecretRef is the name of a Flux basic-auth Secret (in
	// FluxNamespace) holding the Gitea PAT the per-Org GitRepository uses
	// to clone (bp-gitea sets REQUIRE_SIGNIN_VIEW=true → anonymous clone
	// 401s). Empty == anonymous, matching the application-controller's
	// FluxGiteaSecretRef default.
	FluxGiteaSecretRef string

	// Regions is the Sovereign's region registry (ADR-0015 D3,
	// SOVEREIGN_REGIONS_JSON). The per-Org Flux objects are committed once
	// per region (per_org_flux.go, ADR-0015 D1).
	Regions regions.Registry

	// SovereignFQDN keys the region paths `clusters/<fqdn>/regions/<id>/`
	// when an Organization carries no spec.sovereignRef.
	SovereignFQDN string

	// SovereignRegionRepoOwner / SovereignRegionRepo name the Sovereign-local
	// Gitea repo holding every region's path (default openova/sovereign-regions).
	SovereignRegionRepoOwner string
	SovereignRegionRepo      string

	// RegionGit overrides GiteaClient and GitWriter for the per-region
	// writer (tests).
	RegionGit RegionGit

	// FederationSecretNamespace is the K8s namespace where the
	// `spec.identity.federationConfig.clientSecretRef` Secret lives.
	// Defaults to "catalyst-controllers" (the namespace the controller
	// itself runs in). Per Inviolable Principle #5, the operator's
	// secret-handling story is "put the SealedSecret in the controller's
	// namespace; the controller never reaches across namespaces" —
	// keeps RBAC scope minimal.
	FederationSecretNamespace string

	// UserAccessNamespace is the namespace where the per-Org UserAccess
	// Claim CRs are written. Defaults to "catalyst-system" — the
	// Sovereign-wide IAM namespace per
	// products/catalyst/chart/templates/qa-fixtures/useraccess-qa-user1.yaml.
	// Per Inviolable Principle #4 (never hardcode), the deployment env
	// CATALYST_USERACCESS_NAMESPACE overrides this for non-canonical
	// installs.
	UserAccessNamespace string

	// IacBootstrapGitea is the narrow GiteaClient seam the
	// iacbootstrap package uses. Production wires the same
	// `*gitea.Client` as `GiteaClient` above; tests inject a fake. Nil
	// disables the bootstrap flow (the Reconcile loop surfaces
	// state=Disabled).
	IacBootstrapGitea iacbootstrap.GiteaClient

	// IacBootstrapTokens is the per-Org robot-token store (OpenBao
	// KV-v2 in production). Nil disables the bootstrap flow.
	IacBootstrapTokens iacbootstrap.TokenStore

	// ──────────────────────────────────────────────────────────────
	// Per-pool console-TLS wiring (issue #4075).
	//
	// When an Organization picks a free-subdomain hostname under a pool
	// parent zone (e.g. `console.<slug>.omani.homes`), the Cilium
	// console Gateway needs (a) a `*.<parentDomain>` TLS Secret to
	// terminate on and (b) a listener bound to that hostname+Secret.
	// Neither exists out of the box — the bootstrap-rendered console
	// Gateway only carries the apex `*.<sovFQDN>` listener + cert. The
	// result is ERR_CONNECTION_CLOSED on the customer-Org console URL
	// (no SNI match → no cert → TLS handshake closed), which blocked
	// the agentic customer journey (#4075). reconcileTenantConsoleTLS
	// closes that gap by issuing a cert-manager Certificate per pool
	// parent and appending a matching listener to the console Gateway.
	// All values flow through env per Inviolable Principle #4.

	// ConsoleGatewayName / ConsoleGatewayNamespace identify the
	// dedicated console Cilium Gateway (#4053 blast-radius isolation)
	// the per-Org console HTTPRoute attaches to and the per-pool
	// `*.<parentDomain>` listener is appended to. Defaults:
	// cilium-gateway-console / kube-system (matches
	// clusters/_template/sovereign-tls/cilium-gateway-console.yaml).
	ConsoleGatewayName      string
	ConsoleGatewayNamespace string

	// ConsoleTLSClusterIssuer is the cert-manager ClusterIssuer that
	// solves the per-pool `*.<parentDomain>` Certificate. It MUST be a
	// DNS-01 issuer whose solver covers the pool parent zone (a
	// wildcard SAN cannot be issued via HTTP-01). Default:
	// letsencrypt-dns01-prod-own-zone (the own-zone DNS-01 ClusterIssuer of
	// bp-cert-manager-powerdns-webhook, answering in the Sovereign's own
	// PowerDNS for every Organization pool domain).
	ConsoleTLSClusterIssuer string

	// ConsoleTLSCertNamespace is the namespace the per-pool wildcard
	// Certificate + Secret are written to. MUST equal the console
	// Gateway's namespace so the Gateway's certificateRefs (Secret,
	// same-namespace by default) resolve without a ReferenceGrant.
	// Default: kube-system.
	ConsoleTLSCertNamespace string

	// ── Per-Org console HTTPRoute backends (#4186) ────────────────────────
	// The per-Org console host (console.<slug>.<pool>) is served by the
	// catalyst-ui SPA + catalyst-api (the SAME Sovereign console + API the
	// operator front door uses), NOT by an Org-namespace product backend.
	// The route + these Services live in ConsoleRouteNamespace (catalyst-
	// system) so the backendRefs resolve same-namespace without a
	// ReferenceGrant — matching the hand-applied `issue-4075-live-unblock`
	// route the funnel previously needed. All env-overridable (Principle #4).

	// ConsoleRouteNamespace is the namespace the per-Org console HTTPRoute is
	// written to. MUST be the namespace where catalyst-api + catalyst-ui
	// Services live so backendRefs resolve same-namespace. Default:
	// catalyst-system.
	ConsoleRouteNamespace string
	// ConsoleAPIService / ConsoleAPIPort — catalyst-api Service (the auth
	// handover + /api/ + /catalyst/ backend). Default catalyst-api:8080.
	ConsoleAPIService string
	ConsoleAPIPort    int32
	// ConsoleUIService / ConsoleUIPort — catalyst-ui Service (the SPA catch-
	// all `/` backend). Default catalyst-ui:80.
	ConsoleUIService string
	ConsoleUIPort    int32

	// ── Per-Org name A-record write (issue #4236) ─────────────────────────────
	// The org-controller writes `console.<slug>.<parentDomain>` +
	// `*.<slug>.<parentDomain>` A-records to the Sovereign's own PowerDNS so a
	// fresh marketplace-funnel signup's console host resolves. See
	// tenant_dns.go. The Sovereign holds no key to the parent's PowerDNS
	// (SOV-311): the key of its own PowerDNS is mounted by file.

	// PoolPowerDNSHTTPClient overrides the HTTP client used for the PowerDNS
	// PATCH (tests inject a client pointed at an httptest server). Nil → a 30s
	// default client.
	PoolPowerDNSHTTPClient httpDoer

	// TenantConsoleLBIPv4 is the dedicated console-ELB EIP (#4053) the per-Org
	// console host resolves to (an IPv4 address) — sourced from the
	// sovereign-fqdn ConfigMap `consoleLBIP` key the chart renders from
	// global.sovereignConsoleLBIP (ultimately tofu output console_load_balancer_ip).
	// Env: CATALYST_TENANT_CONSOLE_LB_IPV4.
	TenantConsoleLBIPv4 string
	// TenantPrimaryLBIPv4 is the primary/shared LB IP used as a fallback target
	// when no dedicated console LB exists (single-LB / pre-#4053 Sovereign), so
	// the record still resolves. Env: CATALYST_OTECH_INGRESS_IPV4 (the same key
	// catalyst-api's tenant DNS provisioner reads).
	TenantPrimaryLBIPv4 string

	// #5246 — per-Org console listeners span EVERY region, not just the one
	// this controller runs in. See tenant_console_tls_regions.go for the
	// defect, the seam and the anti-vacuity witness.

	// SecondaryRegionKubeconfigSecretName / …Namespace locate the #5359
	// bridge Secret whose `<regionKey>.yaml` keys carry each secondary
	// region's kubeconfig. Defaults: cutover-secondary-kubeconfigs /
	// catalyst. Env: CATALYST_SECONDARY_REGION_KUBECONFIG_SECRET{,_NAMESPACE}.
	SecondaryRegionKubeconfigSecretName      string
	SecondaryRegionKubeconfigSecretNamespace string

	// ClusterMeshSecretName / …Namespace locate the Cilium ClusterMesh config
	// Secret used as ONE witness of how many other regions this Sovereign has
	// — without a witness, "no kubeconfigs wired" would silently mean "no
	// secondary regions" and the per-region check could never fail.
	// Defaults: cilium-clustermesh / kube-system.
	// Env: CATALYST_CLUSTERMESH_SECRET{,_NAMESPACE}.
	ClusterMeshSecretName      string
	ClusterMeshSecretNamespace string

	// ConfiguredRegions is the comma-separated region-key list this Sovereign
	// was PROVISIONED with — the `configuredRegions` key of the
	// `catalyst-system/sovereign-fqdn` ConfigMap, injected as
	// CATALYST_CONFIGURED_REGIONS exactly the way catalyst-api already
	// consumes it.
	//
	// #6027: the ClusterMesh witness alone cannot decide this. Its Secret is
	// absent until ClusterMesh is ESTABLISHED, so a 2-region Sovereign whose
	// mesh has not come up reads identically to a single-region one and the
	// shortfall check silently expects zero secondaries — measured on one Sovereign,
	// where both regions lacked `cilium-clustermesh`, region B held zero
	// per-Org listeners, and both Organizations still read provisioned. This
	// witness is written at bootstrap by the catalyst-platform chart and is
	// independent of BOTH ClusterMesh and the cutover chart that produces the
	// kubeconfig bridge, so it is decidable in exactly the window the others
	// are not. Empty (legacy / Catalyst-Zero) → the ClusterMesh witness alone
	// decides, exactly as before.
	ConfiguredRegions string

	// RegionClientBuilder builds a client from a secondary region's
	// kubeconfig bytes. Nil in production (a real REST client is built);
	// tests inject fakes so the fan-out is exercised without an apiserver.
	RegionClientBuilder func(kubeconfig []byte) (client.Client, error)

	// regionClients memoizes the per-region clients between reconciles,
	// keyed on the bridge Secret's resourceVersion. Lazily allocated.
	regionClients *regionClientCache

	// Offer is the committed offer an Organization's plan-quota is sized by
	// (offer_source.go, BSS-103). SetupWithManager sets the informer of
	// catalyst-system/commerce-offer when it is nil; nil in a test reads the
	// default offer.
	Offer OfferSource
}

// httpDoer is the narrow HTTP seam the pool-DNS writer needs — *http.Client
// satisfies it; tests inject a stub pointed at an httptest server.
type httpDoer interface {
	Do(req *http.Request) (*http.Response, error)
}

// SetupWithManager registers the reconciler with the controller-runtime
// manager. The manager's scheme must already have orgapi registered. Besides
// the Organization itself it watches the HelmReleases labelled with an
// Organization and the console Gateway (organization_watches.go, CTL-420), the
// Certificates labelled with an Organization (CTL-204) and the retired source
// flux-system/org-tenants (CTL-208), and the committed offer
// catalyst-system/commerce-offer, whose change enqueues every Organization
// (offer_source.go, BSS-103). So does a change of the image registry in
// flux-system/sovereign-variables (image_registry.go) and one of the DNS items
// (tenant_dns_items.go, CTL-824), and a change of an Organization's agent
// workers enqueues that Organization (agent_workers_watch.go). Beside a second
// region so does a change of the copies the platform adds to its databases
// (platform_standbys_watch.go, SVC-672). A change of the firewall in front of
// the console Gateway enqueues the Organizations behind it
// (tenant_console_move.go).
//
// The Organization's space on the agent platform of kit slot 86 (AIP-204) is
// not written here but by AgentSpaceReconciler in a Pod of its own
// (agent_space_reconciler.go), so this reconciler starts and an Organization
// is created whether that platform is installed, Ready or switched off.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	b, err := r.watchCommittedOffer(mgr, r.withDependencyWatches(ctrl.NewControllerManagedBy(mgr).
		For(&orgapi.Organization{})))
	if err != nil {
		return err
	}
	if b, err = r.watchImageRegistry(mgr, b); err != nil {
		return err
	}
	if b, err = r.watchDNSItems(mgr, b); err != nil {
		return err
	}
	if r.Regions.Len() > 1 { // only then does the platform add copies
		b = b.WatchesRawSource(r.databasesSource(mgr.GetCache()))
	}
	if err := r.addConsoleFollower(mgr); err != nil {
		return err
	}
	r.agentPlatform = newPlatformSeen()
	r.consoleFront = newPlatformSeen()
	return b.WatchesRawSource(r.agentWorkersSource(mgr.GetCache())).
		WatchesRawSource(r.consoleFrontSource(mgr.GetCache())).Complete(r)
}

// Reconcile is the controller-runtime entry point. It is called for
// every event on Organization CRs.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := r.Log.WithValues("organization", req.Name)
	log.Info("reconcile")

	var org orgapi.Organization
	if err := r.Get(ctx, req.NamespacedName, &org); err != nil {
		if apierrors.IsNotFound(err) {
			// CR was deleted — nothing to do here. The iac-bootstrap
			// finalizer runs in the deletion-timestamp branch below;
			// by the time the CR has fully tombstoned the finalizer
			// has already been removed.
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("get organization: %w", err)
	}

	// Deletion path (G117 W2.C3): if the CR has been marked for
	// deletion AND still carries the iac-bootstrap finalizer, run
	// iacbootstrap.Teardown then drop the finalizer so the CR can
	// tombstone. Per the K8s finalizer pattern, returning early here
	// before the Keycloak/Gitea ensure steps prevents recreating
	// artifacts we're about to delete.
	if !org.DeletionTimestamp.IsZero() {
		// Record the end of the Organization before any finalizer goes: after
		// the last one nobody knows of it any more. Only the API server is
		// asked, never the bus, so a bus that is away does not hold the
		// Organization.
		if err := r.recordEnd(ctx, &org); err != nil {
			return ctrl.Result{}, err
		}

		// The people of the Organization leave the Git server and its work
		// repository goes, in every region, before anything that may wait
		// (ACC-639). A fault holds no other teardown: the finalizer stays, so
		// the name is not free before this has succeeded.
		var gitErr error
		if containsFinalizer(org.Finalizers, GitMembersFinalizer) {
			if gitErr = r.closeGitOrganization(ctx, org.Name); gitErr != nil {
				log.Error(gitErr, "git-members teardown")
			} else if _, err := r.writeFinalizers(ctx, &org, removeGitMembersFinalizer); err != nil {
				return ctrl.Result{}, fmt.Errorf("remove git-members finalizer: %w", err)
			} else if len(org.Finalizers) == 0 {
				return ctrl.Result{}, nil // it was the last one: the object is gone
			}
		}

		// Per-Org vCluster Flux teardown (PR #3700 §4.3). The Flux CR pair
		// carries NO ownerRef (cross-namespace GC trap), so the GC won't
		// reap it — delete explicitly. Best-effort + absent-as-success +
		// no-op when GiteaInClusterURL is unset. Run first so Flux stops
		// reconciling (and prune:true GCs the vCluster) before the other
		// teardowns remove the Gitea Org / Keycloak realm.
		if err := r.teardownPerOrgFlux(ctx, &org); err != nil {
			// A wait for Flux sets one timer, at its deadline: the
			// HelmRelease watch (organizationsForHelmRelease) wakes the
			// Organization when its Keycloak release or its agent runtime's
			// is deleted, the WorkerPool watch (organizationsForWorkerPool)
			// when its agent workers are. Any other error is retried in 30 s.
			after := 30 * time.Second
			var wait *fluxPruneWait
			if errors.As(err, &wait) {
				log.Info("per-org-flux teardown waits for Flux", "for", wait.msg)
				r.noteTeardown(ctx, &org, wait.reason, wait.msg)
				after = max(time.Until(wait.deadline), time.Second)
			} else {
				log.Error(err, "per-org-flux teardown")
			}
			return ctrl.Result{RequeueAfter: after}, nil
		}
		// Per-Org tenant-networking teardown (#4459). The console Gateway
		// listener pair, the per-Org wildcard Certificate (+ its TLS Secret),
		// the per-Org console HTTPRoute, and the Organization-name
		// A-records the up-path created all live OUTSIDE the Flux-pruned
		// `<slug>` namespace (the listener is on the SHARED console Gateway in
		// kube-system; the Certificate is in kube-system; the HTTPRoute is in
		// catalyst-system; the DNS records are off-cluster) and carry NO
		// ownerRef the GC follows — so without an explicit teardown they leak
		// on every Org delete (dead listeners ACCUMULATE on the shared
		// Gateway; a stale A-record points a re-prov at a dead console IP).
		// Gated on the same engaged-feature signal as the up-path (a pool
		// parentDomain), best-effort + absent-as-success, so a re-reconcile is
		// idempotent. Run before dropping the finalizers so the CR still holds
		// while we clean up.
		if err := r.teardownTenantNetworking(ctx, &org); err != nil {
			log.Error(err, "tenant-networking teardown")
			return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
		}
		// Drop the tenant-networking finalizer once its cascade has run. This
		// finalizer is what GUARANTEES the cascade fires (it holds the CR even
		// when iac-bootstrap + per-Org-realm are unwired); removing it lets the
		// CR proceed toward tombstone once its artifacts are gone.
		if containsFinalizer(org.Finalizers, TenantNetworkingFinalizer) {
			changed, uerr := r.writeFinalizers(ctx, &org, removeTenantNetworkingFinalizer)
			if uerr != nil {
				return ctrl.Result{}, fmt.Errorf("remove tenant-networking finalizer: %w", uerr)
			}
			if changed {
				// The patch changed resourceVersion; requeue so the next reconcile
				// operates on the latest copy before touching the other finalizers.
				return ctrl.Result{Requeue: true}, nil
			}
		}
		if containsFinalizer(org.Finalizers, IacBootstrapFinalizer) {
			if err := r.teardownIacBootstrap(ctx, &org); err != nil {
				log.Error(err, "iac-bootstrap teardown")
				return ctrl.Result{RequeueAfter: r.iacTeardownRequeue(&org)}, nil
			}
			changed, uerr := r.writeFinalizers(ctx, &org, removeIacBootstrapFinalizer)
			if uerr != nil {
				return ctrl.Result{}, fmt.Errorf("remove finalizer: %w", uerr)
			}
			if changed {
				// The patch changed resourceVersion; requeue so the next
				// reconcile operates on the latest copy before dropping
				// the per-Org-realm finalizer.
				return ctrl.Result{Requeue: true}, nil
			}
		}
		// Per-Org realm teardown (#3084 Part 2): delete the realm AFTER
		// the iac-bootstrap teardown so the auth boundary is the last
		// artifact removed. DeleteRealm is absent-as-success. The finalizer
		// decides, not PerOrgRealmEnabled (teardownPerOrgRealm).
		if containsFinalizer(org.Finalizers, PerOrgRealmFinalizer) {
			if err := r.teardownPerOrgRealm(ctx, &org); err != nil {
				log.Error(err, "per-org-realm teardown")
				r.noteTeardown(ctx, &org, "WaitingForRealm",
					"the Organization's sign-in realm with its people's accounts is not removed yet: "+err.Error())
				return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
			}
			if _, uerr := r.writeFinalizers(ctx, &org, removePerOrgRealmFinalizer); uerr != nil {
				return ctrl.Result{}, fmt.Errorf("remove per-org-realm finalizer: %w", uerr)
			}
		}
		// The agent-space finalizer (AIP-204), last: its owner is declared by
		// the chart (AgentSpaceEnabled).
		if err := r.releaseAgentSpaceFinalizer(ctx, &org); err != nil {
			return ctrl.Result{}, err
		}
		// Only here, after the teardowns that write a wait of their own into
		// the same condition: two writers in one pass would wake each other.
		if gitErr != nil {
			r.noteTeardown(ctx, &org, GitAccessNotClosedReason, gitAccessNotClosedMessage(gitErr))
			return ctrl.Result{}, fmt.Errorf("git-members teardown: %w", gitErr)
		}
		return ctrl.Result{}, nil
	}

	// Drift check: a CR's slug field must match the resource name
	// (the CRD enforces this on admission, but a manual `kubectl
	// edit` could diverge). Surface as a Failed condition rather than
	// silently re-creating downstream artifacts under the new slug.
	if org.Spec.Slug != org.Name {
		return r.fail(ctx, &org, "SlugMetadataMismatch",
			fmt.Sprintf("spec.slug=%q != metadata.name=%q (CRs are immutable on slug after admission)",
				org.Spec.Slug, org.Name), dnsNotReached(), identityNotReached(), tlsNotReached())
	}

	// Add the iac-bootstrap finalizer on first observation so a
	// subsequent delete can trigger iacbootstrap.Teardown. Only persists
	// when wiring is present (we don't add a finalizer for a flow that
	// will never run).
	if r.IacBootstrapGitea != nil && r.IacBootstrapTokens != nil {
		changed, err := r.writeFinalizers(ctx, &org, ensureIacBootstrapFinalizer)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("add iac-bootstrap finalizer: %w", err)
		}
		if changed {
			// The patch changes resourceVersion; the next reconcile will
			// pick up the latest copy via the informer.
			return ctrl.Result{Requeue: true}, nil
		}
	}

	// Add the per-Org-realm finalizer on first observation (when the
	// feature is enabled) so a subsequent delete triggers DeleteRealm
	// (#3084 Part 2). Same requeue-after-add pattern as iac-bootstrap.
	if r.PerOrgRealmEnabled {
		changed, err := r.writeFinalizers(ctx, &org, ensurePerOrgRealmFinalizer)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("add per-org-realm finalizer: %w", err)
		}
		if changed {
			return ctrl.Result{Requeue: true}, nil
		}
	}

	// Add the tenant-networking finalizer on first observation when the Org
	// engages the tenant-networking up-path (a pool parentDomain → console TLS
	// + Gateway listener + HTTPRoute + pool DNS). This GUARANTEES the cascade
	// teardown (#4459) fires on delete even when iac-bootstrap + per-Org-realm
	// are unwired — those would otherwise be the only finalizers holding the CR
	// long enough for the deletion branch to run. Same requeue-after-add pattern.
	if orgEngagesTenantNetworking(&org) {
		changed, err := r.writeFinalizers(ctx, &org, ensureTenantNetworkingFinalizer)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("add tenant-networking finalizer: %w", err)
		}
		if changed {
			return ctrl.Result{Requeue: true}, nil
		}
	}

	// Every Organization gets people and a work repository at the Git server,
	// so every one holds this finalizer before either exists. The patch renews
	// org in place; the pass goes on with it.
	if _, err := r.writeFinalizers(ctx, &org, ensureGitMembersFinalizer); err != nil {
		return ctrl.Result{}, fmt.Errorf("add git-members finalizer: %w", err)
	}

	// ── Console-serving FIRST (issue #4999) ─────────────────────────────
	// The per-Org customer console (console.<slug>.<parentDomain>) is HOW THE
	// OWNER SIGNS IN — zero-click /auth/org-handover → catalyst_session cookie →
	// /jobs. Per the tenant_route.go design intent it MUST come up as soon as the
	// Org has a public hostname, INDEPENDENT of every app-provisioning step below
	// (Keycloak realm, Gitea, per-Org Flux, Federation, the #4991/#4992
	// provisioning-RBAC / vcluster-mirror gap) — any of which can `r.fail(...)`.
	// Before #4999 the DNS + TLS + HTTPRoute trio ran at the END of Reconcile, so
	// an earlier fatal step aborted BEFORE the console route was ever written and
	// the customer's /auth/org-handover 503'd (one Sovereign's 2nd-Org walk-stranger-two
	// symptom: the 1st Org converged fully so its route landed, the 2nd tripped an
	// earlier step and never got a console route). Running the trio FIRST +
	// best-effort (log + requeue, never block) guarantees every funnel Org can
	// sign in even while its purchased app is still converging or has failed.
	// No-op when spec.tenantPublic.parentDomain is empty.
	//
	// The DNS step (CTL-202) runs first: the one writer of the Organization's
	// names. Every status this pass writes carries its outcome, DNSReady,
	// also the status of a step below that fails.
	dnsCond, dnsDegraded := r.dnsStep(ctx, &org)
	// The identity step (CTL-203) runs after the DNS step that writes the
	// console host: the one writer of the Organization's console callback on
	// the client of the Sovereign realm. Every status this pass writes carries
	// its outcome, IdentityReady.
	idCond, idDegraded := r.identityStep(ctx, &org)
	// The TLS step (CTL-204) runs after the identity step: the one writer of the
	// Organization's certificate, of the copies of its Secret and of its
	// listeners, in every region. Every status this pass writes carries its
	// outcome, TLSReady, read from the Certificate's own conditions.
	tlsCond, tlsDegraded := r.tlsStep(ctx, &org)
	// A failed issuance is asked for again within minutes (NET-632); the time
	// until it is due bounds the requeue of this pass. It comes before the
	// withdrawal below, which writes this TLSReady.
	tlsCond, tlsRepeatIn := r.repeatFailedIssuance(ctx, &org, tlsCond)
	// The console Gateway may be on its way behind its firewall or back
	// (NET-629): the listeners follow it. A pending move is woken by the
	// firewall object (tenant_console_move.go) and comes back once its time to
	// load is over.
	tlsRepeatIn = sooner(tlsRepeatIn, r.moveConsoleListeners(ctx, &org))
	// The console route. An Organization with a pool host says whether the route
	// is in place, ConsoleRouteReady, in the status of a pass that succeeds or
	// fails. A hold and a pass that ends in an error keep the live status: a True
	// of TLSReady or ConsoleRouteReady that this pass did not find is withdrawn
	// here, before any of them.
	routeConds, routeDegraded := r.reconcileConsoleServing(ctx, &org)
	if err := r.withdrawServing(ctx, &org, append([]orgapi.Condition{tlsCond}, routeConds...)); err != nil {
		return ctrl.Result{}, err
	}
	// What was last read of the Organization's own realm: the live status until
	// step 1b has run, that step's result from then on. A step that fails says
	// nothing about the realm, so its status carries this. The applications take
	// their sign-in values from it and would lose them with an empty one.
	realmStatus := org.Status.PerOrgRealm
	fail := func(reason, message string, more ...orgapi.Condition) (ctrl.Result, error) {
		conds := append([]orgapi.Condition{dnsCond, idCond, tlsCond}, routeConds...)
		st := r.failed(&org, reason, message, append(conds, more...)...)
		st.PerOrgRealm = realmStatus
		res, err := r.failWith(ctx, &org, reason, st)
		return requeueWithin(res, tlsRepeatIn), err
	}
	consoleServingDegraded := routeDegraded || dnsDegraded || idDegraded || tlsDegraded

	// 1. Keycloak group (in the Sovereign realm).
	kcAttrs := map[string][]string{
		"org":  {org.Spec.Slug},
		"tier": {org.Spec.Tier},
	}
	kcID, kcPath, kcRealm, groupErr := r.Keycloak.EnsureGroup(ctx, "/"+org.Spec.Slug, kcAttrs)
	groupReason := "KeycloakGroupFailed"
	if groupErr == nil {
		// Its members are the owner roster: the `groups` claim of a sign-in
		// carries the group's name, and the workspace's gate admits by it.
		groupReason = "KeycloakGroupMembersFailed"
		groupErr = r.Keycloak.EnsureGroupMembers(ctx, kcID, ownerEmails(&org))
	}

	// 1b. The Organization's own realm (ADR-0069), after the members above:
	// EnsureGroupMembers has created every person of the roster in the
	// Sovereign realm, whose verified address the realm's sign-in links to.
	// Applications sign in with the realm, so a failure fails the reconcile,
	// which is tried again. Switched off, it returns State=Disabled, ok=true.
	//
	// It runs also after a refusal above, which is reported behind it: the
	// refusal of one owner must not leave an account to somebody who was taken
	// off the roster.
	var realmOK bool
	realmStatus, realmOK = r.reconcilePerOrgRealm(ctx, &org, rosterAfter(realmMembers(&org), groupErr))
	// The people at the Git server, for the same reason: this pass ends below.
	var gitMembersConds []orgapi.Condition
	if groupErr != nil || !realmOK {
		gitMembersConds = r.gitMembersOfAFailedPass(ctx, &org, kcID, groupErr)
	}
	if groupErr != nil && realmOK {
		return fail(groupReason, groupErr.Error(), gitMembersConds...)
	}
	if !realmOK {
		reason, message := "PerOrgRealmFailed", realmStatus.LastError
		if groupErr != nil {
			reason = groupReason
			message = groupErr.Error() + "; the Organization's own realm: " + message
		}
		// realmStatus keeps a realm Ready that was read so before and could not
		// be looked at now; the condition says that this look failed, and why.
		return fail(reason, message, append(gitMembersConds, realmFailedCondition(realmStatus))...)
	}

	// 1c. The realm profile the Organization's registration asks for
	// (RealmProfileAnnotation): this controller is the one writer of the
	// realm's realm-level settings, and applies the profile on every
	// reconcile so drift is corrected. No annotation, no step and no
	// condition.
	profileCond, profileAsked, profileFailure := r.reconcileRealmProfile(ctx, &org, realmStatus.RealmName)
	if profileFailure != "" {
		return fail("RealmProfileFailed", profileFailure)
	}

	// 2. Gitea Org.
	gOrg, err := r.GiteaClient.EnsureOrg(ctx,
		org.Spec.Slug,
		org.Spec.DisplayName,
		fmt.Sprintf("Catalyst Organization %s on Sovereign %s",
			org.Spec.Slug, org.Spec.SovereignRef),
		"private")
	if err != nil {
		return fail("GiteaOrgFailed", err.Error())
	}

	// 3. vCluster HelmRelease in the per-Org Gitea repo. The repo is
	// the Org-level "shared-blueprints" repo per NAMING §11.2 — every
	// Org has at least one repo where Catalyst manifests land. We
	// auto-create it if absent.
	const repoName = "catalyst-tenant"
	if _, err := r.GiteaClient.EnsureRepo(ctx,
		gOrg.Username, repoName,
		"vCluster + tenant manifests reconciled by Flux on the host cluster",
		true); err != nil {
		return fail("GiteaRepoFailed", err.Error())
	}

	// The overage mode + grow ceiling the customer chose at order time
	// (spec.commerce, founder model 2026-10-10) size the ResourceQuota limits;
	// absent → capped, the headline.
	overageMode, growCPU, growMem, growDisk := overageInputs(org.Spec.Commerce)
	// The BSS spend-limit stop (spec.overageStoppedUntil): while in force a
	// grow Organization renders capped; the reconcile requeues at the
	// instant it lifts (see the return below) so grow comes back at the
	// period start on its own.
	now := time.Now()
	if r.Now != nil {
		now = r.Now()
	}
	stoppedUntil, stopLifts := overageStop(org.Spec, now)
	if _, effMode, _ := gitops.EffectivePlan(gitops.PlanForOrganization(org.Spec.Kind, org.Spec.PlanSlug), overageMode); effMode != gitops.OverageModeGrow {
		stoppedUntil, stopLifts = "", 0
	}
	// #7067 — the classless platform credit: plan-quota is always scoped
	// NotIn the platform class; the platform pods admitted before the class
	// existed are credited back onto its hard cap until they are replaced
	// (platform_scope_gate.go). Unlistable pods never shrink the cap. The
	// same pod list names the retiring releases still running, whose rows
	// platform-quota keeps until they are gone (platform_scope.go, retiring).
	// A failed read never shrinks a quota: a pod list that fails other than
	// by the withheld Role, or a live quota read that fails other than by a
	// real 404, writes nothing in this pass (what Git holds stays) and is
	// returned so the work queue retries with its back-off.
	credit, retiringLive, creditKnown, creditWhy, err := r.classlessPlatformCredit(ctx, org.Spec.Slug)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("classless platform credit unknown, nothing written: %w", err)
	}
	var liveHard, livePlatformHard map[string]string
	if !creditKnown {
		if liveHard, err = r.livePlanQuotaHard(ctx, org.Spec.Slug); err != nil {
			return ctrl.Result{}, fmt.Errorf("live plan-quota unknown, nothing written: %w", err)
		}
		if livePlatformHard, err = r.livePlatformQuotaHard(ctx, org.Spec.Slug); err != nil {
			return ctrl.Result{}, fmt.Errorf("live platform-quota unknown, nothing written: %w", err)
		}
		r.Log.Info("classless platform credit unknown; plan-quota hard held at its safe bound", "org", org.Spec.Slug, "reason", creditWhy)
	} else if credit.Pods > 0 {
		r.Log.Info("classless platform credit on plan-quota", "org", org.Spec.Slug, "credit", credit.String())
	}
	// SVC-672 — the copies the platform adds to the websites' databases.
	var standbys resource.Quantity
	standbysKnown := true
	var liveStorageHard map[string]string
	if r.Regions.Len() > 1 {
		standbys, standbysKnown, liveStorageHard, err = r.platformStandbyStorage(ctx, org.Spec.Slug)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("storage of the added database copies unknown, nothing written: %w", err)
		}
	}
	if len(retiringLive) > 0 {
		r.Log.Info("retiring releases still running; platform-quota keeps their rows", "org", org.Spec.Slug, "releases", retiringLive)
	}
	// NET-171 — the fence's exception org-fence-authz follows the
	// Organization's declared state: it is rendered while
	// spec.tenantPublic.passthroughHosts holds the open-banking label, and
	// removed when it no longer does. No pod is read: the policy itself admits
	// the sign-in service only to pods labelled
	// fingate.openova.io/listener=authz, so it opens nothing while none runs.
	authzListener := gitops.DeclaresAuthzListener(org.Spec.TenantPublic.PassthroughHosts)
	tenantInputs, err := r.orgTenantInputs(ctx, &org)
	if errors.Is(err, errRetiredSourceLive) {
		return fail(retiredSourceHoldReason, err.Error())
	}
	if errors.Is(err, errKitKeycloakUnknown) {
		return fail(keycloakVersionHoldReason, err.Error())
	}
	if err != nil {
		return fail("ManifestRenderFailed", err.Error())
	}
	var ownSignInCond *orgapi.Condition
	if tenantInputs != nil {
		tenantInputs.Form = gitops.OrgSignInForm(*tenantInputs, r.OpenBaoListenerStage)
		cond, wait, err := r.ownSignIn(ctx, &org, tenantInputs.Form)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("nothing written: %w", err)
		}
		tenantInputs.KeepSignIn, ownSignInCond = wait, &cond
	}
	// BSS-103 — the plan-quota is sized by the committed offer. An offer that
	// cannot be known writes nothing: what Git holds stays until it is known,
	// and so does what the status says — only Ready turns False.
	committed, err := r.currentOffer()
	if err != nil {
		msg := "the committed offer is unknown, nothing written: " + err.Error()
		return r.holdStatus(ctx, &org, statusCondition("Ready", "OfferUnknown", msg))
	}
	// The same rule for the registry: written from a guess, the origin's host
	// would go back into Git after the cutover. A document that has not been
	// read yet, or that is missing after the switch, is no state of the
	// Organization: the status stays and the queue retries.
	imageRegistry, err := r.vclusterImageRegistry()
	if upstreamwatch.Passes(err) {
		return ctrl.Result{}, fmt.Errorf("the image registry is not known yet, nothing written: %w", err)
	}
	if err != nil {
		msg := "the image registry is unknown, nothing written: " + err.Error()
		return r.holdStatus(ctx, &org, statusCondition("Ready", registryHoldReason, msg))
	}
	// The agent runtime in the version the installation itself runs. An absent
	// agent platform holds nothing back: the condition says so (runtime.cond).
	// A read that failed is not an absent one: nothing is written, and the work
	// queue retries.
	runtime, err := r.readAgentRuntime(ctx, org.GetAnnotations()[orgruntime.OrganizationIDAnnotation])
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("agent runtime version unknown, nothing written: %w", err)
	}
	console, _ := orgConsoleTLSNamesForOrg(&org)
	manifests, err := gitops.Render(gitops.Inputs{
		ConsoleCertificate:          console.CertName,
		ConsoleCertificateNamespace: r.consoleTLSCertNamespace(),

		Offer:                     committed,
		OrgTenant:                 tenantInputs,
		AgentRuntime:              runtime.inputs,
		ClasslessPlatformCredit:   credit,
		CreditUnknown:             !creditKnown,
		LivePlanQuotaHard:         liveHard,
		RetiringReleases:          retiringLive,
		LivePlatformQuotaHard:     livePlatformHard,
		ControllerServiceAccount:  r.ControllerServiceAccount,
		ControllerNamespace:       r.ControllerNamespace,
		Slug:                      org.Spec.Slug,
		DisplayName:               org.Spec.DisplayName,
		Tier:                      org.Spec.Tier,
		OrgKind:                   org.Spec.Kind,
		PlanSlug:                  gitops.PlanForOrganizationIn(committed, org.Spec.Kind, org.Spec.PlanSlug),
		OverageMode:               overageMode,
		GrowCeilingCPU:            growCPU,
		GrowCeilingMemory:         growMem,
		GrowCeilingDisk:           growDisk,
		OverageStoppedUntil:       stoppedUntil,
		SovereignFQDN:             org.Spec.SovereignRef,
		HostCluster:               r.HostCluster,
		VClusterChartVersion:      r.VClusterChartVersion,
		VClusterHelmRepoName:      r.VClusterHelmRepoName,
		VClusterHelmRepoNamespace: r.VClusterHelmRepoNamespace,
		VClusterImageRegistry:     imageRegistry,
		OrgFenceAllowNamespaces:   r.OrgFenceAllowNamespaces,
		AuthzListener:             authzListener,
		AgentPodModelProvider:     org.Spec.AgentPodModelProvider,
		PairedRegions:             r.Regions.Len() > 1,
		PlatformStandbys:          standbys,
		StandbysUnknown:           !standbysKnown,
		LivePlanStorageHard:       liveStorageHard,
		OpenBaoAddr:               r.OpenBaoAddr,
		OpenBaoListenerStage:      r.OpenBaoListenerStage,
	})
	// A plan slug that is not a label value — the Organization's own, or a
	// package of the offer the controller chose — fails closed: nothing is
	// written and the status names the slug; the rest of it stays.
	var badPlan *gitops.InvalidPlanLabelError
	if errors.As(err, &badPlan) {
		msg := err.Error() + "; nothing written"
		return r.holdStatus(ctx, &org,
			statusCondition("Ready", "InvalidPlanSlug", msg),
			statusCondition("PlanKnown", "InvalidPlanSlug", msg))
	}
	if err != nil {
		return fail("ManifestRenderFailed", err.Error())
	}

	branch := r.Branch
	if branch == "" {
		branch = "main"
	}
	// The manifests are committed in one commit per scope: the intent
	// placeholder with org-intent, every other file with org-rendered.
	var renderedFiles, intentFiles []gitwrite.FileChange
	retired := gitops.RetiredHostAppsDocs(manifests) // NET-171, SEC-627: deleted in both trees and unindexed in this commit
	var listedRetired []string                       // the retired docs the shared index still lists: only these are deleted
	paths := make([]string, 0, len(manifests))
	for path := range manifests {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	for _, path := range paths {
		data := manifests[path]
		var ifMatch string
		// #4384 — the funnel/day-2 cart install commits the customer's
		// purchased Applications into THIS repo's `vcluster/apps/` tree and
		// read-modify-writes `vcluster/apps/kustomization.yaml` to enumerate
		// them (alongside the NP boundary baseline). If the controller
		// kept overwriting that index with its baseline-only list on every
		// reconcile, it would CLOBBER the funnel's app entries → Flux's
		// `kustomize build ./vcluster/apps` would drop the customer's apps and
		// the wordpress HelmRelease would never land.
		//
		// #4993 — `vcluster/host-apps/kustomization.yaml` has the same
		// contract: the funnel merges the host-native per-app HTTPRoutes
		// (app-<x>-hostroute.yaml, the durable fix for the vcluster-tier 404,
		// since loft vcluster 0.33.4 syncs no httproutes) into that index
		// alongside the CNP + provisioning-rbac baseline.
		//
		// #5104 — both indexes are RECONCILING MERGE-WRITES now, not the former
		// seed-only skip. Pure seed-only left the #4992 vcluster target-ns
		// `namespace.yaml` structurally dead for every vcluster-tier funnel
		// Org: the funnel committed its merged index FIRST (without
		// namespace.yaml — its merge didn't know the doc), the controller then
		// saw the index present and never re-added its baseline entry, while
		// still committing the (now orphaned) namespace.yaml file on every
		// reconcile → Flux wedged permanently on `namespaces "<slug>" not
		// found` and the purchased app never deployed (one Sovereign, 2/2 Orgs). The
		// merge unions the controller's rendered baseline INTO the existing
		// index, NEVER pruning funnel entries, strips #4567-class stale
		// entries (a CNP listed in apps/), and skips the write when the
		// resource set is already complete — steady state stays write-free and
		// already-wedged Orgs self-heal on their next reconcile.
		if path == "vcluster/apps/kustomization.yaml" ||
			path == "vcluster/host-apps/kustomization.yaml" {
			// The merge is computed from this read, so the write is
			// compare-and-swapped on it (#5305).
			existing, gerr := r.GiteaClient.GetFile(ctx, gOrg.Username, repoName, branch, path)
			switch {
			case gerr == nil:
				ifMatch = existing.SHA
				existingBytes, derr := existing.Decoded()
				if derr != nil {
					return fail("GitopsWriteFailed",
						fmt.Sprintf("decode %s: %s", path, derr))
				}
				if path == gitops.SharedHostAppsDir+"/kustomization.yaml" {
					for _, doc := range retired {
						if gitops.IndexLists(string(existingBytes), doc) {
							listedRetired = append(listedRetired, doc)
						}
					}
				}
				merge := func(o, c string) (string, bool) { return gitops.MergeHostAppsIndexWithout(o, c, retired) }
				if path == "vcluster/apps/kustomization.yaml" {
					merge = gitops.MergeAppsKustomizationIndex
				}
				merged, changed := merge(string(existingBytes), string(data))
				if !changed {
					// Index already carries every baseline entry (and nothing
					// to strip) — leave the funnel-authored bytes untouched.
					continue
				}
				data = []byte(merged)
			case errors.Is(gerr, gitea.ErrFileNotFound):
				// Genuinely absent → fall through to seed the rendered index.
				ifMatch = gitwrite.AbsentSHA
			default:
				return fail("GitopsWriteFailed",
					fmt.Sprintf("probe %s: %s", path, gerr))
			}
		}
		f := gitwrite.FileChange{Path: path, Op: gitwrite.OpUpsert, Content: data, IfMatch: ifMatch}
		if strings.HasPrefix(path, gitops.IntentDir+"/") {
			intentFiles = append(intentFiles, f)
		} else {
			renderedFiles = append(renderedFiles, f)
		}
	}
	// The deletes and the index edit that drops the entry go in ONE commit, so
	// the shared index lists a retired doc exactly while its files exist: a
	// steady state without the doc reads no file of it.
	for _, doc := range listedRetired {
		renderedFiles = append(renderedFiles, gitwrite.FileChange{Path: gitops.SharedHostAppsDir + "/" + doc, Op: gitwrite.OpDelete},
			gitwrite.FileChange{Path: gitops.RegionBaselineHostAppsDir + "/" + doc, Op: gitwrite.OpDelete})
	}
	if r.GitWriter == nil {
		return fail("GitopsWriteFailed", "no commit library configured (GitWriter)")
	}
	for _, c := range []struct {
		scope gitwrite.Scope
		files []gitwrite.FileChange
	}{
		{gitwrite.OrgRendered(), renderedFiles},
		{gitwrite.OrgIntent(org.Spec.Slug), intentFiles},
	} {
		if len(c.files) == 0 {
			continue
		}
		if _, err := r.GitWriter.Commit(ctx, gitwrite.Change{
			Scope:    c.scope,
			Repo:     gitwrite.Repo{Owner: gOrg.Username, Name: repoName, Branch: branch},
			Files:    c.files,
			Summary:  gitwrite.Summary("organization-controller: reconcile the tenant repository of " + org.Spec.Slug),
			ChangeID: gitwrite.NewChangeID(),
			Via:      gitwrite.ViaController,
		}); err != nil {
			// #5305 — a concurrent writer (the funnel cart-install, the
			// authoritative read-modify-write owner of the shared
			// `vcluster/apps/kustomization.yaml` index) landed a commit on the
			// SAME branch HEAD between our read and our write, so this commit lost
			// the compare-and-swap. That is the funnel CONVERGING — the desired end
			// state — not a controller error. Failing the whole reconcile here
			// re-ran the ENTIRE write burst on the requeue, re-perturbing the
			// branch HEAD and starving the funnel's finite compare-and-swap budget
			// (the purchased app never landed on one Sovereign). Soft-skip the lost CAS: the
			// next reconcile re-verifies (by which point the funnel's index is
			// visible and the merge is a byte-equal no-op). A genuine write failure
			// (auth, malformed manifest, repo gone) still fails the reconcile.
			if isConcurrentWriterCASLoss(err) {
				log.Info("per-Org repo write lost the compare-and-swap to a concurrent funnel commit — soft-skipping so the funnel (the shared-index owner) converges instead of being re-bursted over (#5305)",
					"organization", org.Spec.Slug, "scope", c.scope.Name)
				continue
			}
			return fail("GitopsWriteFailed",
				fmt.Sprintf("commit %s files: %s", c.scope.Name, err))
		}
	}

	// 3b. Per-Org vCluster Flux loop (PR #3700 §4.3 — the deferred half of
	// #3687). Find-or-create the host-cluster Flux GitRepository +
	// Kustomization that reconcile the per-Org `catalyst-tenant` repo's
	// ./vcluster tree onto the host cluster — so the vCluster HelmRelease we
	// just PUT to Gitea is actually APPLIED, not left as orphaned bytes.
	// Without this, vclusterReadiness() reports phase=Pending forever (no
	// Flux source watches the repo). Non-fatal: a Flux-CR write failure is
	// requeued (the manifest already landed in Gitea) rather than failing
	// the whole Org reconcile. Skipped (no-op) when GiteaInClusterURL is
	// unset — see per_org_flux.go.
	if err := r.reconcilePerOrgFlux(ctx, &org); err != nil {
		return fail("PerOrgFluxFailed", err.Error())
	}

	// 4. The access of each owner: a cluster-scoped UserAccess
	// (ownerGrantName) and the RoleBinding made from it. catalyst-api commits
	// the UserAccess to Git in the commit of the Organization and keeps it
	// current from the owner list (package intent of the API,
	// CommitOwnerGrants); Flux applies it; the useraccess-controller makes the
	// RoleBinding. The controller only reads both: a missing one, or one that
	// names another person or role, sets OwnerGrantsReady to False, and the
	// reconcile goes on to federation and status; a change of either enqueues
	// the Organization (organization_watches.go). It writes no UserAccess: the
	// lock of stage access refuses such a write at deny.
	grantsCond := r.ownerGrantsCondition(ctx, &org)

	// 4a. The people of the Organization at the Git server and their work
	// repository (git_members.go). A fault here is one person's or the Git
	// server's: it is reported and tried again after the status is written,
	// and the other steps go on.
	gitMembersCond, gitMembersWaiting, gitMembersErr := r.gitMembersCondition(ctx, &org, kcID, gOrg.Username)

	// 5. Federation IdP wire-up (slice F2). When
	// `spec.identity.federationProvider` is set, reconcile the per-Org
	// Keycloak IdP + claim mappers into the Sovereign realm. When empty,
	// best-effort delete any stray IdP for the Org's deterministic
	// alias (handles the "Org dropped federation" path).
	idpCond, mappersCond, fedErr := r.reconcileFederation(ctx, &org)
	if fedErr != nil {
		return fail(idpCond.Reason, fedErr.Error())
	}

	// 5a/5b. Console-serving trio (pool DNS + console TLS + console HTTPRoute)
	// moved to the TOP of Reconcile — see reconcileConsoleServing / the
	// `consoleServingDegraded` call above (issue #4999). Landing it here (after
	// the vCluster/Gitea/Flux/Federation steps that can `r.fail(...)`) meant a
	// funnel Org that tripped any earlier step never got a console route → the
	// owner's /auth/org-handover 503'd. It now runs first + best-effort so the
	// customer can always sign in; a transient failure is folded into the
	// end-of-Reconcile requeue via consoleServingDegraded.

	// 5c. Per-Org robot bootstrap (G117.3 / W2.C3). Ensures the Gitea
	// Org, the `<slug>-iac-bot` robot user and the OpenBao-backed robot
	// token; no `iac` repository since ADR-0021 (CTL-250).
	// Idempotent: a steady-state Org produces zero Gitea
	// writes. Failure is non-fatal for the Org's other outputs — we
	// surface the lastError on status.iacBootstrap and rely on the
	// 30s requeue (Ready failure path) to retry.
	iacStatus := r.reconcileIacBootstrap(ctx, &org)
	if iacStatus.State == "Failed" {
		log.Error(errors.New("iac-bootstrap"), iacStatus.LastError,
			"organization", org.Name)
	}

	// 6. Status update. #3687 (fold #3669): the vCluster phase + the
	// Ready condition derive from a LIVE readback of the vCluster
	// HelmRelease the controller wrote (+ the per-Org Namespace), NOT
	// from "I PUT the file." The old code hardcoded Phase=Provisioning
	// and Ready=True the instant the Gitea PutFile returned — reporting a
	// green Org over orphaned bytes when no Flux source watched the repo.
	// Now Ready=True requires the HR to actually be Ready AND the
	// namespace to exist; until then it sits False with a reason naming
	// what is pending, and the reconcile requeues so the status converges
	// as Flux brings the vCluster up.
	//
	// Every Organization, on every plan, authors a vCluster HelmRelease
	// (gitops.Render — one boundary primitive, founder 2026-09-10), so the
	// readback waits on that HR for every Organization. The #4339 host-tier
	// short-circuit that let a free/S Org go Ready off its bare namespace
	// went with the tier gate it keyed off.
	vcPhase, vcReady, vcMsg := r.vclusterReadiness(ctx, org.Spec.Slug)

	// The controller writes no Environment (CTL-182, ADR-0039): catalyst-api
	// commits the `<slug>-<envType>` Environment the application-controller
	// resolves once it sees the vCluster ready in the condition Ready below
	// (True, or False with the reason ProvisioningIncomplete), and Flux
	// applies it (products/catalyst/bootstrap/api/internal/intent/environments.go).

	// 6b. POSTCONDITION VERIFICATION (#5395). vclusterReadiness above reads back
	// exactly ONE of the artifacts this reconciler authors (the vCluster HR plus
	// the `<slug>` namespace it lives in). Everything else — the
	// plan ResourceQuota + LimitRange authored into the per-Org repo, and the
	// per-Org console Gateway listener pair — was fire-and-forget: nothing ever
	// read it back, and reconcileConsoleServing's only output (`degraded`) fed a
	// requeue and never reached status. So an Org could be missing its console
	// listener (every HTTPRoute Accepted=False NoMatchingListenerHostname → the
	// customer's console, mail, and apps all unreachable) or its purchased plan
	// cap, and STILL report phase=Ready + Ready=True on every surface. Live on
	// one Sovereign: gamma-corp, 6/6 routes unrouted, Org green.
	//
	// verifyProvisioned re-reads what the controller claims to have provisioned.
	// A proven-absent artifact holds BOTH the phase and the Ready condition back
	// — the phase matters because the console derives an Org's "Active" badge
	// from status.vcluster.phase FIRST and only falls through to the Ready
	// condition (products/catalyst/bootstrap/api/internal/handler/org_list_from_cr.go
	// orgStateFromCR), so downgrading the condition alone would have left the
	// operator-visible state green.
	//
	// Deliberately NOT a retry: a retry would keep re-appending the listener
	// while the Org still read Active, so a permanent failure would stay
	// invisible. Naming the missing artifact is the fix; the requeue below is
	// the self-heal that follows from it — and because a non-empty result keeps
	// the requeue alive, this also closes the drift hole where a Ready Org
	// (which returns ctrl.Result{}) could lose its listener to an external
	// rewrite and never re-converge. Since CTL-420 a Programmed change of the
	// console Gateway also wakes every Org that engages tenant networking.
	//
	// A missing artifact turns Ready to False with the reason
	// ProvisioningIncomplete, never to the pending reason: catalyst-api commits
	// the Org's Environment on that reason as on True, so an Org with a broken
	// console edge still gets its Environment, and a cosmetic status fix never
	// becomes a functional regression for the app-install path.
	postconditions := provisioningPostconditions{}
	if vcReady {
		postconditions = r.verifyProvisioned(ctx, &org)
		// NET-632 — a listener with no certificate resets every connection:
		// an Organization whose hosts cannot be served is not Ready.
		postconditions.addTLS(tlsCond)
		for _, u := range postconditions.Unverifiable {
			// NOT evidence of absence (RBAC not yet rolled out, apiserver blip,
			// CRD absent on a Catalyst-Zero install). Log + requeue; never
			// fabricate a red from a failed probe — one botched RBAC rollout
			// would otherwise red-flag every Org on the Sovereign at once.
			log.Info("provisioning postcondition could not be verified (not treated as missing) — requeueing",
				"organization", org.Spec.Slug, "probe", u)
		}
		if !postconditions.complete() {
			log.Info("Organization is NOT fully provisioned — holding Ready back (#5395)",
				"organization", org.Spec.Slug, "missing", postconditions.Missing)
			// The console reads Active off the phase first — hold it too.
			vcPhase = "Provisioning"
		}
	}

	readyCond := orgapi.Condition{
		Type:               "Ready",
		LastTransitionTime: metav1.NewTime(time.Now()),
	}
	switch {
	case vcReady && !postconditions.complete():
		readyCond.Status = "False"
		readyCond.Reason = "ProvisioningIncomplete"
		readyCond.Message = postconditions.message()
	case vcReady:
		readyCond.Status = "True"
		readyCond.Reason = "Reconciled"
		// #4813 (status honesty): the message names the boundary that
		// ACTUALLY backs the Org. Every Organization authors + waits on its
		// vCluster HelmRelease, so the message may claim it for every one.
		readyCond.Message = readyOrgMessage
	default:
		readyCond.Status = "False"
		// #5502 (Refs #4813): the machine-readable Reason names the artifact
		// the Org is actually waiting on — its vCluster HelmRelease, for every
		// Organization.
		readyCond.Reason = pendingBoundaryReason
		readyCond.Message = vcMsg
	}
	conds := []orgapi.Condition{
		readyCond,
		idpCond,
		mappersCond,
		iacBootstrapCondition(iacStatus),
		perOrgRealmCondition(realmStatus),
		dnsCond,
		idCond,
		tlsCond,
		planKnownCondition(committed, org.Spec.Kind, org.Spec.PlanSlug),
		grantsCond,
		gitMembersCond,
	}
	// CTL-208 — an own-domain funnel Organization says whether its domain
	// points at this Sovereign (the check the signup ran, ValidateBYOCNAME).
	if ownCond, ok := r.ownDomainValidatedCondition(ctx, &org); ok {
		conds = append(conds, ownCond)
	}
	if ownSignInCond != nil {
		conds = append(conds, *ownSignInCond)
	}
	conds = append(conds, routeConds...)
	runtimeCond, runtimeErr := r.agentRuntimeReadyCondition(ctx, org.Spec.Slug, runtime)
	conds = append(conds, runtimeCond)
	// SOV-737 - a Secret of another program stands where a copy belongs.
	copiesConds, copiesOpen := r.secretCopiesNotInPlace(ctx, org.Spec.Slug)
	conds = append(conds, copiesConds...)
	desired := orgapi.OrganizationStatus{
		VCluster: vclusterStatusFor(org.Spec.Slug, r.HostCluster, vcPhase),
		KeycloakGroup: orgapi.KeycloakGroupStatus{
			ID:    kcID,
			Path:  kcPath,
			Realm: kcRealm,
		},
		PerOrgRealm: realmStatus,
		GiteaOrg: orgapi.GiteaOrgStatus{
			Name:  gOrg.Username,
			Repos: []string{repoName, workRepoName},
		},
		IacBootstrap:       iacStatus,
		Conditions:         withSuspendedCondition(withRealmProfileCondition(conds, profileCond, profileAsked), &org),
		ObservedGeneration: org.Generation,
	}
	if err := r.patchStatus(ctx, &org, desired); err != nil {
		return ctrl.Result{}, fmt.Errorf("patch status: %w", err)
	}
	if runtimeErr != nil {
		return ctrl.Result{}, runtimeErr
	}

	log.Info("reconcile ok",
		"keycloak_group", kcID,
		"gitea_org", gOrg.Username,
		"vcluster", org.Spec.Slug,
		"vcluster_phase", vcPhase,
		"vcluster_ready", vcReady)

	// CTL-420 — the Org waits for its dependencies by WATCHING them, not by
	// asking again every 30 seconds. A Ready or observedGeneration change of a
	// HelmRelease labelled openova.io/organization=<slug> (the vCluster HR) and
	// a Programmed change of the console Gateway enqueue the Org at once
	// (organization_watches.go). The Organization watch re-triggers on spec
	// changes. A Ready Org is read again once an hour (realmResync) for its realm
	// alone: Keycloak announces no change of a realm.
	//
	// The requeue below is the safety net, ten minutes, for what no watch
	// announces: a transient failure of the console-serving trio (#4999) or of
	// the DNS, identity and TLS steps (CTL-202, CTL-203, CTL-204), a provisioning
	// postcondition that is missing or could not be verified (#5395), and the
	// console Gateways of the other regions, and a region without the registrar
	// of the Organization's applications, and an account of the realm that waits
	// for a person (RealmOpenError). It is still what
	// makes the #5395 check self-healing rather than merely diagnostic: each
	// pass re-runs reconcileConsoleServing (which re-appends a listener that was
	// never written or was rewritten away) and re-reads the boundary tree, and
	// the Org converges to Ready=True once the artifacts are genuinely there.
	// A pending owner grant sets no timer: the create of the grant Flux
	// applies enqueues the Organization (organization_watches.go).
	// A person who cannot be a member at the Git server yet (the address is
	// not verified, another account holds it) and a follower region that does
	// not answer are announced by nothing either (ACC-639), nor is the end of
	// the time a change of a sign-in counts (signInPickUp); a call that failed
	// goes to the work queue, which waits longer each time.
	if gitMembersErr != nil {
		return ctrl.Result{}, fmt.Errorf("people at the Git server: %w", gitMembersErr)
	}
	if !vcReady || consoleServingDegraded || copiesOpen || gitMembersWaiting || (tenantInputs != nil && tenantInputs.KeepSignIn) ||
		(realmStatus.State == "Ready" && realmStatus.LastError != "") ||
		!postconditions.complete() || len(postconditions.Unverifiable) > 0 {
		return requeueWithin(ctrl.Result{RequeueAfter: 10 * time.Minute}, tlsRepeatIn), nil
	}
	// #6971 - a BSS spend-limit stop in force lifts at a known instant (the
	// next billing-period start). Nothing else would wake this Org then, so
	// requeue exactly at it (plus a second, so the clock is past it) and the
	// next render returns the quota to the grow ceiling.
	//
	// Keycloak announces no change of a realm to anybody, so the realm is read
	// again after realmResync: a setting changed by hand is put back then.
	var next time.Duration
	if stopLifts > 0 {
		next = stopLifts + time.Second
	}
	if r.PerOrgRealmEnabled && (next == 0 || realmResync < next) {
		next = realmResync
	}
	return requeueWithin(ctrl.Result{RequeueAfter: next}, tlsRepeatIn), nil
}

// realmResync is how long a change made by hand in an Organization's realm can
// stand before the controller puts the desired state back.
const realmResync = time.Hour

// reconcileConsoleServing brings up the last piece of the per-Org customer
// console EDGE — the console HTTPRoute (which wires /auth/org-handover →
// catalyst-api and / → catalyst-ui), in every region — for an Org that has a
// public pool hostname (spec.tenantPublic.parentDomain). It is called FIRST in
// Reconcile (issue #4999), right after the DNS step (dnsStep, CTL-202, so the
// name resolves the moment the cert/route land), the identity step
// (identityStep, CTL-203, the console callback on the client) and the TLS step
// (tlsStep, CTL-204, the certificate and the listeners), so the owner can SIGN
// IN regardless of the app-provisioning steps' outcome. It is best-effort: a
// failure is logged and returned as degraded=true so the caller requeues, but
// NEVER aborts the reconcile — the console edge must not gate on, nor be gated
// by, the vCluster/app pipeline. It is a no-op when parentDomain is empty (the
// Org has no public hostname yet → it is reached via the Sovereign-wide
// `*.<sovFQDN>` tenant-wildcard route), so degraded stays false and there is no
// condition. Otherwise it returns the one condition ConsoleRouteReady.
func (r *Reconciler) reconcileConsoleServing(ctx context.Context, org *orgapi.Organization) (conds []orgapi.Condition, degraded bool) {
	log := r.Log.WithValues("organization", org.Name)
	_, err := r.reconcileTenantRoute(ctx, org)
	if err != nil {
		log.Error(err, "tenant console HTTPRoute reconcile (transient — requeue)")
	}
	return consoleRouteConditions(org, err), err != nil
}

// readyOrgMessage is the Organization's Ready=True condition message. It names
// the boundary that ACTUALLY backs the Org (#4813): every Organization authors
// a vCluster HelmRelease and goes Ready only once that HR is Ready, so the
// message is the same for every plan. The plan-keyed variant that named a
// "host namespace" boundary for free/S went with the tier gate (2026-09-10).
const readyOrgMessage = "vCluster HelmRelease Ready + Keycloak group + Gitea Org reconciled"

// pendingBoundaryReason is the Ready=False Reason while the boundary is not
// yet up. Reason is the machine-readable field — what `kubectl get org -o
// jsonpath`, operators and tooling filter on — so it names the artifact the
// Org is actually waiting on (#5502): its vCluster HelmRelease, for every
// Organization. The "NamespaceProvisioning" arm for free/S went with the tier
// gate (2026-09-10).
const pendingBoundaryReason = "VClusterProvisioning"

// vclusterStatusFor returns the status.vcluster block to stamp on the
// Organization: name + hostCluster + the phase vclusterReadiness derived.
// Every Organization authors a real vCluster HelmRelease, so the block is
// stamped for every one. #5489 asked that it never be stamped over an
// UNAUTHORED vCluster (the CRD printer column then showed `vCluster: Ready`
// for a namespace-only Org); with one boundary primitive that case cannot
// arise, and the phase is whatever the readback of the real HR derived.
func vclusterStatusFor(slug, hostCluster, vcPhase string) orgapi.VClusterStatus {
	return orgapi.VClusterStatus{
		Name:        slug,
		HostCluster: hostCluster,
		Phase:       vcPhase,
	}
}

// vclusterReadiness reads back the vCluster HelmRelease the controller
// authored (name "vcluster" in namespace <slug>, matching the
// gitops.vclusterTemplate) plus the per-Org Namespace, and derives the
// reported phase + a Ready bool + a human message (#3687 fold #3669).
//
// Phase ladder:
//   - "Ready"        — the HR's Ready condition is True AND the namespace
//     exists. Only here does the Org go Ready=True.
//   - "Provisioning" — the HR exists but is not yet Ready (Flux applied it,
//     the vCluster pod is still coming up), OR the HR's
//     Ready condition is explicitly False/unknown.
//   - "Pending"      — neither the HR nor the namespace is visible yet:
//     the manifest was written to Git but no Flux source
//     has applied it (the "orphaned bytes" case the old
//     code masked as Ready). Surfaced honestly so the
//     operator sees the gap instead of a false green.
//
// Keys only off slug + HostCluster (both on the CR) → generic for any
// Org/host, no per-org-name special-casing (#3687 §7d). Read failures
// other than NotFound degrade to Provisioning (transient API blips
// shouldn't flip a healthy Org to Pending) and requeue.
//
// Every Organization authors a vcluster HR (one boundary primitive, founder
// 2026-09-10), so every Organization reads back + waits on it. The #4339
// host-tier short-circuit (readiness off the bare namespace for ""/s/free)
// went with the tier gate.
func (r *Reconciler) vclusterReadiness(ctx context.Context, slug string) (phase string, ready bool, message string) {
	nsExists := false
	ns := &corev1.Namespace{}
	switch err := r.Get(ctx, types.NamespacedName{Name: slug}, ns); {
	case err == nil:
		nsExists = true
	case apierrors.IsNotFound(err):
		nsExists = false
	default:
		return "Provisioning", false,
			fmt.Sprintf("vCluster namespace readback error (transient): %s", err)
	}

	hr := &unstructured.Unstructured{}
	hr.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "helm.toolkit.fluxcd.io",
		Version: "v2",
		Kind:    "HelmRelease",
	})
	switch err := r.Get(ctx, types.NamespacedName{Namespace: slug, Name: "vcluster"}, hr); {
	case apierrors.IsNotFound(err):
		// No HR in the cluster yet. The manifest was PUT to the per-Org
		// Gitea repo and the per-Org Flux GitRepository + Kustomization
		// were created (step 3b / per_org_flux.go) — this is the transient
		// window before Flux has cloned the repo and applied ./vcluster.
		// Still surfaced honestly as Pending (not a false green) so the
		// operator sees the vCluster is not up yet; the HelmRelease watch
		// (CTL-420) walks it to Provisioning → Ready as Flux converges.
		return "Pending", false,
			"vCluster HelmRelease not yet applied by Flux (manifest authored in Gitea + per-Org Flux source created; awaiting first reconcile of ./vcluster)"
	case err != nil:
		return "Provisioning", false,
			fmt.Sprintf("vCluster HelmRelease readback error (transient): %s", err)
	}

	hrReady := helmReleaseReady(hr)
	if hrReady && nsExists {
		return "Ready", true, ""
	}
	if !nsExists {
		return "Provisioning", false,
			"vCluster HelmRelease present but the per-Org namespace is not Active yet"
	}
	return "Provisioning", false,
		"vCluster HelmRelease applied; awaiting its Ready condition (vCluster pod still coming up)"
}

// helmReleaseReady reports whether a Flux HelmRelease's `Ready` condition
// is True. Flux v2 sets status.conditions[type=Ready].status to
// "True"/"False"/"Unknown" once it has attempted a reconcile.
func helmReleaseReady(hr *unstructured.Unstructured) bool {
	conds, found, err := unstructured.NestedSlice(hr.Object, "status", "conditions")
	if err != nil || !found {
		return false
	}
	for _, ci := range conds {
		c, ok := ci.(map[string]any)
		if !ok {
			continue
		}
		t, _, _ := unstructured.NestedString(c, "type")
		if t != "Ready" {
			continue
		}
		s, _, _ := unstructured.NestedString(c, "status")
		return s == "True"
	}
	return false
}

// writeFinalizers is the one writer of the Organization's finalizers. It
// applies change to org and, when change reports a change, writes it as a
// merge patch against the copy taken before: the body holds
// metadata.finalizers and the resourceVersion of the read, never spec. A
// whole-object update would also send spec.identity, spec.tenantPublic and the
// other value structs of spec that an Organization Flux applied from Git
// lacks; the intent lock at deny refuses that as a change of desired state
// outside Git (CTL-209). The resourceVersion keeps the conflict check of the
// update it replaces: a patch on a stale copy fails and is retried.
func (r *Reconciler) writeFinalizers(ctx context.Context, org *orgapi.Organization, change func(*orgapi.Organization) bool) (bool, error) {
	return patchFinalizers(ctx, r.Client, org, change)
}

// patchFinalizers is writeFinalizers for any client: the agent-space
// reconciler (agent_space_reconciler.go) writes its finalizer the same way.
func patchFinalizers(ctx context.Context, c client.Client, org *orgapi.Organization, change func(*orgapi.Organization) bool) (bool, error) {
	unpatched := &orgapi.Organization{}
	org.DeepCopyInto(unpatched)
	if !change(org) {
		return false, nil
	}
	return true, c.Patch(ctx, org, client.MergeFromWithOptions(unpatched, client.MergeFromWithOptimisticLock{}))
}

// fail records a Failed condition + non-zero observedGeneration so the
// operator console can surface the error, followed by the conditions of the
// steps this pass already ran (DNSReady, CTL-202; IdentityReady, CTL-203;
// TLSReady, CTL-204). perOrgRealm stays as the status has it (failed).
// Returns a controller-runtime requeue so transient failures (network blips)
// self-heal.
func (r *Reconciler) fail(ctx context.Context, org *orgapi.Organization, reason, message string, ran ...orgapi.Condition) (ctrl.Result, error) {
	return r.failWith(ctx, org, reason, r.failed(org, reason, message, ran...))
}

// failed logs a failure and is the status fail writes for it. It keeps the live
// perOrgRealm: a failure elsewhere is no news of the realm. A pass that has read
// the realm replaces it with what it read (Reconcile).
func (r *Reconciler) failed(org *orgapi.Organization, reason, message string, ran ...orgapi.Condition) orgapi.OrganizationStatus {
	r.Log.Error(errors.New(reason), message,
		"organization", org.Name,
		"slug", org.Spec.Slug)
	return orgapi.OrganizationStatus{
		Conditions: append([]orgapi.Condition{
			{
				Type:               "Ready",
				Status:             "False",
				Reason:             reason,
				Message:            message,
				LastTransitionTime: metav1.NewTime(time.Now()),
			},
		}, ran...),
		PerOrgRealm:        org.Status.PerOrgRealm,
		ObservedGeneration: org.Generation,
	}
}

// failWith writes the status of a reconcile that fails closed and returns its
// requeue: the one place both fail and holdStatus return through.
func (r *Reconciler) failWith(ctx context.Context, org *orgapi.Organization, reason string, st orgapi.OrganizationStatus) (ctrl.Result, error) {
	// Best-effort patch — if it fails we still want the requeue.
	_ = r.patchStatus(ctx, org, st)
	// Drift errors don't requeue (they need operator action), nor does the
	// hold of the retired source (CTL-208): the watch on that source enqueues
	// the Organization when it is suspended or gone; nor does the hold on the
	// kit's Keycloak version: the watch on that HelmRelease enqueues it. Other
	// reasons do.
	if reason == "SlugMetadataMismatch" || reason == retiredSourceHoldReason || reason == keycloakVersionHoldReason {
		return ctrl.Result{}, nil
	}
	return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
}

// holdStatus is the status of a reconcile that fails closed before anything is
// written to Git (BSS-103: the committed offer is unknown, or a plan slug is
// not a label value). Unlike fail, which rebuilds the status from one Ready
// condition and perOrgRealm and so wipes the rest of what earlier reconciles
// established, it keeps every field as it was — vcluster, keycloakGroup,
// perOrgRealm, giteaOrg, iacBootstrap, observedGeneration and every other
// condition — and replaces (or adds) only the conditions it is given. A TLSReady or ConsoleRouteReady
// that is no longer true was withdrawn before (withdrawServing). It returns through
// failWith, so it requeues in 30 s like fail; the offer source also enqueues
// every Organization when the offer arrives or changes.
func (r *Reconciler) holdStatus(ctx context.Context, org *orgapi.Organization, held ...orgapi.Condition) (ctrl.Result, error) {
	st := org.Status
	st.Conditions = make([]orgapi.Condition, 0, len(org.Status.Conditions)+len(held))
	st.Conditions = append(st.Conditions, org.Status.Conditions...)
	reason := ""
	for _, h := range held {
		reason = h.Reason
		r.Log.Error(errors.New(h.Reason), h.Message, "organization", org.Name, "slug", org.Spec.Slug, "condition", h.Type)
		replaced := false
		for i := range st.Conditions {
			if st.Conditions[i].Type == h.Type {
				st.Conditions[i], replaced = h, true
			}
		}
		if !replaced {
			st.Conditions = append(st.Conditions, h)
		}
	}
	return r.failWith(ctx, org, reason, st)
}

// withdrawServing corrects a live TLSReady or ConsoleRouteReady that says True
// while this pass did not find it so: catalyst-api acts on both together. It
// writes the pass's own condition in its place, or removes it when the pass has
// none (no pool host any more), and leaves the rest of the status as it is. The
// pass goes on from the corrected object. A failed write is an error, so the
// pass is retried.
func (r *Reconciler) withdrawServing(ctx context.Context, org *orgapi.Organization, found []orgapi.Condition) error {
	updated := org.DeepCopyObject().(*orgapi.Organization)
	changed := false
	for _, typ := range []string{tlsReadyType, consoleRouteReadyType} {
		own := slices.DeleteFunc(slices.Clone(found), func(c orgapi.Condition) bool { return c.Type != typ })
		i := slices.IndexFunc(updated.Status.Conditions, func(c orgapi.Condition) bool { return c.Type == typ && c.Status == "True" })
		if i < 0 || (len(own) > 0 && own[0].Status == "True") {
			continue
		}
		updated.Status.Conditions, changed = slices.Replace(updated.Status.Conditions, i, i+1, own...), true
	}
	if !changed {
		return nil
	}
	if err := r.Status().Update(ctx, updated); err != nil {
		return fmt.Errorf("withdraw what the status says of the serving: %w", err)
	}
	org.Status, org.ResourceVersion = updated.Status, updated.ResourceVersion
	return nil
}

// statusCondition is a False condition of the given type, reason and message.
func statusCondition(typ, reason, message string) orgapi.Condition {
	return orgapi.Condition{Type: typ, Status: "False", Reason: reason, Message: message, LastTransitionTime: metav1.NewTime(time.Now())}
}

// withSuspendedCondition appends the billing-enforcement condition
// (products/chargeback DESIGN.md §9.7) ONLY while spec.suspended is set: a
// Suspended=True condition with the reason the sovereign-admin API recorded.
// An Organization that is not suspended carries no such condition at all —
// absence is the normal state, so every existing status stays byte-identical
// and a reader that keys on the condition type sees exactly one fact. The
// timestamp is carried forward by patchStatus while the status is unchanged.
func withSuspendedCondition(conds []orgapi.Condition, org *orgapi.Organization) []orgapi.Condition {
	if org == nil || !org.Spec.Suspended {
		return conds
	}
	msg := org.Spec.SuspendReason
	if msg == "" {
		msg = "suspended through the sovereign-admin API"
	}
	return append(conds, orgapi.Condition{Type: "Suspended", Status: "True", Reason: "BillingEnforcement", Message: msg, LastTransitionTime: metav1.NewTime(time.Now())})
}

func (r *Reconciler) patchStatus(ctx context.Context, org *orgapi.Organization, desired orgapi.OrganizationStatus) error {
	// #5305 — CONVERGE-IDEMPOTENT status write (the root-cause fix). This
	// reconciler watches the Organization with SetupWithManager's DEFAULT
	// (all-events) filter, so a Status().Update re-enqueues THIS reconcile from
	// its own output. The Ready condition stamped LastTransitionTime=now() on
	// every pass, so `desired` ALWAYS differed from the live status → the
	// reconciler wrote status → re-reconciled → wrote again, hot-looping
	// sub-second the whole time the Org provisioned. Each pass re-ran step-3's
	// per-Org `catalyst-tenant` repo PutFile burst (including the shared
	// `vcluster/apps/kustomization.yaml` merge-write), turning the controller
	// into a CONTINUOUS competing writer on the branch HEAD — one the funnel
	// cart-install's finite compare-and-swap budget could never out-run, so the
	// purchased app never landed (one Sovereign). Carry forward each condition's
	// LastTransitionTime when its (Status,Reason,Message) is unchanged, then SKIP
	// the write entirely when the resulting status is byte-equal to the live one.
	// The reconciler now re-fires only on a real state change or the explicit
	// provisioning requeue, so its per-Org repo writes collapse to a FINITE seed
	// burst the funnel's retry budget straddles.
	desired.Conditions = carryForwardConditionTimestamps(org.Status.Conditions, desired.Conditions)
	if reflect.DeepEqual(org.Status, desired) {
		return nil
	}
	updated := org.DeepCopyObject().(*orgapi.Organization)
	updated.Status = desired
	return r.Status().Update(ctx, updated)
}

// carryForwardConditionTimestamps returns `desired` with each condition's
// LastTransitionTime replaced by the matching LIVE condition's timestamp when
// the condition has NOT transitioned (same Status/Reason/Message). A genuine
// transition keeps the freshly-stamped time. Without this the Ready condition's
// unconditional now() stamp made every reconcile's status differ from the live
// one, defeating the byte-equal skip in patchStatus and hot-looping the
// controller into a continuous branch writer (#5305).
func carryForwardConditionTimestamps(live, desired []orgapi.Condition) []orgapi.Condition {
	byType := make(map[string]orgapi.Condition, len(live))
	for _, c := range live {
		byType[c.Type] = c
	}
	out := make([]orgapi.Condition, len(desired))
	for i, d := range desired {
		if prev, ok := byType[d.Type]; ok &&
			prev.Status == d.Status && prev.Reason == d.Reason && prev.Message == d.Message {
			d.LastTransitionTime = prev.LastTransitionTime
		}
		out[i] = d
	}
	return out
}

// isConcurrentWriterCASLoss reports whether a per-Org repo write error is a
// transient compare-and-swap loss to a concurrent writer on the same branch
// HEAD (the funnel cart-install racing the controller's #5104 index merge-write)
// rather than a permanent failure. The commit library reports it as a
// *gitwrite.ConflictError when a file moved after its read; Gitea surfaces it
// as a 409 (git ref-lock / CAS) or a 422 whose body names the file-level
// precondition failure ("sha does not match" on an update, "already exists" on
// a create). #5305.
func isConcurrentWriterCASLoss(err error) bool {
	if err == nil {
		return false
	}
	if gitwrite.IsConflict(err) {
		return true
	}
	var he *gitea.HTTPError
	if errors.As(err, &he) {
		if he.Status == http.StatusConflict {
			return true
		}
		if he.Status == http.StatusUnprocessableEntity {
			b := strings.ToLower(he.Body)
			return strings.Contains(b, "exist") ||
				strings.Contains(b, "does not match") ||
				strings.Contains(b, "cannot lock ref")
		}
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "sha does not match") ||
		strings.Contains(s, "cannot lock ref") ||
		strings.Contains(s, "repository file already exists")
}

// OwnerGrantsReadyCondition is the condition of the owner grants (step 4).
const OwnerGrantsReadyCondition = "OwnerGrantsReady"

// ownerGrantsCondition reads the access of each owner of org back and writes
// nothing: the owner's grant (a cluster-scoped UserAccess, Refs #4773) and the
// RoleBinding the useraccess-controller makes from it in the Organization's
// namespace, the object the cluster admits the owner by. True only when both
// are there for every owner and name that owner with the owner's role; False,
// OwnerGrantPending, saying for each owner which of the two is missing or
// names something else; Unknown, OwnerGrantUnreadable, when a read failed for
// another reason (not evidence of absence).
func (r *Reconciler) ownerGrantsCondition(ctx context.Context, org *orgapi.Organization) orgapi.Condition {
	cond := orgapi.Condition{Type: OwnerGrantsReadyCondition, LastTransitionTime: metav1.NewTime(time.Now())}
	slug := org.Spec.Slug
	// One grant for one person: a later entry of the same owner sets the role,
	// as in the grant catalyst-api commits.
	var names []string
	owners := map[string]orgapi.OrganizationOwner{}
	for _, o := range org.Spec.Owners {
		name := ownerGrantName(slug, o.Email)
		if _, seen := owners[name]; !seen {
			names = append(names, name)
		}
		owners[name] = o
	}
	var missing, wrong, unread []string
	for _, name := range names {
		address, role := ownerAddress(owners[name].Email), ownerGrantRole(owners[name].Role)
		ua := watchObject(userAccessGVK)
		err := r.Get(ctx, client.ObjectKey{Name: name}, ua)
		switch {
		case apierrors.IsNotFound(err):
			missing = append(missing, name)
			continue
		case err != nil:
			unread = append(unread, fmt.Sprintf("%s (%v)", name, err))
			continue
		case !grantNamesOwner(ua, slug, address, role):
			wrong = append(wrong, fmt.Sprintf("the UserAccess %s does not give %s the role %s in namespace %s", name, address, role, slug))
			continue
		}
		bound, err := r.grantIsBound(ctx, ua, slug, address, role)
		switch {
		case err != nil:
			unread = append(unread, fmt.Sprintf("the RoleBindings of %s (%v)", name, err))
		case !bound:
			wrong = append(wrong, fmt.Sprintf("no RoleBinding of the UserAccess %s gives %s the role %s in namespace %s", name, address, role, slug))
		}
	}
	if len(missing) > 0 {
		wrong = append([]string{"no UserAccess yet for " + strings.Join(missing, ", ") +
			": catalyst-api commits the grant of each owner to Git with the Organization, and Flux applies it"}, wrong...)
	}
	switch {
	case len(wrong) > 0:
		cond.Status, cond.Reason = "False", "OwnerGrantPending"
		cond.Message = strings.Join(wrong, "; ")
	case len(unread) > 0:
		cond.Status, cond.Reason = "Unknown", "OwnerGrantUnreadable"
		cond.Message = "the grant could not be read: " + strings.Join(unread, ", ")
	default:
		cond.Status, cond.Reason = "True", "OwnerGrantsPresent"
		cond.Message = "every owner has access: the UserAccess and its RoleBinding are there and name the owner"
	}
	return cond
}

// ownerGrantRole is the application role the grant of an owner gives, the same
// as catalyst-api's ownerRole.
func ownerGrantRole(role string) string {
	switch strings.ToLower(role) {
	case "owner", "admin":
		return "admin"
	case "developer":
		return "editor"
	default:
		return "viewer"
	}
}

// grantNamesOwner reports whether the UserAccess ua gives address the role
// role on the application and in the namespace slug.
func grantNamesOwner(ua *unstructured.Unstructured, slug, address, role string) bool {
	if subject, _, _ := unstructured.NestedString(ua.Object, "spec", "user", "keycloakSubject"); subject != address {
		return false
	}
	apps, _, _ := unstructured.NestedSlice(ua.Object, "spec", "applications")
	for _, a := range apps {
		app, _ := a.(map[string]any)
		namespaces, _, _ := unstructured.NestedStringSlice(app, "namespaces")
		if app["app"] == slug && app["role"] == role && slices.Contains(namespaces, slug) {
			return true
		}
	}
	return false
}

// grantIsBound reports whether a RoleBinding the useraccess-controller made
// from ua in namespace slug gives address the application role role.
func (r *Reconciler) grantIsBound(ctx context.Context, ua *unstructured.Unstructured, slug, address, role string) (bool, error) {
	var bindings rbacv1.RoleBindingList
	if err := r.List(ctx, &bindings, client.InNamespace(slug)); err != nil {
		return false, err
	}
	for i := range bindings.Items {
		b := &bindings.Items[i]
		if by := metav1.GetControllerOf(b); by == nil || by.Kind != userAccessGVK.Kind || by.UID != ua.GetUID() {
			continue
		}
		if b.RoleRef.Kind == "ClusterRole" && b.RoleRef.Name == "openova:application-"+role &&
			slices.ContainsFunc(b.Subjects, func(s rbacv1.Subject) bool {
				return s.Kind == rbacv1.UserKind && s.Name == "oidc:"+address
			}) {
			return true, nil
		}
	}
	return false, nil
}

// ownerAddress is the address of an owner as the identity server holds it:
// without a space at either end and in lower case. Keycloak keeps a user name
// in lower case and compares it without regard to case, so two spellings of
// one address are one person; the cluster compares the subject of a grant
// sign by sign, so the grant names the owner this way.
func ownerAddress(email string) string { return strings.ToLower(strings.TrimSpace(email)) }

// plainOwnerAddress is an address of a-z, 0-9, "@" and single dots.
var plainOwnerAddress = regexp.MustCompile(`^[a-z0-9]+(\.[a-z0-9]+)*@[a-z0-9]+(\.[a-z0-9]+)*$`)

// digestEnd is an address whose last part looks like the digest ownerGrantName adds.
var digestEnd = regexp.MustCompile(`[.@][0-9a-f]{20}$`)

// ownerGrantName is the name of the grant of the owner email of Organization
// slug: always a name the cluster accepts, and never the name of another owner
// or another Organization. catalyst-api, which writes the grant (OwnerGrants of
// its package intent), holds the same rule under the same function name; both
// test it with one table.
//
// The readable form is <slug>-<address>, "@" written "-at-" and "." written
// "-". It is taken only where it can be read back to one slug and one address:
// the slug has no "-", the address is plainOwnerAddress, no part before its
// "@" is "at", it does not end like a digest, and the name has at most 200
// characters. In every other case (a letter outside ASCII, a "_", "+" or "-",
// a long address) each sign outside a-z and 0-9 is a "-", the text is cut, and
// the name ends in 20 digits of the SHA-256 of the slug and the address.
func ownerGrantName(slug, email string) string {
	const limit, digest = 200, 20
	address := ownerAddress(email)
	local, _, _ := strings.Cut(address, "@")
	name := slug + "-" + strings.NewReplacer("@", "-at-", ".", "-", "+", "-plus-").Replace(address)
	if len(name) <= limit && !strings.Contains(slug, "-") && plainOwnerAddress.MatchString(address) &&
		!digestEnd.MatchString(address) && !slices.Contains(strings.Split(local, "."), "at") {
		return name
	}
	name = strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			return r
		}
		return '-'
	}, name)
	if len(name) > limit-digest-1 {
		name = name[:limit-digest-1]
	}
	sum := sha256.Sum256([]byte(slug + "\x00" + address))
	return strings.TrimRight(name, "-") + "-" + hex.EncodeToString(sum[:digest/2])
}

// federationAlias returns the deterministic per-Org IdP alias.
// Convention (per F2 brief): `<provider>-<slug>` — e.g.
// "azure-sso-acme". Two Orgs federating to the same upstream Azure AD
// tenant get distinct realm-side IdP instances so claim-mapper config
// + first-broker-login flow stay isolated per-Org.
func federationAlias(provider, slug string) string {
	return fmt.Sprintf("%s-%s", provider, slug)
}

// knownAccountFlow is the first sign-in through a company's sign-in service,
// kept by the keycloak chart in the Sovereign's realm: it links an account that
// exists after a proof and never makes one. An account made there would carry
// an address nobody proved. A realm without the flow refuses the sign-in
// service, and the condition says so.
const knownAccountFlow = "first broker login known account"

// reconcileFederation is the F2 wire-up. Returns the two status
// conditions (IdentityProviderConfigured + IdentityProviderClaimMappersConfigured)
// and a non-nil error iff the reconcile failed in a way that should
// requeue. On the empty-federation path it best-effort deletes any
// stray IdP from a previous federation config and returns Ready=False
// with reason=NoFederation (which the access-matrix UI renders as a
// neutral "—" cell, not an error).
func (r *Reconciler) reconcileFederation(ctx context.Context, org *orgapi.Organization) (orgapi.Condition, orgapi.Condition, error) {
	now := metav1.NewTime(time.Now())
	provider := strings.TrimSpace(org.Spec.Identity.FederationProvider)
	if provider == "" {
		// No federation requested — best-effort delete any stray IdP
		// for THIS Org's deterministic aliases. We try every supported
		// provider's alias to handle the "operator switched provider
		// then dropped it" path.
		for _, p := range []string{"azure-sso", "okta", "generic-oidc"} {
			alias := federationAlias(p, org.Spec.Slug)
			if err := r.Keycloak.DeleteIdentityProvider(ctx, alias); err != nil {
				// Best-effort: log + continue. The ErrIdentityProviderNotFound
				// case is already swallowed by the LiveKeycloak impl.
				r.Log.V(1).Info("federation cleanup: delete idp non-fatal",
					"alias", alias, "err", err.Error())
			}
		}
		return orgapi.Condition{
				Type:               "IdentityProviderConfigured",
				Status:             "False",
				Reason:             "NoFederation",
				Message:            "spec.identity.federationProvider is empty — no IdP configured",
				LastTransitionTime: now,
			},
			orgapi.Condition{
				Type:               "IdentityProviderClaimMappersConfigured",
				Status:             "False",
				Reason:             "NoFederation",
				Message:            "no IdP → no claim mappers",
				LastTransitionTime: now,
			},
			nil
	}

	cfg := org.Spec.Identity.FederationConfig
	alias := federationAlias(provider, org.Spec.Slug)

	// Resolve client secret from the K8s Secret named in
	// clientSecretRef. Per Inviolable Principle #5 the plaintext value
	// stays in memory only long enough to be PUT/POSTed onto Keycloak.
	clientSecret, err := r.readClientSecret(ctx, cfg.ClientSecretRef)
	if err != nil {
		return orgapi.Condition{
				Type:               "IdentityProviderConfigured",
				Status:             "False",
				Reason:             "SecretMissing",
				Message:            fmt.Sprintf("read clientSecretRef: %s", err),
				LastTransitionTime: now,
			},
			orgapi.Condition{
				Type:               "IdentityProviderClaimMappersConfigured",
				Status:             "False",
				Reason:             "SecretMissing",
				Message:            "secret unavailable",
				LastTransitionTime: now,
			},
			fmt.Errorf("federation: read client secret: %w", err)
	}

	// Build the IdentityProvider representation. ProviderID is "oidc"
	// for every supported provider in F2 — Azure-AD-specific UX (the
	// "microsoft" provider) can layer on later without changing the
	// reconciler shape.
	displayName := fmt.Sprintf("%s — %s", org.Spec.DisplayName, provider)
	idp := KCIdentityProvider{
		Alias:                     alias,
		DisplayName:               displayName,
		ProviderID:                "oidc",
		Enabled:                   true,
		FirstBrokerLoginFlowAlias: knownAccountFlow,
		Config:                    buildIdPConfig(cfg, clientSecret),
	}

	if err := r.Keycloak.EnsureIdentityProvider(ctx, idp); err != nil {
		return orgapi.Condition{
				Type:               "IdentityProviderConfigured",
				Status:             "False",
				Reason:             "KCUnreachable",
				Message:            fmt.Sprintf("EnsureIdentityProvider: %s", err),
				LastTransitionTime: now,
			},
			orgapi.Condition{
				Type:               "IdentityProviderClaimMappersConfigured",
				Status:             "False",
				Reason:             "KCUnreachable",
				Message:            "IdP not yet reconciled",
				LastTransitionTime: now,
			},
			fmt.Errorf("federation: ensure idp: %w", err)
	}

	idpReason := providerReason(provider)
	idpCond := orgapi.Condition{
		Type:               "IdentityProviderConfigured",
		Status:             "True",
		Reason:             idpReason,
		Message:            fmt.Sprintf("IdP %q reconciled in realm", alias),
		LastTransitionTime: now,
	}

	// Reconcile claim mappers. Empty list is fine — Keycloak's defaults
	// for `email` / `name` / `given_name` still fire.
	for _, cm := range cfg.ClaimMappers {
		if cm.Src == "" || cm.Dest == "" {
			continue
		}
		mapper := KCIdentityProviderMapper{
			Name:                   fmt.Sprintf("%s-to-%s", cm.Src, sanitizeMapperName(cm.Dest)),
			IdentityProviderAlias:  alias,
			IdentityProviderMapper: "oidc-user-attribute-idp-mapper",
			Config: map[string]string{
				"claim":          cm.Src,
				"user.attribute": cm.Dest,
				"syncMode":       "INHERIT",
			},
		}
		if err := r.Keycloak.EnsureIdentityProviderMapper(ctx, alias, mapper); err != nil {
			return idpCond,
				orgapi.Condition{
					Type:               "IdentityProviderClaimMappersConfigured",
					Status:             "False",
					Reason:             "KCUnreachable",
					Message:            fmt.Sprintf("EnsureIdentityProviderMapper %q: %s", mapper.Name, err),
					LastTransitionTime: now,
				},
				fmt.Errorf("federation: ensure mapper %q: %w", mapper.Name, err)
		}
	}

	mappersCond := orgapi.Condition{
		Type:   "IdentityProviderClaimMappersConfigured",
		Status: "True",
		Reason: idpReason,
		Message: fmt.Sprintf("%d claim mapper(s) reconciled on IdP %q",
			len(cfg.ClaimMappers), alias),
		LastTransitionTime: now,
	}
	return idpCond, mappersCond, nil
}

// providerReason maps the provider enum to the canonical condition
// reason string. Stable across reconciles so the access-matrix UI can
// branch on Reason.
func providerReason(provider string) string {
	switch provider {
	case "azure-sso":
		return "AzureSSOConfigured"
	case "okta":
		return "OktaConfigured"
	case "generic-oidc":
		return "OIDCConfigured"
	default:
		return "OIDCConfigured"
	}
}

// readClientSecret fetches the OIDC client secret from the K8s Secret
// named in `clientSecretRef`. Per Inviolable Principle #5 the value
// stays in memory only long enough to be handed to the Keycloak client.
func (r *Reconciler) readClientSecret(ctx context.Context, ref orgapi.OrganizationClientSecretRefSpec) (string, error) {
	if ref.Name == "" {
		return "", errors.New("federationConfig.clientSecretRef.name is empty")
	}
	key := ref.Key
	if key == "" {
		key = "client-secret"
	}
	ns := r.FederationSecretNamespace
	if ns == "" {
		ns = "catalyst-controllers"
	}
	var sec corev1.Secret
	if err := r.Get(ctx, types.NamespacedName{Namespace: ns, Name: ref.Name}, &sec); err != nil {
		return "", fmt.Errorf("get Secret %s/%s: %w", ns, ref.Name, err)
	}
	val, ok := sec.Data[key]
	if !ok {
		return "", fmt.Errorf("Secret %s/%s missing key %q", ns, ref.Name, key)
	}
	if len(val) == 0 {
		return "", fmt.Errorf("Secret %s/%s key %q is empty", ns, ref.Name, key)
	}
	return string(val), nil
}

// buildIdPConfig assembles the Keycloak IdP `config` map from the
// Organization's federationConfig + the resolved client secret. Per
// Keycloak's quirk every value is stringified (booleans → "true"/"false").
//
// The `tenantId` field is surfaced as `openova.tenantId` (a Catalyst-
// specific marker key) so operator-debug can tag which tenant a given
// IdP is bound to without conflicting with Keycloak's own config.
func buildIdPConfig(cfg orgapi.OrganizationFederationConf, clientSecret string) map[string]string {
	out := map[string]string{
		"clientId":          cfg.ClientID,
		"clientSecret":      clientSecret,
		"clientAuthMethod":  "client_secret_post",
		"defaultScope":      "openid profile email",
		"validateSignature": "true",
		"useJwksUrl":        "true",
		"syncMode":          "IMPORT",
	}
	if cfg.AuthorizationURL != "" {
		out["authorizationUrl"] = cfg.AuthorizationURL
	}
	if cfg.TokenURL != "" {
		out["tokenUrl"] = cfg.TokenURL
	}
	if cfg.JwksURL != "" {
		out["jwksUrl"] = cfg.JwksURL
	}
	if cfg.Issuer != "" {
		out["issuer"] = cfg.Issuer
	}
	if cfg.TenantID != "" {
		out["openova.tenantId"] = cfg.TenantID
	}
	return out
}

// sanitizeMapperName trims the Catalyst attribute name to a Keycloak-
// safe mapper-name suffix. Keycloak accepts spaces and slashes in
// mapper names but the access-matrix UI renders them more cleanly when
// hyphenated.
func sanitizeMapperName(s string) string {
	out := strings.ToLower(s)
	out = strings.ReplaceAll(out, "/", "-")
	out = strings.ReplaceAll(out, ".", "-")
	out = strings.ReplaceAll(out, " ", "-")
	out = strings.ReplaceAll(out, ":", "-")
	out = strings.Trim(out, "-")
	return out
}
