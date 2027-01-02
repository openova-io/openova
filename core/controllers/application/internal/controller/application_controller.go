// Package controller implements the application-controller reconcile
// loop (slice C4 of EPIC-0 #1095).
//
// The controller watches `Application.apps.openova.io/v1` CRs and on
// each event:
//
//  1. Fetches the parent `Environment.catalyst.openova.io/v1` named in
//     `spec.environmentRef`. Pending-on-miss with reason
//     `EnvironmentMissing`.
//
//  2. Fetches the parent `Organization.orgs.openova.io/v1` named in
//     `Environment.spec.organizationRef`. Pending-on-miss with reason
//     `OrganizationMissing`.
//
//  3. Fetches the `Blueprint.catalyst.openova.io/v1` (with v1alpha1
//     fallback) at name `spec.blueprintRef.name`. Pending-on-miss
//     with reason `BlueprintMissing`. Validates
//     `Application.spec.parameters` against
//     `Blueprint.spec.configSchema`. On invalid surfaces an `Invalid`
//     condition listing every failing JSON pointer.
//
//  4. Translates the placement into per-region HelmReleases (ADR-0015
//     D1/D3 — this controller is the single writer of placement) and
//     idempotently commits ONE FILE PER REGION to the per-Org repo
//     `<org>/catalyst-tenant` at `regions/<region-id>/apps/<app>.yaml`.
//     Each region's own Flux applies its own folder from its own Gitea;
//     the controller never applies a HelmRelease to any cluster.
//
//  5. Updates `Application.status` with phase, primaryRegion,
//     regions[], giteaRepo URL, installedBlueprint snapshot, and
//     conditions.
//
//  6. Honors a finalizer: on deletion, removes every manifest the
//     controller wrote and waits for Flux to drain. The finalizer
//     releases on the next reconcile pass when the Gitea repo no
//     longer carries any of THIS Application's paths.
//
// Per docs/INVIOLABLE-PRINCIPLES.md the controller never calls
// `kubectl apply`, `helm install`, or any cloud API. Its only K8s
// writes are status updates on Application CRs (and a single finalizer
// add/remove on the spec metadata). Everything else is a Gitea HTTP
// commit; Flux applies.
package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/openova-io/openova/core/controllers/pkg/endpoints"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/util/retry"

	topo "github.com/openova-io/openova/core/controllers/application/internal/render"
	"github.com/openova-io/openova/core/controllers/internal/clusterregistry"
	"github.com/openova-io/openova/core/controllers/internal/placement"
	"github.com/openova-io/openova/core/controllers/internal/semver"
	bpv1alpha1 "github.com/openova-io/openova/core/controllers/pkg/apis/blueprint/v1alpha1"
	"github.com/openova-io/openova/core/controllers/pkg/gitea"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/projectmark"
	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
	"github.com/openova-io/openova/core/controllers/pkg/regionlocal"
	"github.com/openova-io/openova/core/controllers/pkg/regions"
	"github.com/openova-io/openova/core/controllers/pkg/render"
	"github.com/openova-io/openova/core/controllers/pkg/upstreamwatch"
	"github.com/openova-io/openova/core/controllers/pkg/validate"
)

// GVR pins for the three CRDs the controller reads. Storage versions
// match the CRDs shipped at products/catalyst/chart/crds/.
var (
	ApplicationGVR = schema.GroupVersionResource{
		Group:    "apps.openova.io",
		Version:  "v1",
		Resource: "applications",
	}

	EnvironmentGVR = schema.GroupVersionResource{
		Group:    "catalyst.openova.io",
		Version:  "v1",
		Resource: "environments",
	}

	OrganizationGVR = schema.GroupVersionResource{
		Group:    "orgs.openova.io",
		Version:  "v1",
		Resource: "organizations",
	}

	BlueprintGVR = schema.GroupVersionResource{
		Group:    "catalyst.openova.io",
		Version:  "v1",
		Resource: "blueprints",
	}

	BlueprintGVRv1alpha1 = schema.GroupVersionResource{
		Group:    "catalyst.openova.io",
		Version:  "v1alpha1",
		Resource: "blueprints",
	}

	// FluxGitRepositoryGVR + FluxKustomizationGVR are the host-cluster
	// Flux v2 CRs the controller upserts in flux-system so Flux picks up
	// the per-Application manifests we commit to Gitea (qa-loop iter-8
	// Fix #42 bug 3 root cause: without these, Application CRs reached
	// status=Provisioning + Ready=True from the controller's POV but
	// nothing on the host cluster ever pulled the per-app helmrelease.yaml
	// from Gitea, so no Pod was scheduled).
	//
	// v1 is the Flux 2.4+ stable; v1beta2 was deprecated. Sovereigns
	// running on bp-flux 1.x ship v1 directly. If a Sovereign is pinned
	// to bp-flux <1.0 the operator must upgrade — we don't fall back to
	// v1beta2 because Inviolable Principle #3 ("follow documented
	// architecture") makes Flux the only reconciler and v1 the only
	// supported API version.
	FluxGitRepositoryGVR = schema.GroupVersionResource{
		Group:    "source.toolkit.fluxcd.io",
		Version:  "v1",
		Resource: "gitrepositories",
	}
	FluxKustomizationGVR = schema.GroupVersionResource{
		Group:    "kustomize.toolkit.fluxcd.io",
		Version:  "v1",
		Resource: "kustomizations",
	}

	// FluxHelmReleaseGVR — the per-Application HelmRelease that lands
	// in the Application CR's own namespace once the
	// per-region Kustomization reconciles the manifests committed to
	// Gitea. The reconciler observes this HR's status.conditions[Ready]
	// to flip Application.status.phase from `Provisioning` to `Ready`
	// (qa-loop iter-11 Fix #45 Cluster-B). Without the observation
	// the Application CR sat at Provisioning forever even after the
	// downstream Helm install completed — the Sovereign Console treated
	// it as still-installing, the matrix-asserted "Installed" terminal
	// phase never arrived, and TC-066 / TC-100 / TC-104 / TC-113 / TC-117
	// stayed FAIL.
	//
	// v2 is the Flux 2.4+ stable. Same Inviolable-Principle #3 rationale
	// as the GitRepository / Kustomization GVR comments above — no v2beta
	// fallback because Sovereigns standardise on bp-flux 1.x.
	FluxHelmReleaseGVR = schema.GroupVersionResource{
		Group:    "helm.toolkit.fluxcd.io",
		Version:  "v2",
		Resource: "helmreleases",
	}
)

// Phase strings — surfaced on Application.status.phase per the CRD's
// enum.
const (
	PhasePending      = "Pending"
	PhaseProvisioning = "Provisioning"
	PhaseReady        = "Ready"
	PhaseDegraded     = "Degraded"
	PhaseFailed       = "Failed"
	PhaseUninstalling = "Uninstalling"
)

// Condition reason vocabulary.
const (
	ReasonEnvironmentMissing  = "EnvironmentMissing"
	ReasonOrganizationMissing = "OrganizationMissing"
	ReasonBlueprintMissing    = "BlueprintMissing"
	ReasonInvalid             = "Invalid"
	ReasonReconciled          = "Reconciled"
	ReasonGiteaError          = "GiteaError"
	ReasonRenderError         = "RenderError"
	ReasonOrgGiteaMissing     = "GiteaOrgMissing"
	ReasonAwaitingDrain       = "AwaitingFluxDrain"
	// ReasonRegistryUnknown — the variables document of the region cannot be
	// used, so the registry the release values name is unknown; nothing is
	// written until it is.
	ReasonRegistryUnknown = "RegistryUnknown"
	// ReasonPreparingSignIn — the first install waits for the Organization's
	// own sign-in (own_sign_in.go). The provisioning service reads this word.
	ReasonPreparingSignIn = "PreparingSignIn"
	// ReasonSignInUnknown: the state of the Organization's sign-in could not be
	// read. It is neither ready nor absent, so nothing is installed and the read
	// is tried again.
	ReasonSignInUnknown = "SignInUnknown"
	// ReasonNoOwnSignIn — the settings name a sign-in the Organization does
	// not have and will not get.
	ReasonNoOwnSignIn = "NoOwnSignIn"
	// ReasonUninstallBlocked — a delete pass stopped on an error (Gitea
	// unreachable, token refused, a cluster call failed). The message carries
	// the error; the finalizer stays and the next pass retries.
	ReasonUninstallBlocked = "UninstallBlocked"

	// ReasonRegionLocalVolumeNotReplicated — ADR-0015 D6. The Application
	// spans more than one region but its Blueprint declares a
	// spec.regionLocalVolumes entry nothing replicates; a primary move would
	// leave that volume's data behind. Same rule as catalyst-api's 422
	// (package regionlocal) — this is the gate for a placement edited in Git
	// or with kubectl, which never passes through the API.
	ReasonRegionLocalVolumeNotReplicated = "RegionLocalVolumeNotReplicated"

	// ReasonBackingUnrecoverable — #5513. Stamped on
	// Application.status.conditions[type=Ready,status=False] when a
	// downstream HelmRelease is Ready (manifests applied) but the
	// Application's backing CNPG Cluster CR is in CNPG's terminal
	// `unrecoverable` phase. Prevents the Application reporting Ready over a
	// database that has zero pods and needs manual intervention.
	ReasonBackingUnrecoverable = "BackingClusterUnrecoverable"

	// ReasonBackingNotReady — #5955. Stamped on
	// Application.status.conditions[type=Ready,status=False] when a downstream
	// HelmRelease is Ready (manifests applied, apiserver accepted them) but a
	// backing resource the chart installed REPORTS ITSELF not ready — e.g. a
	// CNPG Cluster whose own status.conditions[type=Ready] is False over zero
	// ready instances. A read verdict, not an inference.
	ReasonBackingNotReady = "BackingNotReady"

	// ReasonDownstreamFailed: a HelmRelease of the Application reports
	// Ready=False.
	ReasonDownstreamFailed = "DownstreamHelmReleaseFailed"

	// ReasonBackingUnverifiable — #5955. Stamped on
	// Application.status.conditions[type=Ready,status=Unknown] when the
	// controller COULD NOT OBSERVE a backing resource: the list was Forbidden
	// / timed out / errored, or the object exists but has published no
	// readiness signal at all. Distinct from ReasonBackingNotReady on purpose
	// — "it says it is broken" and "I could not look" are different facts, and
	// neither may be reported as Ready. The predecessor gate swallowed the
	// second case as healthy, which is how an Application reported Ready over
	// a database with zero ready Pods on a test Sovereign.
	ReasonBackingUnverifiable = "BackingReadinessUnverifiable"

	// ReasonInvalidTopology — G117.6 (W2.C1, Refs #2745). Stamped on
	// `Application.status.conditions[type=Ready,status=False]` when the
	// resolved BCP topology (from Application.spec.topology override
	// OR Blueprint.spec.topology.defaults default) is not in
	// Blueprint.spec.topology.supported[]. Mirrors
	// render.InvalidTopologyReason — kept in sync verbatim because the
	// Wave-2 verifier (G117.6 acceptance) asserts this exact string.
	ReasonInvalidTopology = topo.InvalidTopologyReason

	// ReasonBootstrapAdopted — #3370. Stamped on bootstrap-owned
	// Applications (spec.bootstrap=true): the controller ADOPTS the
	// slot-installed HelmRelease named by spec.helmRelease instead of
	// rendering anything. Status mirrors that HR's Ready condition.
	ReasonBootstrapAdopted = "BootstrapAdopted"
)

// FinalizerName — owned by application-controller.
const FinalizerName = "application.apps.openova.io/finalizer"

// LabelAppUID is the per-instance back-pointer the topology fan-out
// stamps on every `<app>-<cluster>` HelmRelease it imperatively upserts
// (via fanoutOwnerLabels). It carries the owning Application CR's
// metadata.uid — globally unique per instance, so it disambiguates two
// same-named Applications in different Orgs/namespaces. handleDeletion()
// cascades on this label because the fan-out HRs carry NO ownerReferences
// (an HR written before NET-223 removed the tier pivot can live in a
// DIFFERENT namespace than the Application CR — the tier host namespace —
// and K8s ownerRefs only resolve inside a single namespace; see #4902).
const LabelAppUID = "catalyst.openova.io/app-uid"

// LabelHostFluxApp / LabelHostFluxAppNamespace are the back-pointer labels
// ensureHostFluxBootstrap stamps on the host-cluster Flux GitRepository +
// per-region Kustomization CRs it imperatively upserts (those CRs ALSO carry
// LabelAppUID). handleDeletion() cascades on LabelAppUID for these too — the
// CRs live in HostFluxNamespace (flux-system), a DIFFERENT namespace than the
// Application CR, so an ownerReference would be hard-GC'd the instant it is
// created (same cross-namespace-GC trap as the fan-out HRs; see #4902). The
// name+namespace pair is the uid-absent fallback selector (disambiguates
// same-named Applications across Orgs).
const (
	LabelHostFluxApp          = "catalyst.openova.io/application"
	LabelHostFluxAppNamespace = "catalyst.openova.io/app-namespace"
)

// Gitea is the subset of the gitea.Client surface the reconciler reads
// through. Defining it as an interface here lets tests swap in a fake
// without a real HTTP server. The production gitea.Client satisfies this
// interface byte-for-byte. Every write goes through Reconciler.Git, the
// commit library.
//
// GetFile serves the region files of a Continuum-governed Application
// (ADR-0015 D8, region_continuum.go): the controller reads the transition
// fields Continuum committed and writes back with Git compare-and-swap so
// it never reverts them.
type Gitea interface {
	EnsureRepo(ctx context.Context, org, name, description string, private bool) (gitea.Repo, error)
	EnsureBranch(ctx context.Context, org, repo, branch string) error
	GetFile(ctx context.Context, org, repo, branch, path string) (gitea.File, error)
}

// IsGiteaNotFound reports whether err signals a missing-file or
// missing-org/repo from the Gitea client. Implementations supply a
// matching helper via the GiteaErrorClassifier interface; if missing,
// we fall back to nil-error semantics.
type GiteaErrorClassifier interface {
	IsNotFound(err error) bool
	IsOrgNotFound(err error) bool
}

// Config holds the reconciler's runtime configuration. Per Inviolable
// Principle #4 (never hardcode), every value is set at startup from
// environment variables (cmd/main.go owns that wiring).
type Config struct {
	// OriginImageRegistry is the registry host the Blueprints and the
	// Applications were written with before the cutover (env
	// CATALYST_VCLUSTER_IMAGE_REGISTRY, the value the organization-controller
	// has). Once the region reads the Sovereign's own registry, a release
	// value that names it is written with the Sovereign's host.
	OriginImageRegistry string

	// GiteaPublicURL is the externally-visible Gitea base URL stamped
	// on `Application.status.giteaRepo`. Per NAMING §11.2 this is
	// `gitea.{location-code}.{sovereign-domain}` (e.g.
	// `https://gitea.hfmp.acme.openova.io`).
	GiteaPublicURL string

	// PlatformNamespace is the namespace the platform runs in, where its API
	// records what it wrote into an Application (origin.go). Empty: no record
	// can be read, and an Application that needs one waits.
	PlatformNamespace string

	// CommitAuthorName / CommitAuthorEmail decorate Gitea commits.
	CommitAuthorName  string
	CommitAuthorEmail string

	// SourceNamespace is the K8s namespace inside the vCluster that
	// holds Flux source CRs (HelmRepository / GitRepository / OCIRepository).
	// Defaults to flux-system.
	SourceNamespace string

	// HelmReleaseInterval is the per-HelmRelease reconcile interval
	// stamped on the rendered manifests. Defaults to 600s.
	HelmReleaseIntervalSeconds int

	// HelmReleaseTimeoutSeconds is `spec.timeout` on every rendered
	// HelmRelease — the deadline for ONE Helm install/upgrade operation.
	// Defaults to 900s (15m), matching every other HelmRelease writer in
	// this repo. #3988 (UAT row 222): left unset, helm-controller applies
	// 5m, which is not enough for a per-Org Application on a cold Sovereign
	// — bp-wordpress-tenant failed at exactly 300s with `context deadline
	// exceeded` on a test Sovereign, for the platform's own install as well as an
	// agent-created one.
	HelmReleaseTimeoutSeconds int

	// HelmReleaseInstallRetries / HelmReleaseUpgradeRetries are
	// `spec.{install,upgrade}.remediation.retries`. Default 3, matching the
	// legacy per-region generator (core/controllers/pkg/render/
	// manifests.go:415) so the two renderers for the same concept agree.
	// #3988: unset means 0, and 0 means the first failure sets
	// Stalled=True/RetriesExceeded and the release NEVER self-heals.
	// Negative = retry forever (Flux semantics).
	HelmReleaseInstallRetries int
	HelmReleaseUpgradeRetries int

	// CatalogSourceRef is the default Flux source ref the controller
	// stamps on rendered HelmReleases when the Blueprint doesn't
	// supply one.
	CatalogSourceRef string

	// OpenBaoListenerStage is the store's listener stage of the Sovereign
	// (env OPENBAO_LISTENER_STAGE, SEC-330), written into every rendered
	// release as global.openbaoListenerStage. Empty writes nothing.
	OpenBaoListenerStage string

	// SovereignBcpTopology — the Sovereign-wide BCP topology this
	// catalyst-platform was provisioned under (G93.1, Refs #2666). One
	// of "single-region", "active-hotstandby", or "active-active".
	// Empty = unset, treated as single-region for default derivation.
	// Read from the SOVEREIGN_BCP_TOPOLOGY env at controller startup;
	// the bp-catalyst-platform chart slot 13 stamps it from cloud-init
	// via the bootstrap-kit Kustomization postBuild.substitute. The
	// G93.2 (Refs #2667) default-derivation seam consults this when an
	// Application CR omits `spec.placement`: a multi-region Sovereign
	// auto-picks the Blueprint's `defaultOnMultiRegion` mode so
	// Pillar 3 zero-tx-loss holds without operator opt-in.
	SovereignBcpTopology string

	// HostFluxNamespace is the K8s namespace on the HOST cluster (not
	// the vCluster) where the per-Application Flux GitRepository +
	// Kustomization CRs are upserted. Defaults to "flux-system" — the
	// canonical Flux namespace on every Sovereign per
	// products/catalyst/bootstrap/api/internal/handler/infrastructure.go.
	// Per Inviolable Principle #4 the deployment env can override this
	// for non-canonical installs.
	//
	// IMPORTANT: this is distinct from SourceNamespace (which lives
	// inside the vCluster and is stamped on the rendered HelmRelease's
	// chart sourceRef). The host-side bootstrap reconciles via
	// HostFluxNamespace; the in-vCluster HelmRelease pulls its chart
	// payload from SourceNamespace.
	HostFluxNamespace string

	// GiteaInClusterURL is the Gitea HTTP base URL the HOST cluster's
	// Flux uses to clone per-Application Gitea repos. Distinct from
	// GiteaPublicURL (which is operator-facing, stamped on
	// Application.status.giteaRepo). The default
	// `http://gitea-http.gitea.svc.cluster.local:3000` is the in-cluster
	// service URL — Flux on the host cluster resolves it via cluster DNS,
	// which is the one path that doesn't depend on external DNS being
	// fully provisioned (Inviolable Principle #4: never hardcode external
	// FQDNs in source paths that the platform itself bootstraps).
	GiteaInClusterURL string

	// HostFluxIntervalSeconds is the reconcile interval stamped on the
	// host-side GitRepository + Kustomization. Defaults to 60.
	HostFluxIntervalSeconds int

	// FluxGiteaSecretRef is the Secret in HostFluxNamespace that holds
	// the Gitea token Flux uses to clone the per-Application repo.
	// Empty means anonymous clone (acceptable for in-cluster Gitea where
	// the network boundary is the K8s service cordon). Defaults to "".
	FluxGiteaSecretRef string

	// Regions is the Sovereign's region registry (ADR-0015 D3) — the
	// `sovereign-fqdn` ConfigMap `regionsJson` list (SOVEREIGN_REGIONS_JSON),
	// in provisioning order. Every placement leg is mapped to one of these
	// canonical ids, and its HelmRelease is committed under that region's
	// folder. A leg that maps to no region is never rendered.
	Regions regions.Registry

	// LocalRegionID is the canonical id of the region this controller runs
	// in (SOVEREIGN_REGION_ID). It only scopes STATUS: the controller
	// observes the HelmReleases its own region's Flux applied; other
	// regions' legs are applied (and observed) by those regions. Empty =
	// observe every leg (single-region).
	LocalRegionID string

	// PeerObserverURLTemplate — base URL of a peer region's Continuum
	// observer, "{region}" substituted (default
	// DefaultPeerObserverURLTemplate). Used by the Serving probe to read a
	// cross-region synchronous standby's state (PEER_OBSERVER_URL_TEMPLATE).
	PeerObserverURLTemplate string

	// SovereignFQDN + SovereignRegionRepo{Owner,} locate the Sovereign region
	// repo (default openova/sovereign-regions) every region's
	// `sovereign-region` Flux Kustomization applies
	// clusters/<fqdn>/regions/<region-id>/ from. ADR-0015 D8: a PLATFORM
	// Application (bootstrap-kit slot install) is delivered from there —
	// clusters/<fqdn>/regions/<r>/platform/<app>.yaml (platform_region_files.go).
	// Empty SovereignFQDN = platform Applications are not Git-delivered.
	SovereignFQDN            string
	SovereignRegionRepoOwner string
	SovereignRegionRepo      string

	// TenantRepoName is the per-Org Gitea repo the per-region Application
	// files are committed to. Defaults to "catalyst-tenant" — the repo the
	// organization-controller creates and every region's per-Org Flux
	// GitRepository tracks.
	TenantRepoName string
}

// regionFor maps a placement cluster ID to its canonical region id through
// the ONE registry (ADR-0015 D3). A desired-state target names its region
// explicitly; that wins. Otherwise the cluster ID's region letter is read as
// a POSITION in the regions the Application picked (spec.regions, primary
// first — the same order placement.Resolve and the Continuum read), followed
// by the Sovereign's other regions in provisioning order. A Blueprint's
// `rtz-A` is "the first region of this placement", not "the first region of
// the Sovereign": before, a singleton picked into the second region was
// written into the first region's folder, and a hot-standby with regions
// [B, A] put its active leg in A while its Continuum named B primary. An
// Application that picks no region (or picks in provisioning order) maps
// exactly as before. "" = not a region of this Sovereign (the renderer then
// refuses the leg).
func (r *Reconciler) regionFor(targets []bpv1alpha1.PlacementTarget, picked []string) func(cluster string) string {
	byCluster := make(map[string]string, len(targets))
	for _, t := range targets {
		byCluster[t.Cluster] = t.Region
	}
	order := make([]string, 0, r.Cfg.Regions.Len())
	for _, p := range picked {
		if id, err := r.Cfg.Regions.Canonical(p); err == nil && !containsString(order, id) {
			order = append(order, id)
		}
	}
	for _, id := range r.Cfg.Regions.IDs() {
		if !containsString(order, id) {
			order = append(order, id)
		}
	}
	return func(cluster string) string {
		if tr, ok := byCluster[cluster]; ok && tr != "" {
			if id, err := r.Cfg.Regions.Canonical(tr); err == nil {
				return id
			}
		}
		if k, ok := clusterRegionPosition(cluster); ok && k < len(order) {
			return order[k]
		}
		if id, err := r.Cfg.Regions.Canonical(cluster); err == nil {
			return id
		}
		return ""
	}
}

// pickedRegionsFor is the region order the fan-out maps the Blueprint's
// cluster letters onto: the Application's spec.regions, unless the instance
// named its clusters itself (then nil: the letters keep the registry order).
func pickedRegionsFor(spec appSpec) []string {
	if len(spec.PlacementClusters) > 0 {
		return nil
	}
	return spec.Regions
}

// clusterRegionPosition reads the region letter of a canonical cluster ID
// (`rtz-A`, `mgmt-B`, `C`) as a zero-based position, through the cluster
// registry (the region half of the identifier; its prefix means nothing).
func clusterRegionPosition(cluster string) (int, bool) {
	return clusterregistry.Position(cluster)
}

// observesRegion reports whether this controller instance observes legs of
// region id (its own region; every region when LocalRegionID is unset).
func (r *Reconciler) observesRegion(id string) bool {
	return r.Cfg.LocalRegionID == "" || r.Cfg.LocalRegionID == id
}

// Defaults applies missing-field defaults to a Config. Returns a copy.
func (c Config) Defaults() Config {
	out := c
	if out.CommitAuthorName == "" {
		out.CommitAuthorName = "application-controller"
	}
	if out.CommitAuthorEmail == "" {
		out.CommitAuthorEmail = "application-controller@openova.io"
	}
	if out.SourceNamespace == "" {
		out.SourceNamespace = "flux-system"
	}
	if out.HelmReleaseIntervalSeconds <= 0 {
		out.HelmReleaseIntervalSeconds = 600
	}
	if out.HelmReleaseTimeoutSeconds <= 0 {
		out.HelmReleaseTimeoutSeconds = 900
	}
	// #3988: 0 is treated as unset and defaulted to 3 rather than passed
	// through, because retries=0 IS the defect — it makes the first failed
	// install permanent (Stalled/RetriesExceeded, never reconciled again).
	// A negative value is Flux's "retry forever" and IS passed through.
	if out.HelmReleaseInstallRetries == 0 {
		out.HelmReleaseInstallRetries = 3
	}
	if out.HelmReleaseUpgradeRetries == 0 {
		out.HelmReleaseUpgradeRetries = 3
	}
	if out.CatalogSourceRef == "" {
		out.CatalogSourceRef = "openova-catalog"
	}
	if out.HostFluxNamespace == "" {
		out.HostFluxNamespace = "flux-system"
	}
	if out.GiteaInClusterURL == "" {
		out.GiteaInClusterURL = "http://gitea-http.gitea.svc.cluster.local:3000"
	}
	if out.HostFluxIntervalSeconds <= 0 {
		out.HostFluxIntervalSeconds = 60
	}
	if out.TenantRepoName == "" {
		out.TenantRepoName = "catalyst-tenant"
	}
	return out
}

// Reconciler holds runtime state for the controller.
type Reconciler struct {
	// Dynamic is the K8s dynamic client. Pass either an in-cluster
	// client or a fake.NewSimpleDynamicClient for tests.
	Dynamic dynamic.Interface

	// Gitea is the Gitea HTTP client (production: gitea.Client).
	// Tests inject a fake.
	Gitea Gitea

	// Git is the commit library every Git write of the reconciler goes
	// through (production: gitwrite.Client with the shared token). Tests
	// inject a fake.
	Git gitwrite.Writer

	// GiteaErrors classifies error kinds so the reconciler can
	// distinguish "file not found" from "org not found" from
	// transport failures.
	GiteaErrors GiteaErrorClassifier

	// Cfg is the resolved runtime configuration.
	Cfg Config

	// Log is the structured logger. Defaults to slog.Default() when nil.
	Log *slog.Logger

	// Prober — ADR-0015 D7 functional Serving probe transport. nil = the
	// production HTTP prober (application_controller_serving.go). Tests
	// inject a fake so no socket is opened.
	Prober ServingProber

	// Registry answers the registry the releases name (image_registry.go).
	// Runner.SetupWithManager sets the watch of
	// flux-system/sovereign-variables when it is nil; nil in a test leaves
	// every value as it is.
	Registry upstreamwatch.Source

	// tierLogged records the objects whose ignored tier was already
	// logged (logIgnoredTier), so each is logged once.
	tierLogged sync.Map
}

// New returns a fresh Reconciler with cfg defaults applied.
func New(dyn dynamic.Interface, gitea Gitea, errs GiteaErrorClassifier, cfg Config, log *slog.Logger) *Reconciler {
	if log == nil {
		log = slog.Default()
	}
	return &Reconciler{
		Dynamic:     dyn,
		Gitea:       gitea,
		GiteaErrors: errs,
		Cfg:         cfg.Defaults(),
		Log:         log,
	}
}

// Reconcile is the per-object reconcile entry-point. Exposed for tests.
//
// On any deletion timestamp, this drives the finalizer drain path —
// see handleDeletion(). Otherwise the steady-state reconcile flow is:
//
//  1. Ensure finalizer present (idempotent).
//  2. Fetch parents + Blueprint; on miss surface Pending and return.
//  3. Validate parameters; on miss surface Invalid and return.
//  4. Resolve placement; render + commit per-region manifests.
//  5. Update status.
func (r *Reconciler) Reconcile(ctx context.Context, app *unstructured.Unstructured) error {
	if app == nil {
		return nil
	}

	if !app.GetDeletionTimestamp().IsZero() {
		return r.handleDeletion(ctx, app)
	}

	// #3969 — ONE shape of spec.placement for both reconcile paths. An old
	// form is translated here, in memory only; the stored CR keeps its form,
	// templated bootstrap CRs included (this sits ABOVE the adoption guard on
	// purpose). See placement_canonicalize.go.
	if _, err := r.canonicalizePlacement(ctx, app); err != nil {
		return r.markFailed(ctx, app, ReasonInvalid, err.Error())
	}

	// #3370 — bootstrap-owned ADOPTION guard. A bootstrap-owned
	// Application (spec.bootstrap=true) is the canonical representation
	// a bootstrap-kit chart self-registered for its slot-installed
	// HelmRelease (e.g. shared-pg ← HR flux-system/bp-postgres-shared).
	// The install ALREADY exists and is owned by that HR — running the
	// normal reconcile would render + persist per-cluster HelmReleases
	// (`<app>-<cluster>` via render.HRNameFor) and commit per-region
	// manifests to Gitea, DUPLICATING the install. Adoption = skip every
	// render / fan-out / Gitea path and reconcile STATUS ONLY by
	// observing the owning HR's Ready condition. The guard sits BEFORE
	// ensureFinalizer so bootstrap-owned CRs never carry the controller
	// finalizer (their lifecycle is Helm's, not ours — a chart
	// uninstall must not wedge on our finalizer).
	if isBootstrapOwned(app) {
		return r.reconcileBootstrapOwned(ctx, app)
	}

	// Ensure finalizer is present.
	if err := r.ensureFinalizer(ctx, app); err != nil {
		return fmt.Errorf("ensure finalizer: %w", err)
	}

	r.Log.Info("reconcile",
		"name", app.GetName(),
		"namespace", app.GetNamespace(),
		"gen", app.GetGeneration())

	spec, err := parseSpec(app)
	if err != nil {
		return r.markFailed(ctx, app, ReasonInvalid, err.Error())
	}

	// 1. Resolve parent Environment.
	env, err := r.fetchEnvironment(ctx, spec.EnvironmentRef)
	if err != nil {
		if isNotFound(err) {
			return r.markPending(ctx, app, ReasonEnvironmentMissing,
				fmt.Sprintf("Environment %q not found", spec.EnvironmentRef))
		}
		return r.markDegraded(ctx, app, ReasonGiteaError,
			fmt.Sprintf("fetch Environment: %v", err))
	}

	envSpec, err := parseEnvSpec(env)
	if err != nil {
		return r.markFailed(ctx, app, ReasonInvalid,
			fmt.Sprintf("parent Environment %q has invalid spec: %v", spec.EnvironmentRef, err))
	}

	// 2. Resolve parent Organization.
	org, err := r.fetchOrganization(ctx, envSpec.OrganizationRef)
	if err != nil {
		if isNotFound(err) {
			return r.markPending(ctx, app, ReasonOrganizationMissing,
				fmt.Sprintf("Organization %q (referenced by Environment %q) not found",
					envSpec.OrganizationRef, spec.EnvironmentRef))
		}
		return r.markDegraded(ctx, app, ReasonGiteaError,
			fmt.Sprintf("fetch Organization: %v", err))
	}

	// 2.5 (#4936) — derive per-Org WordPress parameters the customer never
	// types. The console 'New instance' dialog + the marketplace funnel
	// collect neither `orgDomain` nor `adminUser`, so requiring them made
	// the WordPress Application fail configSchema admission below
	// (`missing properties: 'orgDomain','adminUser'`). The controller owns
	// the Org context (it just fetched the Organization CR), so it injects
	// orgDomain (the Org's public hostname) + adminUser.{email,displayName}
	// (the Org owner identity) into spec.Parameters here — BEFORE the step-6
	// validation + every render path, which all read spec.Parameters. No-op
	// for non-WordPress Blueprints and for values the operator set explicitly.
	own := spec.Parameters // as the Application holds them (step 6.1b)
	spec.Parameters = injectOrgDerivedParameters(spec.BlueprintName, org, spec.Parameters)

	// 2.6 — the registry the release values of this pass name. Unknown writes
	// nothing: the origin's host would go back into Git after the cutover.
	imageRegistry, err := r.imageRegistry()
	if upstreamwatch.Passes(err) {
		return err // passes by itself; the status stays as it is
	}
	if err != nil {
		return r.markDegraded(ctx, app, ReasonRegistryUnknown, err.Error())
	}

	// The identity values of every render path of this pass, and the
	// condition that names them or says why there are none.
	identity, identityCond := r.resolveOrgIdentity(org)

	// 3. Resolve Blueprint (try v1, fallback v1alpha1).
	bp, err := r.fetchBlueprint(ctx, spec.BlueprintName)
	if err != nil {
		if isNotFound(err) {
			return r.markPending(ctx, app, ReasonBlueprintMissing,
				fmt.Sprintf("Blueprint %q not found", spec.BlueprintName))
		}
		return r.markDegraded(ctx, app, ReasonGiteaError,
			fmt.Sprintf("fetch Blueprint: %v", err))
	}

	// 4. Validate the Blueprint version reference.
	if !semver.IsExact(spec.BlueprintVersion) {
		return r.markFailed(ctx, app, ReasonInvalid,
			fmt.Sprintf("blueprintRef.version %q is not an exact MAJOR.MINOR.PATCH semver",
				spec.BlueprintVersion))
	}

	// 4.5 (G93.2, Refs #2667) — derive effective placement when the
	// Application CR's spec.placement is empty. The Blueprint declares
	// its preferred single-region default + its preferred multi-region
	// default; the controller picks the right one based on the
	// Sovereign-wide BCP topology (SOVEREIGN_BCP_TOPOLOGY env, threaded
	// in via Config.SovereignBcpTopology by main.go). When operator
	// supplied spec.placement explicitly, this is a no-op.
	if spec.Placement == "" {
		spec.Placement = placement.EffectiveDefault(
			r.Cfg.SovereignBcpTopology,
			blueprintDefaultPlacement(bp),
			blueprintDefaultOnMultiRegion(bp),
		)
		r.Log.Info("derived effective placement from Blueprint defaults",
			"app", app.GetName(),
			"blueprint", spec.BlueprintName,
			"sovereignTopology", r.Cfg.SovereignBcpTopology,
			"effectivePlacement", spec.Placement)
	}

	// 5. Validate placement against Blueprint.placementSchema.modes.
	allowedModes := blueprintAllowedModes(bp)
	if !placement.AllowedByBlueprint(spec.Placement, allowedModes) {
		return r.markFailed(ctx, app, ReasonInvalid,
			fmt.Sprintf("placement %q not in Blueprint %q allowed modes %v",
				spec.Placement, spec.BlueprintName, allowedModes))
	}

	// 5.0.1 (ADR-0015 D6) — region-local volumes must be replicated before
	// the Application may span regions. Refused BEFORE anything renders.
	if rerr := regionlocal.Refusal(spec.BlueprintName, bp.Object, spec.Placement, len(spec.Regions)); rerr != nil {
		return r.markFailed(ctx, app, ReasonRegionLocalVolumeNotReplicated, rerr.Error())
	}

	// 5.1 (#3969) — validate the canonical desired-state placement
	// (spec.placement.targets[]) against the Blueprint capability gate.
	// This is the authoritative enforcement of the model invariants:
	// every target has a valid role; a Standby carries a Hot|Cold type; a
	// Primary carries none; ≥1 Primary when any target is declared; and
	// — the load-bearing gate — >1 Primary requires the Blueprint to
	// declare `placementCapability: multi-primary`, else the Application
	// moves to Ready=False, reason=MultiPrimaryNotSupported (DoD item 5).
	// When no targets are declared this is a no-op (the legacy posture
	// string drives the fan-out unchanged).
	spec.PlacementTargets = r.canonicalizeTargetClusters(spec.PlacementTargets)
	if len(spec.PlacementTargets) > 0 {
		capability := blueprintPlacementCapability(bp)
		desired := bpv1alpha1.Placement{
			Targets:           spec.PlacementTargets,
			OwnedDependencies: spec.OwnedDependencies,
		}
		if perr := bpv1alpha1.ValidatePlacement(desired, capability); perr != nil {
			var pe *bpv1alpha1.PlacementError
			reason := ReasonInvalidPlacement
			if errors.As(perr, &pe) {
				reason = pe.Reason
			}
			return r.markFailed(ctx, app, reason, perr.Error())
		}
	}

	// 5.5 (NET-223) — every release is placed on the region's host cluster.
	// A tier an older Application or Blueprint still names changes nothing;
	// it is logged once per object.
	r.logIgnoredTier(app)
	r.logIgnoredTier(bp)

	// 6.0. The settings are judged by the Blueprint of the version the
	// Application names. One whose settings are not known here is refused
	// when it is new or changed; what runs goes on as it is.
	judged, versionKnown := judgedBlueprint(bp, spec.BlueprintVersion)
	settings := condValue{}
	var unjudged []string // the settings of a version that is not known, which stand as they run
	if !versionKnown {
		bpSpec, _, _ := unstructured.NestedMap(judged.Object, "spec")
		persons := validate.NotThePlatforms(spec.BlueprintName, bpSpec, own)
		runs, standing, err := r.standsAsItRuns(ctx, app, spec.BlueprintName, spec.BlueprintVersion, own, persons)
		if err != nil {
			return r.markDegraded(ctx, app, ReasonGiteaError, fmt.Sprintf("judge the parameters: %v", err))
		}
		if !runs {
			return r.markFailed(ctx, app, ReasonVersionUnknown, validate.VersionNotKnown(spec.BlueprintName, spec.BlueprintVersion, bp.Object))
		}
		unjudged = append(persons, standing...)
		settings = condValue{Status: "Unknown", Reason: ReasonVersionUnknown, Message: versionNote(spec.BlueprintName, spec.BlueprintVersion)}
	}

	// 6. Validate parameters against the Blueprint configSchema.
	configSchema, _, _ := unstructured.NestedMap(judged.Object, "spec", "configSchema")
	rep, valErr := validate.Parameters(configSchema, spec.Parameters)
	if valErr != nil {
		return r.markDegraded(ctx, app, ReasonInvalid,
			fmt.Sprintf("Blueprint configSchema is malformed: %v", valErr))
	}
	var refused, standing []string // the parameters the schema does not name (6.1)
	if versionKnown {
		var err error
		if refused, standing, err = r.unnamedParameters(ctx, app, org, judged, envSpec.OrganizationRef, spec, imageRegistry); err != nil {
			return r.markDegraded(ctx, app, ReasonGiteaError, fmt.Sprintf("judge the parameters: %v", err))
		}
	}
	if !rep.Valid {
		runs, err := r.runsWithThem(ctx, app, spec.BlueprintName, spec.BlueprintVersion, own, rep.Errors)
		if err != nil {
			return r.markDegraded(ctx, app, ReasonGiteaError, fmt.Sprintf("judge the parameters: %v", err))
		}
		if !runs {
			msg := "parameters do not match Blueprint configSchema: " + strings.Join(rep.Errors, "; ")
			if len(refused) > 0 {
				msg += "; " + validate.UnnamedMessage(spec.BlueprintName, refused)
			}
			return r.markFailed(ctx, app, ReasonInvalid, msg)
		}
		settings = condValue{Status: "False", Reason: ReasonSettingNotOffered, Message: fmt.Sprintf("the Application runs on with parameters that the Blueprint %s does not take any more, and a change of them is refused: %s", spec.BlueprintName, strings.Join(rep.Errors, "; "))}
	}
	// 6.1. A parameter the schema does not name reaches no chart.
	if len(refused) > 0 {
		return r.markFailed(ctx, app, ReasonInvalid, validate.UnnamedMessage(spec.BlueprintName, refused))
	}
	if note := standingNote(spec.BlueprintName, standing); note != "" {
		settings = condValue{Status: "False", Reason: ReasonSettingNotOffered, Message: strings.TrimPrefix(settings.Message+"; "+note, "; ")}
	}
	// 6.1b (ADR-0078) — the rules of the console's door, for every way in.
	if reason, message, err := r.judgeOrigin(ctx, app, org, judged, spec.BlueprintName, own, unjudged...); err != nil {
		return r.markDegraded(ctx, app, ReasonGiteaError, fmt.Sprintf("judge where the Application comes from: %v", err))
	} else if reason != "" {
		return r.markFailed(ctx, app, reason, message)
	}

	// 6.2 — the first install waits for the sign-in its users go to.
	if reason, message, err := r.signInHold(ctx, app, org, bp, spec.Parameters, identityCond); err != nil {
		return r.markDegraded(ctx, app, ReasonSignInUnknown, err.Error()+"; it is read again by itself")
	} else if reason != "" {
		return r.markPending(ctx, app, reason, message)
	}

	// 6.5 (G117.6, Refs #2745) — Topology fan-out resolution.
	//
	// W1.B1 landed typed `Blueprint.spec.topology` (per-Blueprint BCP
	// declaration). When it's present, resolve the per-Application
	// topology choice (operator override > Blueprint default keyed on
	// Sovereign-region-count, locked decision #7) and fan out one
	// HelmRelease per cluster in the variant's PlacementSpec.Clusters[].
	// Each HR carries `LabelRole` + `LabelTopology` + `LabelApp` +
	// `LabelCluster` so observability + bp-continuum can query them.
	//
	// Backwards-compat: when `Blueprint.spec.topology` is absent
	// (legacy / substrate Blueprints not yet migrated to W1.B1), the
	// resolver is skipped and the existing per-region render path
	// continues to own the install. The new code path is additive.
	bpTopo := parseBlueprintTopology(bp)
	var perClusterFanout []*unstructured.Unstructured
	var perClusterStatus []map[string]interface{}
	// #3375 DoD-3 — capture the resolved topology choice + variant so the
	// per-app Continuum CR producer (reconcileContinuumCR, continuum.go)
	// can mint the DR contract AFTER placement.Resolve runs below. nil
	// variant / unset choice = no Blueprint topology, no DR CR.
	var resolvedTopoChoice bpv1alpha1.BcpTopology
	var resolvedTopoVariant *bpv1alpha1.TopologyVariant
	var continuumOwnerLabels map[string]string
	// #3969 §8c/§8d — the fan-out HR render now derives from the canonical
	// desired-state placement (`spec.placement.targets[]`) when it is
	// declared. The targets carry their own cluster IDs + Primary|Standby
	// roles, so we synthesize the fan-out variant straight from them
	// (placementVariantFromTargets) and feed the SAME proven render.FanoutHRs
	// path — the per-region HelmReleases now FOLLOW the desired-state
	// placement (provision-write / switchover / singleton→multi). The legacy
	// `Blueprint.spec.topology` → ResolveTopology path is the FALLBACK only
	// when no targets are declared (every pre-#3969 Application + the spine
	// producer that still stamps the legacy posture string). No new logic is
	// written against `Mode`/`BcpTopology` (§8d).
	fanoutFromTargets := len(spec.PlacementTargets) > 0
	if bpTopo != nil || fanoutFromTargets {
		// UAT row 60 (Refs #3375) — the operator's chosen posture lives in
		// `spec.placement(.mode)`, NOT `spec.topology`. The latter is an
		// OBJECT in the CRD, so parseSpec's NestedString read of it can only
		// ever be "" and ResolveTopology's operator-override branch was
		// unreachable from here: every Application resolved the Blueprint's
		// region-count default, which is how an explicitly hot-standby app
		// reached buildContinuumPlan as `singleton` and never armed a
		// Switchover. See topology_override.go for the full derivation.
		appTopo := topologyOverrideFromPlacement(spec.Placement, bpTopo)
		sovRegions := len(envSpec.Regions)
		var (
			choice  bpv1alpha1.BcpTopology
			variant *bpv1alpha1.TopologyVariant
		)
		if fanoutFromTargets {
			// §8c — desired-state targets drive the render. The capability
			// gate already ran above (step 5.1); here we only map the
			// targets onto the renderer's (choice, variant) inputs.
			capability := blueprintPlacementCapability(bp)
			// §13 — pass the Blueprint's declared topology so the synthetic
			// variant can carry the right replication backend forward into the
			// Continuum lease-witness arming (cnpg-pair vs stateless). bpTopo is
			// nil for the pure-#3969 placement-only path → stateless Promoter.
			choice, variant = placementVariantFromTargets(spec.PlacementTargets, capability, bpTopo)
			r.Log.Info("placement targets resolved (desired-state fan-out)",
				"app", app.GetName(),
				"blueprint", spec.BlueprintName,
				"choice", choice,
				"targets", len(spec.PlacementTargets),
				"clusters", placementClusters(variant))
		} else {
			// Legacy fallback — no desired-state targets; resolve the
			// per-Application topology choice off `Blueprint.spec.topology`.
			c, v, terr := topo.ResolveTopology(appTopo, bpTopo, sovRegions)
			if terr != nil {
				r.Log.Warn("topology resolution failed",
					"app", app.GetName(),
					"blueprint", spec.BlueprintName,
					"appTopology", appTopo,
					"sovereignRegions", sovRegions,
					"err", terr)
				// G117.6 acceptance: InvalidTopology must surface as
				// Ready=False, reason=InvalidTopology, phase=Failed.
				return r.markFailed(ctx, app, ReasonInvalidTopology, terr.Error())
			}
			choice, variant = c, v
			r.Log.Info("topology resolved",
				"app", app.GetName(),
				"blueprint", spec.BlueprintName,
				"choice", choice,
				"sovereignRegions", sovRegions,
				"clusters", placementClusters(variant))
		}

		// #3375 DoD-3 — remember the resolved topology so the per-app
		// Continuum CR producer (after placement.Resolve below) can mint
		// the DR contract. The variant captured here is the Blueprint-
		// derived one (pre instance-narrowing); the producer only reads
		// its switchover/replication blocks, which the instance narrowing
		// never touches.
		resolvedTopoChoice = choice
		resolvedTopoVariant = variant

		// FanoutHRs is a pure renderer — we collect the per-cluster HR
		// shape into status.perCluster[] so catalyst-api (G117.2-G117.4)
		// can serve GET /apps/{id}.perCluster[] without re-parsing the
		// Blueprint topology.
		//
		// G117.6a (Refs #2796) — each rendered HR lands in the
		// Application's own namespace with no kubeConfig block: the
		// region's own Flux installs it onto that region's host cluster
		// (ADR-0015 D1). A placement tier selects nothing (NET-223).
		if variant != nil && variant.Placement != nil && len(variant.Placement.Clusters) > 0 {
			// Source-ref + chart: read from Blueprint.spec.manifests
			// (same lookup as the per-region path below).
			fanoutSourceKind, _, _ := unstructured.NestedString(bp.Object, "spec", "manifests", "source", "kind")
			fanoutSourceRef, _, _ := unstructured.NestedString(bp.Object, "spec", "manifests", "source", "ref")
			// The Blueprint's word for its source is not Flux's word: the
			// one translation both render paths share (pkg/render).
			fanoutFluxKind, serr := render.FluxSourceKind(fanoutSourceKind, fanoutSourceRef)
			if serr != nil {
				return r.markDegraded(ctx, app, ReasonRenderError, fmt.Sprintf("topology fan-out: %v", serr))
			}

			// #3373 — Application.spec.placement.clusters narrows the
			// topology variant's PlacementSpec.Clusters for THIS
			// instance. Copy-on-write: the Blueprint-derived variant
			// is shared state and must not be mutated.
			fanoutVariant := narrowToStoredClusters(variant, spec.PlacementClusters)

			// #3370 — resolve spec.dependsOn[] backing refs to concrete
			// Flux HelmRelease edges. A bootstrap-owned backing instance
			// (shared-pg) resolves to its slot HR (spec.helmRelease,
			// e.g. flux-system/bp-postgres-shared); a controller-managed
			// backing instance resolves to the release it recorded in the
			// cluster's region (dependencyRelease). Unresolvable refs fall
			// back to the per-cluster convention so a late-created backing
			// CR still gates the consumer (Flux dependsOn on a missing HR =
			// wait, which is the correct conservative behaviour).
			//
			// ADR-0015 D3 — every leg's region, from the one registry,
			// in the order the Application picked its regions. An
			// instance that names its clusters (spec.placement.clusters)
			// names registry letters, so its legs keep that mapping.
			legRegionFor := r.regionFor(spec.PlacementTargets, pickedRegionsFor(spec))
			var fanoutDependsOnFor func(cluster string) []topo.HRDependsOn
			if len(spec.DependsOn) > 0 {
				appNamespace := app.GetNamespace()
				dependsOnRefs := spec.DependsOn
				fanoutDependsOnFor = func(cluster string) []topo.HRDependsOn {
					out := make([]topo.HRDependsOn, 0, len(dependsOnRefs))
					for _, d := range dependsOnRefs {
						ns := d.Namespace
						if ns == "" {
							ns = appNamespace
						}
						target, terr := r.Dynamic.Resource(ApplicationGVR).Namespace(ns).
							Get(ctx, d.Name, metav1.GetOptions{})
						if terr != nil {
							target = nil
						}
						if target != nil && isBootstrapOwned(target) {
							thn, _, _ := unstructured.NestedString(target.Object, "spec", "helmRelease", "name")
							thns, _, _ := unstructured.NestedString(target.Object, "spec", "helmRelease", "namespace")
							if thn != "" {
								if thns == "" {
									thns = "flux-system"
								}
								out = append(out, topo.HRDependsOn{Name: thn, Namespace: thns})
								continue
							}
						}
						if name, ok := dependencyRelease(target, d.Name, cluster, legRegionFor(cluster), r.Cfg.Regions.Canonical); ok {
							out = append(out, topo.HRDependsOn{Name: name, Namespace: ns})
						}
					}
					return out
				}
			}

			// #3375 DoD-3 — same owner labels on the per-app Continuum CR.
			continuumOwnerLabels = fanoutOwnerLabels(envSpec, app)

			// #4589 — the topology fan-out path must carry the SAME merged
			// values as the non-fanout per-region path below
			// (validate.Merge(bpManifestsValues, spec.Parameters)): the Blueprint's
			// manifests.values overlaid with the per-Org spec.Parameters.
			// Without this, singleton/active fan-out HRs render with chart
			// defaults ONLY — httpRoute.hostnames + sovereignFqdn drop, the
			// bp-oidc-gate companion fails closed, and zero-click SSO never
			// lands on a fresh Org. (agnstar only appeared to work because its
			// stale pre-#4556 non-fanout HR still carried these values; a fresh
			// Org exposed the gap — see #4589 / deeper cause of #4556 item-1.)
			// bpManifestsValues is declared later (non-fanout scope), so the
			// fan-out path reads it from the Blueprint object directly here.
			fanoutManifestsValues, _, _ := unstructured.NestedMap(bp.Object, "spec", "manifests", "values")

			// #3988 — same "declared later in non-fanout scope" situation as
			// fanoutManifestsValues above: the Blueprint's #4246 disableWait
			// opt-out was read only by the legacy per-region generator, which
			// fanoutOwnsInstall suppresses, so on this path it was dropped.
			fanoutDisableWait, _, _ := unstructured.NestedBool(bp.Object, "spec", "manifests", "helmRelease", "disableWait")
			fanoutInstallRetries := r.Cfg.HelmReleaseInstallRetries
			fanoutUpgradeRetries := r.Cfg.HelmReleaseUpgradeRetries

			hrs, ferr := topo.FanoutHRs(topo.FanoutInputs{
				Endpoints:     r.resolveAppEndpoints(app, bp, org, envSpec.OrganizationRef),
				Identity:      identity,
				AppName:       app.GetName(),
				Existing:      recordedReleaseNames(app),
				AppNamespace:  app.GetNamespace(),
				Topology:      choice,
				Variant:       fanoutVariant,
				Chart:         firstNonEmpty(blueprintChart(bp), spec.BlueprintName),
				ChartVersion:  spec.BlueprintVersion,
				SourceRefName: ifEmpty(fanoutSourceRef, r.Cfg.CatalogSourceRef),
				// #4079 — a Blueprint that omits spec.manifests.source.kind
				// gets HelmRepository, the kind of the catalog source.
				SourceRefKind:      fanoutFluxKind,
				SourceRefNamespace: r.Cfg.SourceNamespace,
				RegionFor:          legRegionFor,
				DependsOnFor:       fanoutDependsOnFor,
				IntervalSeconds:    r.Cfg.HelmReleaseIntervalSeconds,
				// #3988 (UAT row 222) — without these three the rendered HR
				// inherits helm-controller's 5m timeout and retries=0, so a
				// per-Org Application that needs longer than 5m to install
				// fails once with `context deadline exceeded` and is then
				// Stalled/RetriesExceeded forever. Measured live on a test Sovereign.
				TimeoutSeconds: r.Cfg.HelmReleaseTimeoutSeconds,
				InstallRetries: &fanoutInstallRetries,
				UpgradeRetries: &fanoutUpgradeRetries,
				DisableWait:    fanoutDisableWait,
				// An agent may have named this Application, so its release
				// takes over nothing that stands.
				DisableTakeOwnership: projectmark.Marked(app),
				OwnerLabels:          fanoutOwnerLabels(envSpec, app),
				// #4589 — per-Org params (httpRoute.hostnames, sovereignFqdn,
				// oidcGate, …) merged OVER the Blueprint manifests.values,
				// mirroring the non-fanout path so the fan-out HR is
				// parameter-complete and the SSO gate renders.
				Values: withoutContractValues(imageRegistry.RewriteValues(validate.Merge(fanoutManifestsValues, spec.Parameters))),
			})
			if ferr != nil {
				// Render-error path — surface as Degraded so the
				// reconciler retries (matches the existing
				// RenderError shape for the legacy per-region path).
				return r.markDegraded(ctx, app, ReasonRenderError,
					fmt.Sprintf("topology fan-out: %v", ferr))
			}
			topo.SortHRsForReconcile(hrs)
			perClusterFanout = hrs
			// ADR-0015 D1 — the HRs are NOT applied here. They are committed
			// below, one file per region, and each region's Flux applies its
			// own file (step 9).

			// #4282 — seed each per-cluster row with the HR's authored
			// namespace + a provisional "Provisioning" status. The status
			// is NOT left hardcoded: the §10 HR readback below
			// (observeRegionHelmReleases) flips each row to "Ready" once its
			// per-cluster HelmRelease reports Ready=True, so a vCluster-placed
			// Application (whose Cluster CR #4398 routes host-side) rolls up
			// out of Provisioning the same way the single-HR host path does.
			// The namespace is captured because a fan-out HR is authored in
			// its WriteNamespace (host app-ns for #4398 CNPG routing, or the
			// vCluster host-ns for the legacy pivot) — the readback must GET
			// it where it was actually written, not always app.GetNamespace().
			for i, s := range topo.PerClusterStatusesFor(hrs) {
				hrNamespace := app.GetNamespace()
				if i < len(hrs) {
					if ns := hrs[i].GetNamespace(); ns != "" {
						hrNamespace = ns
					}
				}
				pcs := map[string]interface{}{
					"cluster":   s.Cluster,
					"role":      s.Role,
					"hr":        s.HR,
					"namespace": hrNamespace,
					"region":    s.Region,
					"status":    PhaseProvisioning,
				}
				perClusterStatus = append(perClusterStatus, pcs)
			}
		}
	}
	_ = perClusterFanout // status writer reads perClusterStatus; this var is the typed-shape audit trail

	// #4556 Item 1 — when the topology fan-out produced HRs, those HRs ARE
	// the install (exactly one for a singleton, N for an active-hot-standby
	// cnpg-pair) and the reconciler already upserted them host-side above.
	// The legacy per-region render+commit path below ALSO renders the same
	// logical install under the bare `<app>` name and delivers it via a
	// GitRepository + per-region Kustomization — so a topology/targets-driven
	// Application was getting BOTH `<app>` AND `<app>-<cluster>` HelmReleases,
	// double-consuming the Org plan quota (live: `agenity` + `agenity-rtz-a`
	// both 1/1 on the agnstar Org). Honour the line-783 contract — "when the
	// fan-out runs, the per-region path must NOT also own the install" — by
	// suppressing the per-region render+commit + the host Flux bootstrap that
	// delivers the duplicate. Status observation already targets the fan-out
	// HRs via fanoutHRRefs (built from perClusterStatus), so nothing else
	// changes. The predicate never touches the fan-out loop itself, so the
	// cnpg-pair N>1 fan-out is unaffected; legacy / substrate / no-topology
	// Applications (perClusterFanout empty) keep the per-region path as their
	// SOLE install path, byte-identical to before.
	fanoutOwnsInstall := len(perClusterFanout) > 0

	// 7. Resolve placement → per-region work plan.
	plan, err := placement.Resolve(spec.Placement, spec.Regions)
	if err != nil {
		return r.markFailed(ctx, app, ReasonInvalid, err.Error())
	}

	// 7.5 (#3375 DoD-3) — mint the per-app Continuum DR contract.
	//
	// Now that BOTH the topology variant (captured above from the fan-out
	// resolver) AND the placement plan (primary + standby regions) are
	// resolved, produce one Continuum.dr.openova.io/v1 CR per DR-capable
	// Application so `kubectl get continuums.dr.openova.io -A` shows a
	// per-app row (dr-grafana, dr-sso-bridge) and the continuum-controller
	// (slot 62) has a real DR contract for EVERY DR app — not just the
	// cnpg-pair (which mints its own CR from its chart). A singleton /
	// active-active / single-region app, or a Blueprint variant with no
	// switchover mechanism, produces NO CR (the buildContinuumPlan gate).
	if continuumOwnerLabels == nil {
		continuumOwnerLabels = fanoutOwnerLabels(envSpec, app)
	}
	// continuumRef carries the `<ns>/<name>` of any per-app Continuum CR
	// minted below onto the status write at the end of Reconcile (#4416 —
	// the back-pointer that closes the #4212 round-trip). Empty for a non-DR
	// app (no CR produced).
	//
	// ADR-0015 D8: the Continuum is delivered from Git with the region files
	// (region_continuum.go), not created by API; a topology downgrade drops
	// it from those files. The controller writes and deletes no Continuum
	// (ADR-0027 R8): a Continuum created through the API before D8 is left
	// as it is.
	continuumRef := ""
	cPlan, governed := buildContinuumPlan(app.GetNamespace()+"/"+app.GetName(),
		resolvedTopoChoice, resolvedTopoVariant, plan, continuumOwnerLabels)
	if governed {
		continuumRef = app.GetNamespace() + "/" + ContinuumNameFor(app.GetName())
	}

	// 8. Resolve the per-Org repo the per-region files are committed to
	//    (ADR-0015 D1). The organization-controller creates it and commits
	//    every region's Flux objects that reconcile its `regions/<id>/apps`
	//    folders; EnsureRepo here is an idempotent find-or-create so an
	//    Application racing its Organization's first reconcile converges.
	orgSlug := envSpec.OrganizationRef
	if s, _, _ := unstructured.NestedString(org.Object, "spec", "slug"); s != "" {
		orgSlug = s
	}
	tenantRepo := r.Cfg.TenantRepoName
	const tenantBranch = "main"
	if _, err := r.Gitea.EnsureRepo(ctx, orgSlug, tenantRepo,
		"vCluster + tenant manifests reconciled by Flux on the host cluster",
		true); err != nil {
		if r.GiteaErrors != nil && r.GiteaErrors.IsOrgNotFound(err) {
			return r.markPending(ctx, app, ReasonOrgGiteaMissing,
				fmt.Sprintf("Gitea Org %q does not exist; organization-controller (C1) creates it",
					orgSlug))
		}
		return r.markDegraded(ctx, app, ReasonGiteaError, fmt.Sprintf("EnsureRepo: %v", err))
	}

	// 9. Per-region render. The fan-out above already rendered its legs;
	//    a Blueprint with no topology and no targets renders the single
	//    bare `<app>` HelmRelease per planned region here. Both paths end
	//    in the SAME list of region-labelled HelmReleases.
	bpManifestsValues, _, _ := unstructured.NestedMap(bp.Object, "spec", "manifests", "values")
	bpSourceKind, _, _ := unstructured.NestedString(bp.Object, "spec", "manifests", "source", "kind")
	bpSourceRef, _, _ := unstructured.NestedString(bp.Object, "spec", "manifests", "source", "ref")
	bpChart, _, _ := unstructured.NestedString(bp.Object, "spec", "manifests", "chart")
	bpDigest, _, _ := unstructured.NestedString(bp.Object, "status", "ociDigest")
	// #4246 — Blueprint authors set spec.manifests.helmRelease.disableWait=true
	// for charts whose workload Pod gates on a value populated by one of the
	// chart's OWN post-install/post-upgrade Helm hooks.
	bpDisableWait, _, _ := unstructured.NestedBool(bp.Object, "spec", "manifests", "helmRelease", "disableWait")

	deliveries := append([]*unstructured.Unstructured(nil), perClusterFanout...)
	regionStatuses := make([]map[string]interface{}, 0, len(plan.Regions))
	// The legacy plan's regions resolved to canonical ids (ADR-0015 D3).
	planRegionIDs := make([]string, 0, len(plan.Regions))
	if !fanoutOwnsInstall {
		for _, rp := range plan.Regions {
			id, rerr := r.Cfg.Regions.Canonical(rp.Name)
			if rerr != nil {
				return r.markFailed(ctx, app, ReasonInvalid,
					fmt.Sprintf("placement region %q: %v", rp.Name, rerr))
			}
			planRegionIDs = append(planRegionIDs, id)
		}
	}
	appEndpoints := r.resolveAppEndpoints(app, bp, org, envSpec.OrganizationRef)

	for i, rp := range plan.Regions {
		regionStatuses = append(regionStatuses, map[string]interface{}{
			"name":               rp.Name,
			"role":               rp.Role,
			"replicas":           int64(replicasFor(rp.Standby, spec.Parameters)),
			"ready":              int64(0),
			"lastTransitionTime": time.Now().UTC().Format(time.RFC3339),
		})
		// #4556 Item 1 — the fan-out already owns the install; rendering
		// the bare `<app>` HR as well would double-consume the Org quota.
		if fanoutOwnsInstall {
			continue
		}
		self := planRegionIDs[i]
		// placement.Resolve puts the primary first (active-active: every
		// region is active; the first is named primary).
		primary := planRegionIDs[0]
		merged := topo.WithTopologyContract(withoutContractValues(imageRegistry.RewriteValues(validate.Merge(bpManifestsValues, spec.Parameters))), topo.TopologyContract{
			Mode:         plan.Mode,
			Self:         self,
			Primary:      primary,
			Peers:        regions.Peers(self, planRegionIDs),
			AppName:      app.GetName(),
			AppNamespace: app.GetNamespace(),
			Endpoints:    appEndpoints,
			Identity:     identity,
		})
		out, err := render.Render(render.Inputs{
			AppName: app.GetName(),
			// AppNamespace = the Application CR's own namespace; the
			// rendered HelmRelease's spec.targetNamespace resolves here
			// (qa-loop iter-10 Fix #44).
			AppNamespace:     app.GetNamespace(),
			Org:              envSpec.OrganizationRef,
			EnvType:          envSpec.EnvType,
			Region:           self,
			PlacementRole:    rp.Role,
			Standby:          rp.Standby,
			BlueprintName:    spec.BlueprintName,
			BlueprintVersion: spec.BlueprintVersion,
			SourceKind:       ifEmpty(bpSourceKind, "HelmRepository"), // #4079 default
			SourceRef:        ifEmpty(bpSourceRef, r.Cfg.CatalogSourceRef),
			Chart:            bpChart,
			Values:           merged,
			SourceNamespace:  r.Cfg.SourceNamespace,
			IntervalSeconds:  r.Cfg.HelmReleaseIntervalSeconds,
			TimeoutSeconds:   r.Cfg.HelmReleaseTimeoutSeconds,
			InstallRetries:   r.Cfg.HelmReleaseInstallRetries,
			UpgradeRetries:   r.Cfg.HelmReleaseUpgradeRetries,
			OwnerAppUID:      string(app.GetUID()),
			OwnerAppGen:      app.GetGeneration(),
			DisableWait:      bpDisableWait,

			DisableTakeOwnership: projectmark.Marked(app),
		})
		if err != nil {
			return r.markDegraded(ctx, app, ReasonRenderError,
				fmt.Sprintf("render region %q: %v", self, err))
		}
		hr, err := render.ParseHelmRelease(out.HelmReleaseYAML)
		if err != nil {
			return r.markDegraded(ctx, app, ReasonRenderError,
				fmt.Sprintf("render region %q: %v", self, err))
		}
		labels := hr.GetLabels()
		if labels == nil {
			labels = map[string]string{}
		}
		for k, v := range fanoutOwnerLabels(envSpec, app) {
			labels[k] = v
		}
		labels[topo.LabelApp] = app.GetName()
		labels[topo.LabelRegion] = self
		hr.SetLabels(labels)
		deliveries = append(deliveries, hr)
	}

	// 9b. Commit one file per region to the Org repo (ADR-0015 D1). Every
	//     region of the Sovereign is visited: a region in the placement gets
	//     its file, a region outside it has any earlier file removed, in one
	//     commit that is byte-equal idempotent — so a placement change moves an
	//     Application between regions by Git alone, and each region's Flux
	//     prunes what left it. Every HelmRelease names its Application in
	//     two labels: the controller's HelmRelease watch maps a change of
	//     the release to exactly this Application by them.
	regionfile.SetApplicationOwner(deliveries, app.GetName(), app.GetNamespace())
	// SEC-330: the Sovereign's store listener stage, the one value every store
	// client's address derives from. Written here, where the fan-out's and the
	// per-region releases are one list, so no render path can leave it out.
	if serr := render.SetListenerStage(deliveries, r.Cfg.OpenBaoListenerStage); serr != nil {
		return r.markDegraded(ctx, app, ReasonRenderError, serr.Error())
	}
	// ADR-0027 R9: a name with a DNS item has one writer, bp-powerdns. The
	// releases say so before they are committed, else external-dns adds a
	// record of one region beside the item's.
	dnsRegions := planRegionIDs
	if fanoutOwnsInstall {
		// The regions the fan-out delivers to, in the placement's order.
		placed := make([]string, 0, len(plan.Regions))
		for _, rp := range plan.Regions {
			if id, rerr := r.Cfg.Regions.Canonical(rp.Name); rerr == nil {
				placed = append(placed, id)
			}
		}
		ids, rerr := fanoutRegionIDs(r.Cfg.Regions, perClusterFanout, placed)
		if rerr != nil {
			return r.markFailed(ctx, app, ReasonInvalid, fmt.Sprintf("DNS items: %v", rerr))
		}
		dnsRegions = ids
	}
	dnsDomain := orgPublicDomain(org, r.Cfg.SovereignFQDN)
	held, herr := r.dnsItemsHoldNames(ctx, appDNSItems(appEndpoints, dnsDomain, "", dnsRegions), dnsRegions)
	if herr != nil {
		return r.markDegraded(ctx, app, ReasonGiteaError, fmt.Sprintf("DNS items: %v", herr))
	}
	if held {
		if werr := render.SetRouteDNSWriter(deliveries); werr != nil {
			return r.markDegraded(ctx, app, ReasonRenderError, werr.Error())
		}
	}
	// Every release runs as the account of its own namespace, on both render
	// paths. The account is committed first, just before the files.
	if aerr := topo.SetReleaseAccount(deliveries, app.GetNamespace()); aerr != nil {
		return r.markDegraded(ctx, app, ReasonRenderError, aerr.Error())
	}
	files, ferr := topo.RegionFiles(deliveries)
	if ferr != nil {
		return r.markDegraded(ctx, app, ReasonRenderError, ferr.Error())
	}
	// Every release rides with its fence: its pods open no other release and
	// no other database of the namespace. An own name that could not be read
	// is retried, and nothing is committed until it is known.
	files, ferr = r.withReleaseFences(ctx, app, bp, spec, deliveries, files)
	if ferr != nil {
		return ferr
	}
	// The bucket of a database's backup reaches the release by one Secret of
	// the database operator, never by a value (docs/adr/0053).
	files, ferr = withBackupStores(files)
	if ferr != nil {
		return r.markDegraded(ctx, app, ReasonRenderError, ferr.Error())
	}
	if err := r.commitReleaseAccount(ctx, app.GetNamespace(), orgSlug, tenantRepo, tenantBranch, files); err != nil {
		return r.markDegraded(ctx, app, ReasonGiteaError, err.Error())
	}
	if governed {
		// ADR-0015 D8 — the Continuum rides in every region file, and the
		// transition fields Continuum committed are kept.
		files, ferr = withRegionContinuum(files, r.Cfg.Regions.IDs(), app.GetName(), app.GetNamespace(), transitionGovernance{
			plan: cPlan, repoOwner: orgSlug, repoName: tenantRepo, branch: tenantBranch, dependsOn: spec.DependsOn,
			layout: regionfile.OrgLayout,
		})
		if ferr != nil {
			return r.markDegraded(ctx, app, ReasonRenderError, ferr.Error())
		}
		if err := r.commitGovernedRegionFiles(ctx, app, orgSlug, tenantRepo, tenantBranch, regionfile.OrgLayout, files); err != nil {
			if errors.Is(err, errRegionFileMoved) {
				return err // requeue (backoff) without marking the Application Degraded
			}
			return r.markDegraded(ctx, app, ReasonGiteaError, err.Error())
		}
	} else if err := r.commitRegionFiles(ctx, app, orgSlug, tenantRepo, tenantBranch, files); err != nil {
		return r.markDegraded(ctx, app, ReasonGiteaError, err.Error())
	}

	// 9b'. ADR-0027 R9 — the DNS items of the Application: one per name
	//      below the public domain of its Organization when it is placed in two or more regions, the Primary the region
	//      files name first, in the one file of the fleet repository that
	//      bp-powerdns reads. A placement of one region removes them.
	dnsPrimary := ""
	if len(dnsRegions) > 0 {
		dnsPrimary = dnsRegions[0]
	}
	if governed {
		dnsPrimary = r.filesPrimary(ctx, orgSlug, tenantRepo, tenantBranch, regionfile.OrgLayout, app.GetName(), dnsRegions)
	}
	dnsNote, err := r.syncAppDNSItems(ctx, org, app.GetNamespace()+"/"+app.GetName(), forOrganization(org, appDNSItems(appEndpoints, dnsDomain, dnsPrimary, dnsRegions)), dnsRegions)
	if err != nil {
		if errors.Is(err, errRegionFileMoved) {
			return err // requeue (backoff) and read the file again
		}
		return r.markDegraded(ctx, app, ReasonGiteaError, fmt.Sprintf("DNS items: %v", err))
	}

	// 9c. Retire this Application's pre-ADR-0015 imperative delivery in
	//     this region (the per-Application GitRepository/Kustomization pair
	//     and HelmReleases upserted for other regions' legs). Idempotent;
	//     a no-op once retired.
	if err := r.retireImperativeDelivery(ctx, app, files); err != nil {
		return r.markDegraded(ctx, app, ReasonGiteaError,
			fmt.Sprintf("retire pre-ADR-0015 delivery: %v", err))
	}

	// 10. Observe the downstream HelmRelease so the Application's
	//     status.phase tracks the actual workload-install lifecycle, not
	//     just the controller-side commit step. qa-loop iter-11 Fix #45
	//     Cluster-B root cause: prior to this loop the controller hard-
	//     coded `Phase: PhaseProvisioning` on every reconcile pass and
	//     never re-observed the per-region HRs that Flux installs as
	//     work-product of the Kustomization. The Application CR sat at
	//     `Provisioning` indefinitely even after `kubectl get hr -n
	//     <appNs> <appName>` was Ready=True for hours — the operator
	//     UI couldn't pivot to the Ready dashboard, the matrix-asserted
	//     terminal phase never arrived, and TC-066 / TC-100 / TC-104 /
	//     TC-113 stayed FAIL.
	//
	//     We poll the HR per region (cheap; in-cluster GET) and roll up
	//     the readiness signal. The roll-up rule:
	//       * any region HR Ready=True       → phase=Ready
	//       * any region HR Ready=False      → phase=Degraded
	//       * any region HR not yet present  → phase=Provisioning
	//     This stays consistent with the CRD's enum (Pending |
	//     Provisioning | Ready | Degraded | Failed | Uninstalling) and
	//     matches the matrix-author assertion in TC-066's must_contain
	//     ("Ready").
	// #4282 — the topology fan-out (placement.Clusters, e.g. a per-Org
	// bp-postgres routed host-side by #4398) names each per-cluster HR
	// `<app>-<cluster>` (HRNameFor), NOT the bare `<app>` the single-HR
	// host path uses, and authors it in the HR's WriteNamespace (the host
	// app-ns for #4398 CNPG routing, or the vCluster host-ns for the legacy
	// pivot). The phase rollup must observe the ACTUAL fan-out HR names IN
	// THEIR AUTHORED NAMESPACE or it GETs `<app>` (or the wrong ns)
	// → NotFound → the Application is pinned at Provisioning forever even
	// though `w4282-pg-rtz-a` is Ready=True. perClusterStatus carries the
	// real names + namespaces (seeded above); pass them in.
	//
	// ADR-0015 D1 — only the legs THIS region's Flux applies are observable
	// here; another region's legs are applied and observed by that region.
	fanoutHRRefs := make([]hrRef, 0, len(deliveries))
	for _, hr := range deliveries {
		region := hr.GetLabels()[topo.LabelRegion]
		if !r.observesRegion(region) {
			continue
		}
		ns := hr.GetNamespace()
		if ns == "" {
			ns = app.GetNamespace()
		}
		fanoutHRRefs = append(fanoutHRRefs, hrRef{name: hr.GetName(), namespace: ns, region: region})
	}
	hrPhase, hrReason, hrMessage, perHRReady := r.observeRegionHelmReleases(ctx, app, plan, fanoutHRRefs)
	regionStatuses = mergeRegionReadiness(regionStatuses, hrPhase, plan, ctx, r, app)

	// #4282 — flip each per-cluster row's status from the provisional
	// "Provisioning" seed to the HR's observed readiness so the console's
	// per-cluster view (and any consumer rolling up perCluster[].status)
	// reflects the live HelmRelease, not a hardcoded placeholder. A row
	// with no live HR yet (NotFound) stays Provisioning.
	for _, pcs := range perClusterStatus {
		n, _ := pcs["hr"].(string)
		switch perHRReady[n] {
		case "True":
			pcs["status"] = PhaseReady
		case "False":
			pcs["status"] = PhaseDegraded
		}
	}

	// 11. Status update — phase derived from observed HR readiness,
	//     fall back to Provisioning when no signal is available yet.
	giteaRepo := fmt.Sprintf("%s/%s/%s",
		strings.TrimRight(r.Cfg.GiteaPublicURL, "/"),
		orgSlug, tenantRepo)
	finalPhase := hrPhase
	finalReady := "True"
	finalReason := ReasonReconciled
	// #5513 — the region count in the status message MUST derive from the
	// EFFECTIVE materialised per-cluster set, NEVER from the DECLARED
	// plan.Regions. An active-hot-standby provision whose fan-out collapses
	// to a single cluster (e.g. an empty region label — root cause tracked
	// in the placement/object-model chain, #5476) materialises ONE
	// HelmRelease while spec.placement still names two regions. The old code
	// read len(plan.Regions)=2 and fabricated "installed across 2 region(s)"
	// over a single HelmRelease — a DR posture that does not exist. When the
	// topology fan-out owns the install, perClusterStatus carries exactly the
	// HRs that were actually rendered (one row per materialised cluster), so
	// it is the same source the per-cluster table renders — the claim can
	// never exceed reality. The legacy single-HR host path (no fan-out) keeps
	// len(plan.Regions), byte-identical to before.
	effectiveRegions := len(plan.Regions)
	if fanoutOwnsInstall {
		effectiveRegions = len(perClusterStatus)
	}
	finalMessage := fmt.Sprintf("Application %s/%s reconciled into %d region(s)", app.GetNamespace(), app.GetName(), effectiveRegions)
	if finalPhase == "" {
		finalPhase = PhaseProvisioning
	}
	switch finalPhase {
	case PhaseDegraded:
		finalReady = "False"
		finalReason = hrReason
		finalMessage = hrMessage + r.awaitSharedBindings(ctx, app, fanoutHRRefs)
	case PhaseProvisioning:
		// ADR-0015 D7 — Provisioning means the downstream HelmRelease(s)
		// have not reported Ready yet. Before D7 this published Ready=True
		// ("we did our part, Flux will apply"), which is how an app that
		// never came up read Ready in every rollup. Not-yet-known is
		// Unknown, never True.
		finalReady = "Unknown"
		finalReason = ReasonProgressing
		finalMessage = fmt.Sprintf("Application %s/%s committed into %d region(s); waiting for the downstream HelmRelease(s) to report Ready",
			app.GetNamespace(), app.GetName(), effectiveRegions) + r.awaitSharedBindings(ctx, app, fanoutHRRefs)
	case PhaseReady:
		finalReady = "True"
		finalReason = ReasonReconciled
		finalMessage = fmt.Sprintf("Application %s/%s installed across %d region(s); Ready=True from downstream HelmRelease(s)",
			app.GetNamespace(), app.GetName(), effectiveRegions) + backupNotice(app)
	}

	// #5955 (generalises #5513) — a downstream HelmRelease Ready=True means
	// "Helm applied the manifests and the apiserver ACCEPTED them", NOT "the
	// workload came up". Anything that fails AFTER admission leaves the HR
	// legitimately Ready over a dead workload, so readiness derived solely
	// from HelmRelease readiness paints a green badge over nothing. Walked
	// live on a test Sovereign: uat-ahs-pg reported "installed across 2 region(s);
	// Ready=True from downstream HelmRelease(s)" while its backing CNPG
	// Cluster carried status.conditions[Ready]=False with status.readyInstances
	// absent entirely — on 2 of 2 per-Org Postgres clusters.
	//
	// observeBackingReadiness consults the BACKING RESOURCE'S OWN readiness
	// signal (the standard status.conditions[type=Ready]) across a registry of
	// backing kinds, and returns three states, never two:
	//
	//   backingReady        → nothing to do (also the answer when the
	//                         Application has no backing of a registered kind,
	//                         so the common case reaches Ready unchanged).
	//   backingNotReady     → the backing was READ and says it is not ready →
	//                         Degraded / Ready=False. A verdict.
	//   backingUnobservable → the backing could not be read (Forbidden,
	//                         timeout, API error) or published no readiness →
	//                         Ready="Unknown". Explicitly unverifiable, NEVER
	//                         a silent pass. #5513's gate collapsed this state
	//                         into "healthy", which is why it could not fail
	//                         on a Sovereign whose controller SA has no grant
	//                         on the backing kind — the shape seen live on a test Sovereign.
	if finalReady == "True" {
		switch v := r.observeBackingReadiness(ctx, app, perClusterStatus); v.state {
		case backingNotReady:
			finalPhase = PhaseDegraded
			finalReady = "False"
			finalReason = v.reason
			finalMessage = fmt.Sprintf(
				"Application %s/%s: %s; not reporting Ready",
				app.GetNamespace(), app.GetName(), v.detail)
		case backingUnobservable:
			// Not Degraded — we have no evidence of failure, only an absence
			// of evidence of health. Provisioning + Ready=Unknown is the
			// honest pairing: the Application has not been shown to be up.
			finalPhase = PhaseProvisioning
			finalReady = "Unknown"
			finalReason = ReasonBackingUnverifiable
			finalMessage = fmt.Sprintf(
				"Application %s/%s: backing-resource readiness could not be verified — %s; reporting Ready=Unknown rather than assuming healthy",
				app.GetNamespace(), app.GetName(), v.detail)
		}
	}
	// ADR-0015 D7 — the functional Serving probe (endpoint answers through
	// the region's gateway; a sync-required database has its synchronous
	// standby). Always observed so the condition is published in every
	// state; it gates Ready only once HR + backing are Ready. Ready =
	// HR Ready ∧ backing Ready ∧ Serving, reason/message of the FIRST
	// failing input verbatim. NoFunctionalProbeDeclared alone does not gate.
	serving := r.observeServing(ctx, app, bp, plan, perClusterStatus)
	if finalReady == "True" && serving.aggregate.Reason != ReasonNoFunctionalProbe {
		switch serving.aggregate.Status {
		case "False":
			finalPhase = PhaseDegraded
			finalReady = "False"
			finalReason = serving.aggregate.Reason
			finalMessage = serving.aggregate.Message
		case "Unknown":
			finalPhase = PhaseProvisioning
			finalReady = "Unknown"
			finalReason = serving.aggregate.Reason
			finalMessage = serving.aggregate.Message
		}
	}
	regionStatuses = withRegionServing(regionStatuses, serving)
	if dnsNote != "" {
		finalMessage = strings.TrimPrefix(finalMessage+"; "+dnsNote, "; ")
	}
	if settings.Message != "" {
		finalMessage = strings.TrimPrefix(finalMessage+"; "+settings.Message, "; ")
	}
	su := statusUpdate{
		Phase:         finalPhase,
		PrimaryRegion: plan.PrimaryRegion,
		Regions:       regionStatuses,
		Serving:       &serving.aggregate,
		Identity:      &identityCond,
		Settings:      &settings,
		Released:      settingDigests(spec.BlueprintName, own),
		GiteaRepo:     giteaRepo,
		Installed: map[string]interface{}{
			"name":    spec.BlueprintName,
			"version": spec.BlueprintVersion,
			"digest":  bpDigest,
		},
		Reason:           finalReason,
		Message:          finalMessage,
		Ready:            finalReady,
		LastReconciledAt: time.Now().UTC().Format(time.RFC3339),
		PerCluster:       perClusterStatus,
	}

	// #3373 — surface the EFFECTIVE placement (post-resolution) so the
	// console reflects the Git-committed truth without re-deriving it.
	// Every release is on the region's host cluster (NET-223), whatever
	// tier an older object still names.
	statusRegions := make([]interface{}, 0, len(spec.Regions))
	for _, rg := range spec.Regions {
		statusRegions = append(statusRegions, rg)
	}
	su.Placement = map[string]interface{}{
		"vcluster": bpv1alpha1.VClusterHost,
		"source":   "host-default",
		"regions":  statusRegions,
	}
	if len(spec.PlacementClusters) > 0 {
		clusters := make([]interface{}, 0, len(spec.PlacementClusters))
		for _, c := range spec.PlacementClusters {
			clusters = append(clusters, c)
		}
		su.Placement["clusters"] = clusters
	}

	// #4601 — fold the EFFECTIVE per-region DR placement projection onto the
	// #3373 status.placement object so the per-app Topology DR strip can
	// render the primary↔standby split (UAT rows 51/52/55/56/57). The
	// resolved plan already carries the static primary + standbys; when this
	// app minted a per-app Continuum (continuumRef non-empty) we read its
	// live status to override the primary with the lease holder + surface
	// replicationLagSeconds/leaseHeld. The DR keys are ADDITIVE — they never
	// overwrite the {vcluster,source,regions,clusters} keys above. Read-only:
	// this REPORTS placement, it never changes which region is primary.
	if dr := r.placementProjectionForPlan(ctx, plan, continuumRef); dr != nil {
		su.Placement = mergePlacementProjection(su.Placement, dr)
	}

	// #3969 read-model rides on Seam 3: when the Application stamps the
	// legacy placement string (the spine producer + every pre-#3969 app),
	// derive the desired-state targets from the resolved plan so the
	// observed-target rollup below operates on the REAL primary+standby
	// target set rather than an empty list.
	effectiveTargets := effectivePlacementTargets(spec.PlacementTargets, plan)

	// #3969 §7.4 — derive the ONE recon status (Reconciled / Reconciling /
	// Degraded + plain reason) + the observed per-target rollup, and
	// surface them via dedicated status fields. This is the single status
	// value the rebuilt Topology tab reads; there is NO second contradictory
	// "effective class" / "mandate unbuilt" derivation anywhere — that
	// machinery is deleted by this ticket.
	//
	// The per-region readiness is projected from the overall HR phase
	// rollup the controller already observed (PhaseReady ⇒ all ready;
	// PhaseDegraded/PhaseFailed ⇒ degraded; otherwise ⇒ reconciling). When
	// desired-state targets are declared we carry their richer
	// Primary|Standby role + Hot|Cold type onto the rollup, region-matched.
	// §13 — a non-empty continuumRef means the per-app Continuum lease-witness
	// DR contract was minted, so every Hot standby target is ARMED for
	// promotion. This is the desired-state arming signal surfaced on
	// status.targets[].armed; the runtime lease-held state stays on the
	// Continuum CR (continuum-controller-owned) and only the fresh-multi-region
	// walk proves which region currently holds it.
	//
	// #5137 — the readiness input is CAPPED by what was actually delivered.
	// The observation work-list above is built from the MATERIALISED
	// deliveries (perClusterStatus → fanoutHRRefs); the fan-out below runs
	// over the DECLARED plan. When the topology fan-out collapses to fewer
	// clusters than the plan declares regions (the #5513 condition, live on
	// uat-ahs-pg on a test Sovereign: ONE HelmRelease `uat-ahs-pg-rtz-a`, TWO declared
	// regions), the aggregate PhaseReady earned by the deliveries that DO
	// exist was stamped onto every declared region — so the second declared region, which
	// holds no namespace, no HelmRelease and no workload, published
	// `status.targets[].ready: true` + `standbyType: Hot` while
	// `status.regions[]` for the SAME region published `replicas: 0,
	// ready: 0`, and the ONE recon value read `Reconciled`. One object, two
	// contradictory facts, with the Topology tab wired to the optimistic
	// half. The credit is capped at the number of deliveries observed Ready,
	// read from perClusterStatus — the same source #5513 already made
	// authoritative for the region count a few lines above.
	readyDeliveries := len(plan.Regions)
	if fanoutOwnsInstall {
		readyDeliveries = 0
		for _, pcs := range perClusterStatus {
			if s, _ := pcs["status"].(string); s == PhaseReady {
				readyDeliveries++
			}
		}
	}
	readyByRegion := readbackByRegion(plan, finalPhase, readyDeliveries)
	observed := observedTargetsFromPlan(plan, effectiveTargets, readyByRegion, continuumRef != "")
	su.PlacementRecon, su.PlacementReason, su.ObservedTargets = reconStatusBlock(observed)

	// #4416 — write the Continuum back-pointer the producer minted above so
	// the spine→Continuum round-trip closes (the #4212 consumer-READ).
	su.ContinuumRef = continuumRef

	return r.updateStatus(ctx, app, su)
}

// readbackByRegion projects the overall HR phase rollup onto a per-region
// readiness map for the #3969 recon rollup. The controller's
// observeRegionHelmReleases collapses the per-region HRs to a single
// worst-of phase; we fan that back out across the plan's regions so the
// ObservedTarget rollup is consistent with the Application phase the rest
// of the status already reports. PhaseDegraded/PhaseFailed ⇒ every region
// degraded; anything but Ready/Degraded/Failed ⇒ none ready yet
// (Reconciling), never degraded.
//
// #5137 — PhaseReady is NOT fanned out unconditionally. `readyDeliveries`
// is how many deliveries the reconcile actually observed reporting
// Ready=True; at most that many regions may be credited, in plan order
// (placement.Resolve puts the Primary at index 0, then the standbys). A
// declared region beyond that count was never observed by ANY HelmRelease
// GET this pass — no evidence exists for it, so it reports Reconciling.
//
// This is the asymmetry the defect demands: `ready` is the OBSERVED half of
// a status whose region/role/standbyType identity is DECLARED intent, so
// over-claiming readiness fabricates a hot standby that does not exist
// (uat-ahs-pg on a test Sovereign published `ready: true` for a region with no
// namespace). Over-claiming DEGRADED is at worst noisy — it never invents a
// working replica — so the degraded fan-out is deliberately left alone.
//
// Not in scope: the legacy single-HR host path aims every planned region at
// the same bare `<app>` HR, so its per-region evidence is nominal rather
// than real. Its caller passes len(plan.Regions) — a non-binding cap that
// keeps that path byte-identical to before.
func readbackByRegion(plan placement.Plan, phase string, readyDeliveries int) map[string]regionReadback {
	out := make(map[string]regionReadback, len(plan.Regions))
	credited := 0
	for _, rp := range plan.Regions {
		switch phase {
		case PhaseReady:
			if credited >= readyDeliveries {
				// No delivery left to attribute to this region.
				out[rp.Name] = regionReadback{}
				continue
			}
			out[rp.Name] = regionReadback{ready: true}
			credited++
		case PhaseDegraded, PhaseFailed:
			out[rp.Name] = regionReadback{degraded: true}
		default:
			out[rp.Name] = regionReadback{}
		}
	}
	return out
}

// hrRef is one HelmRelease the rollup observes: its name + the namespace
// it was authored in + a region/cluster label for the worst-case message.
// A fan-out HR is authored in its WriteNamespace (host app-ns for #4398
// CNPG routing, the vCluster host-ns for the legacy pivot), so the
// namespace MUST travel with the name — reading every HR from
// app.GetNamespace() pins a vCluster-placed Application at Provisioning
// forever (#4282).
type hrRef struct{ name, namespace, region string }

// observeRegionHelmReleases polls the per-region / per-cluster HelmRelease
// CRs the Sovereign's Flux installer materialised. Returns the rolled-up
// phase string + the reason+message of the WORST region (so a single-region
// Failed surfaces in the UI verbatim instead of being averaged out) + a
// per-HR readiness map (HR name → "True"|"False"|"" ) the caller uses to
// flip each status.perCluster[] row.
//
// HR naming has TWO shapes:
//   - SINGLE-HR host path: the HR is named exactly `app.GetName()`
//     (render.HelmReleaseName / the chart's `metadata.name: {{ .AppName }}`)
//     in the Application's own namespace. `fanoutRefs` empty ⇒ we synthesize
//     one bare-name ref per planned region.
//   - TOPOLOGY FAN-OUT (placement.Clusters, e.g. a per-Org bp-postgres
//     routed host-side by #4398): one HR per cluster named `<app>-<cluster>`
//     (HRNameFor), authored in its WriteNamespace. `fanoutRefs` carries those
//     real names + namespaces; when non-empty we observe THEM (one GET per
//     fan-out HR, each in ITS namespace) instead of the bare `app.GetName()`,
//     which does not exist for the fan-out and would pin the Application at
//     Provisioning forever (#4282).
//
// Idempotent + side-effect-free: only reads the API.
//
// qa-loop iter-11 Fix #45 Cluster-B.
func (r *Reconciler) observeRegionHelmReleases(
	ctx context.Context,
	app *unstructured.Unstructured,
	plan placement.Plan,
	fanoutRefs []hrRef,
) (phase, reason, message string, perHRReady map[string]string) {
	allReady := true
	anyDegraded := false
	worstReason := ""
	worstMessage := ""
	sawAny := false
	perHRReady = make(map[string]string, len(fanoutRefs))
	// Build the work list. Fan-out → the real per-cluster HR names +
	// namespaces; else one bare-name entry (app-ns) per planned region.
	refs := fanoutRefs
	if len(refs) == 0 {
		refs = make([]hrRef, 0, len(plan.Regions))
		for _, rp := range plan.Regions {
			refs = append(refs, hrRef{name: app.GetName(), namespace: app.GetNamespace(), region: rp.Name})
		}
	}
	for _, ref := range refs {
		ns := ref.namespace
		if ns == "" {
			ns = app.GetNamespace()
		}
		hr, err := r.Dynamic.Resource(FluxHelmReleaseGVR).
			Namespace(ns).
			Get(ctx, ref.name, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				// HR not yet materialised — Flux still pulling. Roll up
				// to Provisioning, NOT Failed.
				allReady = false
				continue
			}
			r.Log.Warn("application-controller: GET HelmRelease failed",
				"namespace", ns,
				"name", ref.name,
				"region", ref.region,
				"err", err)
			allReady = false
			continue
		}
		sawAny = true
		ready, hrReason, hrMsg := readReadyCondition(hr)
		perHRReady[ref.name] = ready
		switch ready {
		case "True":
			// good — keep allReady
		case "False":
			anyDegraded = true
			allReady = false
			if worstReason == "" {
				worstReason = ReasonDownstreamFailed
				worstMessage = fmt.Sprintf("region %s HelmRelease Ready=False: %s — %s", ref.region, hrReason, hrMsg)
			}
		default:
			// Unknown — Flux still working.
			allReady = false
		}
	}
	switch {
	case anyDegraded:
		return PhaseDegraded, worstReason, worstMessage, perHRReady
	case allReady && sawAny:
		return PhaseReady, "", "", perHRReady
	default:
		return PhaseProvisioning, "", "", perHRReady
	}
}

// readReadyCondition extracts (status, reason, message) of the
// `Ready` condition from a Flux HelmRelease (or any Kubernetes object
// that exposes `status.conditions[].type=Ready`). Returns ("", "", "")
// when the condition isn't yet present.
func readReadyCondition(obj *unstructured.Unstructured) (status, reason, message string) {
	conds, found, err := unstructured.NestedSlice(obj.Object, "status", "conditions")
	if err != nil || !found {
		return "", "", ""
	}
	for _, c := range conds {
		cm, ok := c.(map[string]interface{})
		if !ok {
			continue
		}
		t, _ := cm["type"].(string)
		if t != "Ready" {
			continue
		}
		s, _ := cm["status"].(string)
		rsn, _ := cm["reason"].(string)
		msg, _ := cm["message"].(string)
		return s, rsn, msg
	}
	return "", "", ""
}

// mergeRegionReadiness updates each region status entry's `ready` count
// from 0 → replicas when the rolled-up phase = Ready. Without this the
// per-region rollup that the UI consumes (TC-066's status response,
// TC-068's Overview tab) keeps showing `ready: 0` even when the HR
// reports Ready=True. Per-region HR readiness is the single signal
// available to a Sovereign-scoped controller — fleet-wide replica
// counts come from a future fleet-controller (out of scope for Fix #45).
//
// qa-loop iter-11 Fix #45 Cluster-B.
func mergeRegionReadiness(
	regions []map[string]interface{},
	phase string,
	plan placement.Plan,
	ctx context.Context,
	r *Reconciler,
	app *unstructured.Unstructured,
) []map[string]interface{} {
	if phase != PhaseReady {
		return regions
	}
	out := make([]map[string]interface{}, 0, len(regions))
	now := time.Now().UTC().Format(time.RFC3339)
	for _, rs := range regions {
		copyMap := map[string]interface{}{}
		for k, v := range rs {
			copyMap[k] = v
		}
		// Only bump replicas-ready when the per-region HR is actually
		// Ready=True (we already gated by allReady in the caller, but
		// we re-check defensively in case the plan grows in a future
		// release).
		if replicas, ok := copyMap["replicas"].(int64); ok {
			copyMap["ready"] = replicas
		}
		// ADR-0015 D7 — lastTransitionTime is NOT restamped here every
		// pass; updateStatus keeps the prior value unless the region's
		// readiness actually changed (preserveRegionTransitions).
		_ = now
		out = append(out, copyMap)
	}
	_ = plan
	_ = ctx
	_ = r
	_ = app
	return out
}

// upsertHostResource find-or-creates the resource via the dynamic
// client, then drift-restores spec when an existing instance diverges
// from desired. Idempotent on byte-equal spec.
func (r *Reconciler) upsertHostResource(
	ctx context.Context,
	gvr schema.GroupVersionResource,
	namespace, name string,
	desired *unstructured.Unstructured,
) error {
	current, err := r.Dynamic.Resource(gvr).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			if _, cerr := r.Dynamic.Resource(gvr).Namespace(namespace).Create(ctx, desired, metav1.CreateOptions{}); cerr != nil {
				if apierrors.IsAlreadyExists(cerr) {
					// Race with parallel reconcile — re-Get + update path.
					return r.upsertHostResource(ctx, gvr, namespace, name, desired)
				}
				return cerr
			}
			return nil
		}
		return err
	}
	// Drift check: only update if desired.spec differs from current.spec.
	desiredSpec, _, _ := unstructured.NestedMap(desired.Object, "spec")
	currentSpec, _, _ := unstructured.NestedMap(current.Object, "spec")
	if specsEqual(desiredSpec, currentSpec) {
		// Steady state — no API write.
		return nil
	}
	// Restore desired spec; preserve resourceVersion + status to avoid
	// clobbering the Flux controller's status writes.
	current.Object["spec"] = desiredSpec
	if labels, found, _ := unstructured.NestedMap(desired.Object, "metadata", "labels"); found {
		_ = unstructured.SetNestedMap(current.Object, labels, "metadata", "labels")
	}
	if _, err := r.Dynamic.Resource(gvr).Namespace(namespace).Update(ctx, current, metav1.UpdateOptions{}); err != nil {
		return err
	}
	return nil
}

// specsEqual does a deep-equality compare of two map[string]interface{}
// trees by JSON-marshaled byte equality. Stable because the JSON encoder
// sorts keys.
func specsEqual(a, b map[string]interface{}) bool {
	aj, _ := json.Marshal(a)
	bj, _ := json.Marshal(b)
	return string(aj) == string(bj)
}

// handleDeletion is the cascade-delete path. We remove every manifest
// the controller wrote for this Application from the per-Org Gitea
// repo, then release the finalizer.
//
// Wait-for-Flux-drain semantic: removing the manifests causes Flux on
// the host cluster to delete the HelmRelease + workload. We do NOT
// poll the host cluster here — the next reconcile pass observes via
// the `status.phase=Uninstalling` Condition that we wrote the delete
// markers, and the finalizer release returns control to the API server.
// In a steady-state cluster this is a single-pass operation.
func (r *Reconciler) handleDeletion(ctx context.Context, app *unstructured.Unstructured) error {
	if !hasFinalizer(app, FinalizerName) {
		// Already fully cleaned up — nothing to do; the API server
		// will GC the CR on its own once all finalizers are gone.
		return nil
	}

	// #3370 — bootstrap-owned CRs own NO rendered artifacts (the
	// adoption guard skips every render/Gitea path), so deletion drives
	// no teardown. Defensive: the steady-state path never adds our
	// finalizer to these, but if one is present (e.g. a CR that
	// pre-dates the marker) just release it.
	if isBootstrapOwned(app) {
		return r.removeFinalizer(ctx, app)
	}

	// Surface phase=Uninstalling for the UI. A pass after one that stopped
	// keeps the stop on the object (ReasonUninstallBlocked and its error)
	// until a pass gets through; overwriting it with the generic drain
	// message would hide again why the uninstall is not finishing.
	if _, reason, _ := readReadyCondition(app); reason != ReasonUninstallBlocked {
		_ = r.updateStatus(ctx, app, statusUpdate{
			Phase:   PhaseUninstalling,
			Reason:  ReasonAwaitingDrain,
			Message: "removing manifests from Gitea; waiting for Flux to drain",
			Ready:   "False",
		})
	}

	if err := r.uninstall(ctx, app); err != nil {
		// The uninstall stopped halfway: the finalizer stays (nothing is
		// released while a region file may still deliver the workload) and
		// the next pass retries. Write WHY on the object — before this, the
		// error reached only the controller log and the Application read
		// "waiting for Flux to drain" for ever.
		_ = r.updateStatus(ctx, app, statusUpdate{
			Phase:   PhaseUninstalling,
			Reason:  ReasonUninstallBlocked,
			Message: fmt.Sprintf("uninstall stopped: %v; retried on every pass, the Application is released only once its manifests are removed", err),
			Ready:   "False",
		})
		return err
	}
	return nil
}

// uninstall is the teardown of handleDeletion after the Uninstalling status:
// remove every manifest the controller wrote, then release the finalizer. An
// error leaves the finalizer in place.
func (r *Reconciler) uninstall(ctx context.Context, app *unstructured.Unstructured) error {
	// ADR-0027 R9 — the Application's DNS items leave the fleet file first:
	// they name only the Application, so every path below releases them.
	if err := r.syncDNSItems(ctx, app.GetNamespace()+"/"+app.GetName(), nil, false); err != nil {
		return fmt.Errorf("delete DNS items: %w", err)
	}

	spec, err := parseSpec(app)
	if err != nil {
		// Spec is unparseable — clean what this region still holds, then
		// release the finalizer.
		r.Log.Warn("delete: spec unparseable; releasing finalizer", "err", err)
		if cerr := r.cascadeDeleteImperative(ctx, app); cerr != nil {
			return cerr
		}
		return r.removeFinalizer(ctx, app)
	}

	// Resolve env → Organization → the Org repo holding the per-region
	// files. If the Environment is gone we cannot name the repo — clean
	// what this region still holds and release the finalizer.
	env, err := r.fetchEnvironment(ctx, spec.EnvironmentRef)
	if err != nil {
		if isNotFound(err) {
			r.Log.Info("delete: parent Environment gone; releasing finalizer", "env", spec.EnvironmentRef)
			if cerr := r.cascadeDeleteImperative(ctx, app); cerr != nil {
				return cerr
			}
			return r.removeFinalizer(ctx, app)
		}
		return fmt.Errorf("delete: fetch Environment: %w", err)
	}
	envSpec, err := parseEnvSpec(env)
	if err != nil {
		r.Log.Warn("delete: parent Environment spec invalid; releasing finalizer", "err", err)
		if cerr := r.cascadeDeleteImperative(ctx, app); cerr != nil {
			return cerr
		}
		return r.removeFinalizer(ctx, app)
	}
	orgSlug := envSpec.OrganizationRef
	if o, oerr := r.fetchOrganization(ctx, envSpec.OrganizationRef); oerr == nil {
		if sl, _, _ := unstructured.NestedString(o.Object, "spec", "slug"); sl != "" {
			orgSlug = sl
		}
	}

	// ADR-0015 D1 — remove the Application's file from EVERY region's
	// folder. Each region's Flux prunes its own HelmRelease (and the
	// workload) from Git; nothing is deleted on any cluster by hand.
	if err := r.deleteRegionFiles(ctx, app, orgSlug, r.Cfg.TenantRepoName, "main"); err != nil {
		return fmt.Errorf("delete per-region files: %w", err)
	}

	// Pre-ADR-0015 Applications may still hold imperatively-written objects
	// in this region (fan-out HRs upserted onto the host, the per-Application
	// GitRepository + Kustomization pair, the per-Application repo files).
	if err := r.cascadeDeleteImperative(ctx, app); err != nil {
		return err
	}
	branch := branchForEnvType(envSpec.EnvType)
	plan, err := placement.Resolve(spec.Placement, spec.Regions)
	if err != nil {
		plan = placement.Plan{Regions: nil}
		for _, rg := range spec.Regions {
			plan.Regions = append(plan.Regions, placement.RegionPlan{Name: rg})
		}
	}
	commitMsg := fmt.Sprintf("application-controller: cascade-delete %s (gen %d)",
		app.GetName(), app.GetGeneration())
	var files []gitwrite.FileChange
	regionNames := make([]string, 0, len(plan.Regions))
	seen := map[string]bool{}
	for _, rp := range plan.Regions {
		regionNames = append(regionNames, rp.Name)
		for _, path := range render.AllPaths(rp.Name, app.GetName()) {
			if !seen[path] {
				seen[path] = true
				files = append(files, gitwrite.FileChange{Path: path, Op: gitwrite.OpDelete})
			}
		}
	}
	if err := r.commitFiles(ctx, gitwrite.ClusterRendered("applications", app.GetName(), regionNames),
		envSpec.OrganizationRef, app.GetName(), branch, commitMsg, files); err != nil {
		return fmt.Errorf("delete the per-Application repository files: %w", err)
	}

	// The per-app Continuum is a document of the region files deleteRegionFiles
	// removed above (ADR-0015 D8): each region's Flux prunes it with them. The controller deletes no
	// Continuum itself (ADR-0027 R8).
	return r.removeFinalizer(ctx, app)
}

// cascadeDeleteImperative removes the pre-ADR-0015 objects this region may
// still hold for the Application (#4902): fan-out HelmReleases upserted onto
// the host and the per-Application GitRepository + Kustomization pair. On an
// Application delivered from Git these lists are empty, or hold the
// HelmReleases its region file just stopped declaring (which Flux prunes too).
func (r *Reconciler) cascadeDeleteImperative(ctx context.Context, app *unstructured.Unstructured) error {
	if err := r.cascadeDeleteFanoutHelmReleases(ctx, app); err != nil {
		return fmt.Errorf("delete per-cluster HelmReleases: %w", err)
	}
	if err := r.cascadeDeleteHostFluxBootstrap(ctx, app); err != nil {
		return fmt.Errorf("delete host-flux bootstrap CRs: %w", err)
	}
	return nil
}

// cascadeDeleteFanoutHelmReleases removes every per-cluster HelmRelease
// the topology fan-out imperatively upserted for this Application
// (#4902). The fan-out reconcile path (§G117.6a) writes each
// `<app>-<cluster>` HelmRelease straight onto the host k3s via the
// dynamic client — NOT through Gitea — and when the fan-out owns the
// install the legacy per-region Gitea render+commit path is suppressed.
// So handleDeletion's Gitea cleanup removes nothing for a fan-out-owned
// Application and these HRs would orphan (no deletionTimestamp, only the
// Flux finalizer) unless we delete them here.
//
// We select by the globally-unique app-uid back-pointer label rather
// than an ownerReference: the fan-out HRs deliberately carry no
// ownerRefs because they may live in a DIFFERENT namespace than the
// Application CR (an HR written before NET-223 removed the tier pivot
// lives in the tier host namespace), and K8s ownerRefs only resolve within
// a single namespace — a cross-namespace ownerRef would get the HR
// hard-GC'd the instant it is created (the same trap documented on
// ensureHostFluxBootstrap).
//
// The List is cluster-scoped because such an older HR may sit outside the
// Application's own namespace: the
// app-uid label pre-filters server-side (efficient on a busy Sovereign)
// and we re-verify it client-side so nothing outside THIS instance is
// ever deleted. The controller ClusterRole grants list+delete on
// helmreleases cluster-wide.
func (r *Reconciler) cascadeDeleteFanoutHelmReleases(ctx context.Context, app *unstructured.Unstructured) error {
	uid := string(app.GetUID())
	name := app.GetName()

	// Prefer the globally-unique app-uid selector; fall back to the
	// app-name back-pointer only when the CR carries no UID (never in
	// practice for an API-server-persisted CR, but keeps the cleanup
	// robust against a hand-crafted / partially-migrated object).
	selectorKey, selectorVal := LabelAppUID, uid
	if uid == "" {
		selectorKey, selectorVal = topo.LabelApp, name
	}

	list, err := r.Dynamic.Resource(FluxHelmReleaseGVR).List(ctx, metav1.ListOptions{
		LabelSelector: fmt.Sprintf("%s=%s", selectorKey, selectorVal),
	})
	if err != nil {
		return fmt.Errorf("list fan-out HelmReleases: %w", err)
	}

	for i := range list.Items {
		hr := &list.Items[i]
		labels := hr.GetLabels()
		// Client-side re-verify against the app-uid (or, uid-absent, the
		// app-name) back-pointer so a List that ignored the server-side
		// selector can never over-delete another Application's HRs.
		if uid != "" {
			if labels[LabelAppUID] != uid {
				continue
			}
		} else if labels[topo.LabelApp] != name {
			continue
		}
		// ADR-0015 D1 (Refs #7067): a HelmRelease delivered from a region
		// file is owned by Git. Removing the file and letting that Flux
		// Kustomization prune is the delete. Deleting it here RACED Flux:
		// the Kustomization re-created it from the still-applied revision,
		// a fresh install started (a new CNPG Cluster), and the prune then
		// waited out the 15-minute install (live on a test Sovereign, run 12, J5.2).
		if labels[fluxKustomizeNameLabel] != "" {
			continue
		}
		ns, hrName := hr.GetNamespace(), hr.GetName()
		if derr := r.Dynamic.Resource(FluxHelmReleaseGVR).Namespace(ns).
			Delete(ctx, hrName, metav1.DeleteOptions{}); derr != nil {
			if apierrors.IsNotFound(derr) {
				continue
			}
			return fmt.Errorf("delete fan-out HelmRelease %s/%s: %w", ns, hrName, derr)
		}
		r.Log.Info("cascade-deleted per-cluster HelmRelease on Application delete (#4902)",
			"namespace", ns, "name", hrName,
			"cluster", labels[topo.LabelCluster], "app", name)
	}
	return nil
}

// cascadeDeleteHostFluxBootstrap removes the host-cluster Flux
// GitRepository + per-region Kustomization CRs that ensureHostFluxBootstrap
// imperatively upserted for this Application (#4902 follow-on — closes the
// TODO left on that function). Like the fan-out HelmReleases, these CRs live
// in HostFluxNamespace (flux-system) — a DIFFERENT namespace than the
// Application CR — so they deliberately carry NO ownerReferences (a
// cross-namespace ownerRef would be hard-GC'd the instant it is created) and
// the K8s garbage collector never reaps them. handleDeletion's Gitea cleanup
// only removes the per-region manifests (so Flux prunes the workload via the
// Kustomization's prune=true), NOT these source/sync CRs themselves — so
// without this they orphan on every Application delete.
//
// Selection mirrors cascadeDeleteFanoutHelmReleases: prefer the
// globally-unique app-uid back-pointer label; fall back to the
// application-name + app-namespace label pair when the CR carries no UID
// (disambiguates same-named Applications across Orgs). Scoped to
// HostFluxNamespace because that is the only namespace ensureHostFluxBootstrap
// ever writes these CRs into. Kustomizations are deleted before their
// GitRepository source (delete the sync that references the source first).
// The controller ClusterRole grants list+delete on gitrepositories +
// kustomizations.
func (r *Reconciler) cascadeDeleteHostFluxBootstrap(ctx context.Context, app *unstructured.Unstructured) error {
	uid := string(app.GetUID())
	name := app.GetName()
	appNS := app.GetNamespace()
	ns := r.Cfg.HostFluxNamespace

	selector := fmt.Sprintf("%s=%s", LabelAppUID, uid)
	if uid == "" {
		selector = fmt.Sprintf("%s=%s,%s=%s",
			LabelHostFluxApp, name, LabelHostFluxAppNamespace, appNS)
	}

	// Kustomizations first, then the GitRepository they source from.
	for _, gvr := range []schema.GroupVersionResource{
		FluxKustomizationGVR,
		FluxGitRepositoryGVR,
	} {
		list, err := r.Dynamic.Resource(gvr).Namespace(ns).List(ctx, metav1.ListOptions{
			LabelSelector: selector,
		})
		if err != nil {
			return fmt.Errorf("list host-flux %s: %w", gvr.Resource, err)
		}
		for i := range list.Items {
			obj := &list.Items[i]
			labels := obj.GetLabels()
			// Client-side re-verify so a List that ignored the server-side
			// selector can never over-delete another Application's CRs.
			if uid != "" {
				if labels[LabelAppUID] != uid {
					continue
				}
			} else if labels[LabelHostFluxApp] != name || labels[LabelHostFluxAppNamespace] != appNS {
				continue
			}
			objName := obj.GetName()
			if derr := r.Dynamic.Resource(gvr).Namespace(ns).
				Delete(ctx, objName, metav1.DeleteOptions{}); derr != nil {
				if apierrors.IsNotFound(derr) {
					continue
				}
				return fmt.Errorf("delete host-flux %s %s/%s: %w", gvr.Resource, ns, objName, derr)
			}
			r.Log.Info("cascade-deleted host-flux bootstrap CR on Application delete (#4902)",
				"kind", obj.GetKind(), "namespace", ns, "name", objName, "app", name)
		}
	}
	return nil
}

// ensureFinalizer adds the controller's finalizer to the Application
// if not already present. Idempotent — no API call when already set.
func (r *Reconciler) ensureFinalizer(ctx context.Context, app *unstructured.Unstructured) error {
	if hasFinalizer(app, FinalizerName) {
		return nil
	}
	// #4853 — the finalizer add is a read-modify-write on the Application, so
	// (like updateStatus) it races the second reconcile goroutine / org-
	// controller on resourceVersion. A bare Update on the stale `app` 409s and
	// the reconcile errors + requeues. Mirror the updateStatus fix: re-GET the
	// latest object each attempt under RetryOnConflict so the loser self-heals.
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest, err := r.Dynamic.Resource(ApplicationGVR).Namespace(app.GetNamespace()).
			Get(ctx, app.GetName(), metav1.GetOptions{})
		if err != nil {
			// Gone between List and Update — nothing to finalize.
			if apierrors.IsNotFound(err) {
				return nil
			}
			return fmt.Errorf("re-fetch application for finalizer add: %w", err)
		}
		if hasFinalizer(latest, FinalizerName) {
			return nil
		}
		latest.SetFinalizers(append(latest.GetFinalizers(), FinalizerName))
		// Return the RAW api error so RetryOnConflict's IsConflict check fires
		// (a %w-wrapped error would not be recognised).
		_, uErr := r.Dynamic.Resource(ApplicationGVR).Namespace(latest.GetNamespace()).
			Update(ctx, latest, metav1.UpdateOptions{})
		if apierrors.IsNotFound(uErr) {
			return nil
		}
		return uErr
	})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("ensure finalizer: %w", err)
	}
	return nil
}

// removeFinalizer strips the controller's finalizer. The API server
// then GCs the Application CR (assuming no other finalizers remain).
func (r *Reconciler) removeFinalizer(ctx context.Context, app *unstructured.Unstructured) error {
	if !hasFinalizer(app, FinalizerName) {
		return nil
	}
	// #4853 — THE ORIGINAL wedge: uat-openclaw stuck phase=Uninstalling for 32h
	// with every managed resource already gone, because this strip did a bare
	// Update on the stale reconcile object. A persistent concurrent writer bumps
	// resourceVersion → every Update 409-conflicts → the finalizer never comes
	// off → the CR never deletes → the reconcile loops forever (~3s, 32h). #4856
	// fixed only updateStatus; the finalizer path had the same bug. Re-GET the
	// latest object each attempt under RetryOnConflict so the strip applies
	// against the fresh resourceVersion and the finalizer actually releases.
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest, err := r.Dynamic.Resource(ApplicationGVR).Namespace(app.GetNamespace()).
			Get(ctx, app.GetName(), metav1.GetOptions{})
		if err != nil {
			// Already GC'd — the finalizer is gone, done.
			if apierrors.IsNotFound(err) {
				return nil
			}
			return fmt.Errorf("re-fetch application for finalizer removal: %w", err)
		}
		if !hasFinalizer(latest, FinalizerName) {
			return nil
		}
		out := make([]string, 0, len(latest.GetFinalizers()))
		for _, f := range latest.GetFinalizers() {
			if f == FinalizerName {
				continue
			}
			out = append(out, f)
		}
		latest.SetFinalizers(out)
		// Raw api error so RetryOnConflict's IsConflict check fires.
		_, uErr := r.Dynamic.Resource(ApplicationGVR).Namespace(latest.GetNamespace()).
			Update(ctx, latest, metav1.UpdateOptions{})
		if apierrors.IsNotFound(uErr) {
			return nil
		}
		return uErr
	})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("remove finalizer: %w", err)
	}
	return nil
}

func hasFinalizer(app *unstructured.Unstructured, name string) bool {
	for _, f := range app.GetFinalizers() {
		if f == name {
			return true
		}
	}
	return false
}

// fetchEnvironment reads the Environment.catalyst.openova.io/v1 CR by
// name. Cluster-scoped per the CRD.
func (r *Reconciler) fetchEnvironment(ctx context.Context, name string) (*unstructured.Unstructured, error) {
	return r.Dynamic.Resource(EnvironmentGVR).Namespace("").Get(ctx, name, metav1.GetOptions{})
}

// fetchOrganization reads the Organization.orgs.openova.io/v1 CR by
// name. Cluster-scoped.
func (r *Reconciler) fetchOrganization(ctx context.Context, name string) (*unstructured.Unstructured, error) {
	return r.Dynamic.Resource(OrganizationGVR).Namespace("").Get(ctx, name, metav1.GetOptions{})
}

// fetchBlueprint reads the Blueprint by name; tries v1 first, falls
// back to v1alpha1 on 404. Both versions share an inline schema per
// products/catalyst/chart/crds/blueprint.yaml.
func (r *Reconciler) fetchBlueprint(ctx context.Context, name string) (*unstructured.Unstructured, error) {
	bp, err := r.Dynamic.Resource(BlueprintGVR).Namespace("").Get(ctx, name, metav1.GetOptions{})
	if err == nil {
		return bp, nil
	}
	if !isNotFound(err) {
		return nil, err
	}
	// Fallback to v1alpha1.
	bp2, err2 := r.Dynamic.Resource(BlueprintGVRv1alpha1).Namespace("").Get(ctx, name, metav1.GetOptions{})
	if err2 == nil {
		return bp2, nil
	}
	if isNotFound(err2) {
		return nil, err
	}
	return nil, err2
}

// statusUpdate captures the desired Application.status changes for one
// reconcile pass.
type statusUpdate struct {
	Phase         string
	PrimaryRegion string
	Regions       []map[string]interface{}
	GiteaRepo     string
	Installed     map[string]interface{}
	Released      []interface{} // releasedSettings, nil: as it is, or what stands (updateStatus)
	Reason        string
	Message       string
	Ready         string // "True" | "False" | "Unknown"

	// PerCluster — G117.6 (Refs #2745). One row per cluster the
	// Application is fanned out across (per the Blueprint's resolved
	// `spec.topology.perTopology[<choice>].placement.clusters[]`).
	// Powers the operator-console drill-down + catalyst-api's
	// GET /apps/{id}.perCluster[]. Empty when the Blueprint has no
	// `spec.topology` declared (legacy / pre-W1.B1 path).
	PerCluster []map[string]interface{}
	// LastReconciledAt is the wall-clock RFC3339 timestamp of this
	// reconcile pass — surfaced verbatim via
	// `status.lastReconciledAt` so the UI's freshness chip + TC-113
	// (`must_contain: lastReconciled`) have something stable to read.
	// Empty value leaves the field untouched. qa-loop iter-11 Fix #45
	// Cluster-B follow-up.
	LastReconciledAt string

	// Placement — #3373. The EFFECTIVE placement this reconcile
	// resolved + rendered: {vcluster, source, regions, clusters}.
	// Surfaced via `status.placement` so the console reflects the
	// Git-committed truth (law §2.4: the console reflects Git, never
	// fights it). Nil leaves the field untouched.
	Placement map[string]interface{}

	// ── #3969 §7.4 — the ONE recon status (no second class) ──────────
	//
	// PlacementRecon — the single recon value: Reconciled | Reconciling |
	// Degraded. Surfaced via `status.placementRecon` (a string, distinct
	// from the legacy `status.placement` OBJECT so the existing
	// placementInfoFromCR object-reader is untouched). The rebuilt
	// Topology tab reads this as the ONE status value. Empty leaves the
	// field untouched.
	PlacementRecon string

	// PlacementReason — the plain, operator-readable reason that
	// accompanies a non-Reconciled status (e.g. "region-b Standby·Hot is
	// reconciling"). NEVER a second class. Surfaced via
	// `status.placementReason`. Empty clears any prior reason.
	PlacementReason string

	// ObservedTargets — the §7.4 observed per-target rollup
	// (region/cluster/role/standbyType/ready/degraded). Surfaced via
	// `status.targets[]` — the same key the rebuilt Topology tab reads as
	// the recon rollup fallback. Nil leaves the field untouched.
	ObservedTargets []interface{}

	// Serving — ADR-0015 D7 aggregate functional-probe condition. Nil
	// leaves any prior Serving condition untouched.
	Serving *condValue

	// Identity — the ConditionOrgIdentity of a pass that rendered: which
	// identity values the region files carry, or why none. Nil leaves any
	// prior one untouched.
	Identity *condValue

	// Settings — the ConditionSettingsOffered of a pass that rendered. A
	// value without a Status takes the condition away; nil leaves any prior
	// one untouched.
	Settings *condValue

	// ContinuumRef — #4416. The `<namespace>/<name>` of the per-app
	// Continuum DR contract this Application minted (e.g.
	// `catalyst/dr-spine-gitea`). Surfaced via `status.continuumRef` — the
	// consumer-READ back-pointer that CLOSES the spine→Continuum round-trip
	// (#4212): an operator (or a console projection) reading the Application
	// can hop straight to its Continuum. Empty leaves the field untouched
	// (a non-DR app mints no Continuum and writes no back-ref).
	ContinuumRef string
}

// updateStatus writes the status sub-resource via the dynamic client.
//
// We re-fetch the latest object before patching so we don't clobber
// concurrent edits, then update with the desired status. The dynamic
// client's UpdateStatus handles the /status subresource correctly.
func (r *Reconciler) updateStatus(ctx context.Context, app *unstructured.Unstructured, su statusUpdate) error {
	now := time.Now().UTC().Format(time.RFC3339)

	// A pass that stops takes "stands unchanged" out of the status. What
	// stood when it began is kept here, whatever stopped it.
	if su.Released == nil && standsUnchanged(app) && !isBootstrapOwned(app) {
		blueprint, _, _ := unstructured.NestedString(app.Object, "spec", "blueprintRef", "name")
		own, _, _ := unstructured.NestedMap(app.Object, "spec", "parameters")
		su.Released = settingDigests(blueprint, own)
	}

	// #4853 — the former periodic re-list and the watch loop both called
	// Reconcile → updateStatus on the SAME Application concurrently; any
	// other writer of the object still can. A bare Get-then-UpdateStatus races on
	// resourceVersion in the window between the read and the write: whichever
	// writes second gets a 409 Conflict ("the object has been modified; please
	// apply your latest changes to the latest version") and the reconcile logs
	// `update status: Operation cannot be fulfilled ...` every ~30s. Wrapping
	// the whole read-modify-write in RetryOnConflict re-runs it with the fresh
	// resourceVersion so the loser self-heals instead of erroring + requeuing.
	// The closure returns the RAW api error on the write so RetryOnConflict's
	// IsConflict check fires (a %w-wrapped error would not be recognised).
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		// Always re-fetch to avoid clobbering. If the object is gone, no-op.
		latest, err := r.Dynamic.Resource(ApplicationGVR).Namespace(app.GetNamespace()).
			Get(ctx, app.GetName(), metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return fmt.Errorf("re-fetch application for status: %w", err)
		}

		currentStatus, _, _ := unstructured.NestedMap(latest.Object, "status")
		if currentStatus == nil {
			currentStatus = map[string]interface{}{}
		}
		// The generation this pass judged, never the one just read: a change
		// committed meanwhile was seen by no pass (standsUnchanged).
		currentStatus["observedGeneration"] = app.GetGeneration()
		if su.Phase != "" {
			currentStatus["phase"] = su.Phase
		}
		if su.PrimaryRegion != "" {
			currentStatus["primaryRegion"] = su.PrimaryRegion
		}
		if su.Regions != nil {
			regions := make([]interface{}, len(su.Regions))
			for i, r := range su.Regions {
				regions[i] = r
			}
			currentStatus["regions"] = preserveRegionTransitions(currentStatus["regions"], regions, now)
		}
		if su.Placement != nil {
			// #3373 — effective placement reflection.
			currentStatus["placement"] = su.Placement
		}
		if su.PlacementRecon != "" {
			// #3969 §7.4 — the ONE recon status value (string), distinct from
			// the legacy `status.placement` object above. Reconciled /
			// Reconciling / Degraded — never a second contradictory class.
			currentStatus["placementRecon"] = su.PlacementRecon
			// The plain reason is set (or cleared) alongside the status so a
			// stale reason never lingers once the placement reconciles green.
			currentStatus["placementReason"] = su.PlacementReason
		}
		if su.ObservedTargets != nil {
			// #3969 §7.4 — the observed per-target rollup the Topology tab
			// reads. One status value, never two.
			currentStatus["targets"] = su.ObservedTargets
		}
		if su.ContinuumRef != "" {
			// #4416 — the back-pointer to this Application's per-app Continuum DR
			// contract, closing the #4212 spine→Continuum round-trip.
			currentStatus["continuumRef"] = su.ContinuumRef
		}
		if su.GiteaRepo != "" {
			currentStatus["giteaRepo"] = su.GiteaRepo
		}
		if su.Installed != nil {
			currentStatus["installedBlueprint"] = su.Installed
		}
		if su.Released != nil {
			currentStatus[releasedSettings] = su.Released
		}
		if su.LastReconciledAt != "" {
			currentStatus["lastReconciledAt"] = su.LastReconciledAt
		}
		if su.PerCluster != nil {
			// G117.6 — slice of map[string]interface{} → []interface{} for
			// the dynamic client's NestedSlice contract.
			perCluster := make([]interface{}, len(su.PerCluster))
			for i, c := range su.PerCluster {
				perCluster[i] = c
			}
			currentStatus["perCluster"] = perCluster
		}

		// Replace Ready (and Serving, when this pass observed it); preserve
		// unrelated conditions. ADR-0015 D7 — lastTransitionTime moves only
		// when the condition's status actually changed.
		prior := currentStatus["conditions"]
		conditions := []interface{}{}
		if existing, ok := prior.([]interface{}); ok {
			for _, c := range existing {
				cm, ok := c.(map[string]interface{})
				if !ok {
					continue
				}
				t, _ := cm["type"].(string)
				if t == "Ready" || (t == ConditionServing && su.Serving != nil) || (t == ConditionOrgIdentity && su.Identity != nil) || (t == ConditionSettingsOffered && su.Settings != nil) {
					continue
				}
				conditions = append(conditions, c)
			}
		}
		conditions = append(conditions, map[string]interface{}{
			"type":               "Ready",
			"status":             su.Ready,
			"reason":             su.Reason,
			"message":            su.Message,
			"lastTransitionTime": now,
		})
		for _, c := range []struct {
			typ string
			v   *condValue
		}{{ConditionServing, su.Serving}, {ConditionOrgIdentity, su.Identity}, {ConditionSettingsOffered, su.Settings}} {
			if c.v == nil || c.v.Status == "" {
				continue
			}
			conditions = append(conditions, map[string]interface{}{
				"type":               c.typ,
				"status":             c.v.Status,
				"reason":             c.v.Reason,
				"message":            c.v.Message,
				"lastTransitionTime": now,
			})
		}
		currentStatus["conditions"] = preserveConditionTransitions(prior, conditions)

		// A pass that changes nothing but the time of the pass writes
		// nothing: the write would wake the watches for no answer, and a
		// second pass over an unchanged object makes no write at all.
		if statusUnchangedButTime(latest.Object["status"], currentStatus) {
			return nil
		}
		latest.Object["status"] = currentStatus

		if _, err := r.Dynamic.Resource(ApplicationGVR).Namespace(latest.GetNamespace()).
			UpdateStatus(ctx, latest, metav1.UpdateOptions{}); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			// Return the raw error so RetryOnConflict can recognise a 409
			// Conflict and re-run the closure with the fresh resourceVersion.
			return err
		}
		return nil
	})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("update status: %w", err)
	}
	return nil
}

// statusUnchangedButTime reports whether the status a pass computed (next)
// equals the stored one (prior) in everything but status.lastReconciledAt. The
// two are compared as JSON, so a value read back from the API equals the one a
// pass computes. A stored status without lastReconciledAt is never unchanged
// when the pass sets it.
func statusUnchangedButTime(prior interface{}, next map[string]interface{}) bool {
	p, ok := prior.(map[string]interface{})
	if !ok {
		return false
	}
	if _, had := p["lastReconciledAt"]; !had {
		if _, set := next["lastReconciledAt"]; set {
			return false
		}
	}
	strip := func(m map[string]interface{}) ([]byte, error) {
		c := make(map[string]interface{}, len(m))
		for k, v := range m {
			if k != "lastReconciledAt" {
				c[k] = v
			}
		}
		return json.Marshal(c)
	}
	a, errA := strip(p)
	b, errB := strip(next)
	return errA == nil && errB == nil && string(a) == string(b)
}

// isBootstrapOwned reports whether the Application is a bootstrap-owned
// instance (spec.bootstrap=true) — the canonical CR a bootstrap-kit
// chart self-registers for its slot-installed HelmRelease (#3370).
func isBootstrapOwned(app *unstructured.Unstructured) bool {
	b, _, _ := unstructured.NestedBool(app.Object, "spec", "bootstrap")
	return b
}

// reconcileBootstrapOwned — #3370 ADOPTION path for bootstrap-owned
// Applications. Status-only: observe the owning HelmRelease named by
// spec.helmRelease and mirror its Ready condition onto the Application.
// NEVER renders, NEVER fans out, NEVER touches Gitea — those would
// duplicate the install the bootstrap-kit HR already owns (the unit
// tests assert zero HelmRelease writes on this path).
func (r *Reconciler) reconcileBootstrapOwned(ctx context.Context, app *unstructured.Unstructured) error {
	now := time.Now().UTC().Format(time.RFC3339)

	hrName, _, _ := unstructured.NestedString(app.Object, "spec", "helmRelease", "name")
	hrNamespace, _, _ := unstructured.NestedString(app.Object, "spec", "helmRelease", "namespace")
	if hrNamespace == "" {
		hrNamespace = "flux-system"
	}
	if hrName == "" {
		// No HR ref — the CR is still the canonical representation,
		// but there is nothing to observe. Surface Pending so the
		// console shows an honest "unobserved" state rather than a
		// fabricated Ready.
		return r.updateStatus(ctx, app, statusUpdate{
			Phase:            PhasePending,
			Reason:           ReasonBootstrapAdopted,
			Message:          "bootstrap-owned instance declares no spec.helmRelease to observe",
			Ready:            "False",
			LastReconciledAt: now,
		})
	}

	hr, err := r.Dynamic.Resource(FluxHelmReleaseGVR).Namespace(hrNamespace).
		Get(ctx, hrName, metav1.GetOptions{})
	if err != nil {
		if isNotFound(err) {
			return r.updateStatus(ctx, app, statusUpdate{
				Phase:            PhasePending,
				Reason:           ReasonBootstrapAdopted,
				Message:          fmt.Sprintf("owning HelmRelease %s/%s not found", hrNamespace, hrName),
				Ready:            "False",
				LastReconciledAt: now,
			})
		}
		return fmt.Errorf("bootstrap-owned: get HelmRelease %s/%s: %w", hrNamespace, hrName, err)
	}

	phase := PhaseProvisioning
	ready := "Unknown"
	message := fmt.Sprintf("adopted bootstrap install %s/%s (no Ready condition yet)", hrNamespace, hrName)
	conds, _, _ := unstructured.NestedSlice(hr.Object, "status", "conditions")
	for _, c := range conds {
		cm, ok := c.(map[string]interface{})
		if !ok {
			continue
		}
		if cm["type"] != "Ready" {
			continue
		}
		hrMsg, _ := cm["message"].(string)
		switch cm["status"] {
		case "True":
			phase = PhaseReady
			ready = "True"
			message = fmt.Sprintf("adopted bootstrap install %s/%s: %s", hrNamespace, hrName, hrMsg)
		case "False":
			phase = PhaseDegraded
			ready = "False"
			message = fmt.Sprintf("adopted bootstrap install %s/%s not Ready: %s", hrNamespace, hrName, hrMsg)
		}
		break
	}

	// ADR-0015 D8 — a DR-capable platform Application is delivered from
	// Git: its slot HelmRelease's topology values and its Continuum ride in
	// the Sovereign region repo's per-region platform files
	// (platform_region_files.go), never an API-created Continuum. The
	// adoption path still renders NO HelmRelease (the slot owns the
	// install). A non-DR app, or one whose slot chart does not consume the
	// topology contract, gets no Continuum. Errors surface as Degraded so a
	// missing delivery retries (never silently passes); a compare-and-swap
	// lost to a Continuum commit requeues without Degraded.
	continuumRef, cerr := r.reconcilePlatformRegionFiles(ctx, app, hr)
	if cerr != nil {
		if errors.Is(cerr, errRegionFileMoved) {
			return cerr
		}
		return r.markDegraded(ctx, app, ReasonGiteaError,
			fmt.Sprintf("platform region files (ADR-0015 D8): %v", cerr))
	}

	// #4601 — project the EFFECTIVE per-region DR placement onto
	// status.placement so the per-app Topology DR strip can render the
	// primary↔standby split for this adopted spine app. The bootstrap-owned
	// path NEVER wrote status.placement before, so every DR spine app
	// (spine-gitea/harbor/keycloak/openbao) had an empty status.placement
	// despite a live Continuum lease. We resolve the static plan from the
	// app's own spec, then override the primary with the live Continuum
	// leaseHolder + surface lag/leaseHeld. A non-DR bootstrap app (singleton
	// shared-pg, single-region, no Continuum) projects the static singleton
	// plan (primary + empty standbys) with no lag/leaseHeld. Read-only — this
	// never changes which region is primary, only REPORTS it.
	placementProjection := r.bootstrapPlacementProjection(ctx, app, continuumRef)

	// Churn guard: a status write bumps resourceVersion → MODIFIED
	// watch event → another reconcile. The normal path's Gitea
	// byte-equality short-circuit naturally dampens that loop; this
	// status-only path has no such stage, so skip the write when
	// nothing meaningful changed (proven hot-looping at ~600ms/CR on
	// the envtest adoption walk without this). The continuumRef is part
	// of the changed-set: an adoption that just minted its Continuum must
	// write the back-ref even when the HR phase is unchanged. The
	// placement projection is part of the changed-set too: a freshly-flipped
	// lease (primary moved region) must re-write status.placement even when
	// the adopted HR's phase is unchanged.
	if bootstrapStatusUnchanged(app, phase, message, ready) &&
		bootstrapContinuumRefUnchanged(app, continuumRef) &&
		bootstrapPlacementUnchanged(app, placementProjection) {
		return nil
	}

	r.Log.Info("bootstrap-owned adoption: status-only reconcile",
		"app", app.GetName(),
		"namespace", app.GetNamespace(),
		"helmRelease", hrNamespace+"/"+hrName,
		"phase", phase,
		"continuumRef", continuumRef)

	return r.updateStatus(ctx, app, statusUpdate{
		Phase:            phase,
		Reason:           ReasonBootstrapAdopted,
		Message:          message,
		Ready:            ready,
		LastReconciledAt: now,
		ContinuumRef:     continuumRef,
		Placement:        placementProjection,
	})
}

// bootstrapPlacementProjection resolves the effective per-region DR placement
// projection for an adopted (bootstrap-owned) Application and folds in the
// live Continuum status (#4601). The adoption path is status-only — it never
// resolves a fan-out render — so we resolve the placement plan directly from
// the Application's own spec.placement + spec.regions (the same inputs
// reconcileBootstrapContinuum uses), then read the per-app Continuum CR named
// by continuumRef (falling back to the deterministic `dr-<app>` name) to
// override the primary with the live leaseHolder + surface
// replicationLagSeconds/leaseHeld.
//
// Returns nil (status.placement untouched) only when the spec has no
// resolvable placement plan (no regions / unparseable spec) — never an error,
// because a placement PROJECTION must never fail an adoption reconcile (the
// HR observation is the load-bearing signal).
func (r *Reconciler) bootstrapPlacementProjection(
	ctx context.Context,
	app *unstructured.Unstructured,
	continuumRef string,
) map[string]interface{} {
	spec, err := parseSpec(app)
	if err != nil {
		return nil
	}
	if spec.Placement == "" || len(spec.Regions) == 0 {
		return nil
	}
	plan, perr := placement.Resolve(spec.Placement, spec.Regions)
	if perr != nil {
		// Unresolvable placement (e.g. singleton with >1 region) — do not
		// fabricate a projection; leave status.placement untouched.
		r.Log.Warn("bootstrap-owned: placement resolve failed; no status.placement projection",
			"app", app.GetName(), "placement", spec.Placement, "err", perr)
		return nil
	}
	// Read the live Continuum status (if a CR exists for this app). Prefer the
	// back-ref the producer just minted; when that is empty (e.g. the Blueprint
	// is not yet in the catalog so reconcileBootstrapContinuum deferred the
	// mint, but a CR from a prior reconcile already exists) fall back to the
	// deterministic `dr-<app>` name in the app's namespace so the live lease
	// still drives the projection. A read error degrades to the static-plan
	// projection rather than failing the reconcile — the static plan still
	// gives the UI a primary/standby split.
	ref := continuumRef
	if ref == "" {
		ref = app.GetNamespace() + "/" + ContinuumNameFor(app.GetName())
	}
	cs, cerr := r.readContinuumDRStatus(ctx, ref)
	if cerr != nil {
		r.Log.Warn("bootstrap-owned: Continuum status read failed; static placement projection",
			"app", app.GetName(), "continuumRef", ref, "err", cerr)
		cs = nil
	}

	// #4605 follow-up — CNPG-backed / non-spine fallback. A shared-data
	// bootstrap app (shared-pg / shared-pg-b / shared-pg-c) carries NO
	// back-referenced continuumRef and has NO per-app `dr-<app>` CR: its DR is
	// governed by the platform-scope cnpg-pair Continuum, not a per-app one.
	// AND its spec.regions is the `platform-bootstrap-owned-host` placeholder,
	// so the static plan has no real primary/standby to project. When we found
	// no per-app Continuum, the plan has no real regions, AND the app declares a
	// DR posture (active-hot-standby / active-passive), resolve the
	// platform-scope cnpg-pair Continuum so the live region-a→region-b
	// WAL-streaming truth (normalized leaseHolder + hotStandbyRegions + lag +
	// LeaseHeld) drives the projection.
	//
	// The DR-mode gate is load-bearing: a SINGLETON shared bootstrap app
	// (harbor / openbao / newapi on a single-region data plane) must NOT inherit
	// the cnpg-pair's hot-standby region split — it is a single-cluster app, not
	// a DR contract. Singletons keep their static (placeholder) projection here;
	// correcting the singleton placeholder is out of scope for this DR fix.
	if cs == nil && !planHasRealRegions(plan) && isDRPlacementMode(plan.Mode) {
		pcs, perr := r.resolvePlatformScopeContinuumStatus(ctx)
		if perr != nil {
			r.Log.Warn("bootstrap-owned: platform-scope Continuum read failed; static placement projection",
				"app", app.GetName(), "err", perr)
		} else if pcs != nil {
			cs = pcs
		}
	}

	return buildPlacementProjection(plan, cs)
}

// isDRPlacementMode reports whether the resolved placement mode is one of the
// two single-primary DR postures (active-hot-standby / active-passive) that
// have a primary↔standby flip a Continuum drives. A singleton / active-active
// mode is NOT a DR contract — it must not resolve a cnpg-pair Continuum's
// region split. (#4605 follow-up.)
func isDRPlacementMode(mode string) bool {
	return mode == placement.ModeActiveHotStandby || mode == placement.ModeActivePassive
}

// planHasRealRegions reports whether the resolved placement plan carries any
// host-cluster region other than the `platform-bootstrap-owned-host`
// placeholder literal (#4605 follow-up). A bootstrap app whose spec.regions is
// only the placeholder resolves to a plan with no real region — its DR truth
// must come from the governing Continuum, not the placeholder plan.
func planHasRealRegions(plan placement.Plan) bool {
	for _, rp := range plan.Regions {
		if rp.Name != platformBootstrapOwnedHostRegion {
			return true
		}
	}
	return false
}

// bootstrapContinuumRefUnchanged reports whether the Application's current
// status already carries the given Continuum back-ref (#4416). Part of the
// adoption-path churn guard so a freshly-minted Continuum still writes its
// back-ref even when the adopted HR's phase is unchanged.
func bootstrapContinuumRefUnchanged(app *unstructured.Unstructured, continuumRef string) bool {
	if continuumRef == "" {
		// Nothing to write — never forces an extra status write on the
		// non-DR adoption path.
		return true
	}
	cur, _, _ := unstructured.NestedString(app.Object, "status", "continuumRef")
	return cur == continuumRef
}

// bootstrapPlacementUnchanged reports whether the Application's current
// status.placement already carries the DR projection keys (#4601) the next
// reconcile would write. Part of the adoption-path churn guard: a freshly
// flipped lease (primaryRegion moved) must re-write status.placement even
// when the adopted HR phase is unchanged, but a steady-state reconcile must
// NOT churn. A nil projection (no resolvable plan) is treated as "unchanged"
// so it never forces an extra write on the non-DR adoption path.
//
// We compare only the DR-projection keys (mode / primaryRegion /
// standbyRegions / replicationLagSeconds / leaseHeld), not the whole
// status.placement object — the #3373 {vcluster,source,regions,clusters}
// keys are not written on the bootstrap path, so comparing them would always
// report "changed".
func bootstrapPlacementUnchanged(app *unstructured.Unstructured, projection map[string]interface{}) bool {
	if projection == nil {
		return true
	}
	cur, _, _ := unstructured.NestedMap(app.Object, "status", "placement")
	if cur == nil {
		return false
	}
	for _, k := range []string{"mode", "primaryRegion", "standbyRegions", "replicationLagSeconds", "leaseHeld"} {
		want, wantSet := projection[k]
		got, gotSet := cur[k]
		if wantSet != gotSet {
			return false
		}
		if !wantSet {
			continue
		}
		if !placementValueEqual(want, got) {
			return false
		}
	}
	return true
}

// placementValueEqual compares two status.placement values for churn-guard
// equality, normalising the slice case (the projection writes
// []interface{} for standbyRegions; the re-fetched status carries the same
// shape, but a defensive element-wise compare keeps the guard robust to
// client round-trip typing).
func placementValueEqual(want, got interface{}) bool {
	ws, wOK := want.([]interface{})
	gs, gOK := got.([]interface{})
	if wOK || gOK {
		if !wOK || !gOK || len(ws) != len(gs) {
			return false
		}
		for i := range ws {
			if fmt.Sprintf("%v", ws[i]) != fmt.Sprintf("%v", gs[i]) {
				return false
			}
		}
		return true
	}
	return fmt.Sprintf("%v", want) == fmt.Sprintf("%v", got)
}

// bootstrapStatusUnchanged reports whether the Application's current
// status already carries the given adoption phase + Ready condition for the
// current generation. An upgrade of the adopted release changes the spec
// (blueprintRef.version) but often neither phase nor message; a status left at
// the old generation reads as "still in progress" to kstatus whatever its
// conditions say, so the new generation is a change (one write per generation).
func bootstrapStatusUnchanged(app *unstructured.Unstructured, phase, message, ready string) bool {
	if observed, _, _ := unstructured.NestedInt64(app.Object, "status", "observedGeneration"); observed != app.GetGeneration() {
		return false
	}
	curPhase, _, _ := unstructured.NestedString(app.Object, "status", "phase")
	if curPhase != phase {
		return false
	}
	conds, _, _ := unstructured.NestedSlice(app.Object, "status", "conditions")
	for _, c := range conds {
		cm, ok := c.(map[string]interface{})
		if !ok {
			continue
		}
		if cm["type"] != "Ready" {
			continue
		}
		reason, _ := cm["reason"].(string)
		msg, _ := cm["message"].(string)
		status, _ := cm["status"].(string)
		return reason == ReasonBootstrapAdopted && msg == message && status == ready
	}
	return false
}

// markPending is a one-shot status writer for "valid spec, parent
// missing" cases.
func (r *Reconciler) markPending(ctx context.Context, app *unstructured.Unstructured, reason, message string) error {
	return r.updateStatus(ctx, app, statusUpdate{
		Phase:   PhasePending,
		Reason:  reason,
		Message: message,
		Ready:   "False",
	})
}

// markFailed is the "spec is invalid" terminal.
func (r *Reconciler) markFailed(ctx context.Context, app *unstructured.Unstructured, reason, message string) error {
	return r.updateStatus(ctx, app, statusUpdate{
		Phase:   PhaseFailed,
		Reason:  reason,
		Message: message,
		Ready:   "False",
	})
}

// markDegraded is for transient non-fatal errors (Gitea 5xx, render
// errors). Re-queues so the controller retries.
func (r *Reconciler) markDegraded(ctx context.Context, app *unstructured.Unstructured, reason, message string) error {
	return r.updateStatus(ctx, app, statusUpdate{
		Phase:   PhaseDegraded,
		Reason:  reason,
		Message: message,
		Ready:   "False",
	})
}

// parseSpec extracts the typed view of Application.spec from the
// unstructured object. Returns an error iff a field that the CRD
// schema would have caught is missing — defensive: in test the schema
// isn't enforced.
type appSpec struct {
	EnvironmentRef   string
	BlueprintName    string
	BlueprintVersion string
	Placement        string
	Regions          []string
	Parameters       map[string]interface{}

	// ── #3373 instance-level placement (object form of
	// `spec.placement`) ──────────────────────────────────────────
	//
	// `spec.placement` accepts TWO wire forms:
	//   string — the legacy BCP-posture enum (parsed into Placement
	//            above).
	//   object — {vcluster, regions, clusters, mode}: mode lands in
	//            Placement; the WHERE lands here. vcluster is not read
	//            (NET-223: no tier pivot; logIgnoredTier logs it).

	// PlacementClusters — instance override of the topology
	// variant's PlacementSpec.Clusters (fan-out narrowing).
	PlacementClusters []string

	// PlacementRegions — instance override of the legacy top-level
	// spec.regions[]; when non-empty it replaces Regions for
	// placement resolution (parseSpec applies the override).
	PlacementRegions []string

	// DependsOn — #3370 backing-service wiring. Each entry names
	// another Application (the backing instance) this Application
	// consumes + optionally the Context it occupies there. The
	// reconciler resolves each entry to the backing instance's
	// HelmRelease(s) and stamps Flux `spec.dependsOn` on every HR it
	// renders — the runtime wiring stays purely Flux.
	DependsOn []dependsOnRef

	// ── #3969 application-centric Placement (desired-state targets) ──
	//
	// PlacementTargets — the canonical desired-state placement: a list
	// of targets, each = region × cluster × vCluster × data-role
	// (Primary|Standby, with a Standby type Hot|Cold). When non-empty it
	// is the source of truth; the pattern (singleton / active-passive /
	// active-hot-standby / active-active) is DERIVED via DerivePattern,
	// never stored. Parsed from `spec.placement.targets[]`. Empty ⇒ the
	// legacy `Placement` posture string drives the fan-out (back-compat).
	PlacementTargets []bpv1alpha1.PlacementTarget

	// OwnedDependencies — #3969 per-owned-dependency cascade overrides
	// parsed from `spec.placement.ownedDependencies[]`. An owned
	// (private) backing service follows the consumer's placement by
	// DEFAULT; an entry with Follow:false decouples it. Absent ⇒ every
	// owned dep follows.
	OwnedDependencies []bpv1alpha1.OwnedDependencyOverride
}

// dependsOnRef is one parsed spec.dependsOn[] entry (#3370).
type dependsOnRef struct {
	Name      string
	Namespace string
	Context   string
}

func parseSpec(app *unstructured.Unstructured) (appSpec, error) {
	out := appSpec{}
	envRef, _, _ := unstructured.NestedString(app.Object, "spec", "environmentRef")
	if envRef == "" {
		return out, errors.New("spec.environmentRef is required")
	}
	out.EnvironmentRef = envRef

	bpName, _, _ := unstructured.NestedString(app.Object, "spec", "blueprintRef", "name")
	if bpName == "" {
		return out, errors.New("spec.blueprintRef.name is required")
	}
	out.BlueprintName = bpName

	bpVer, _, _ := unstructured.NestedString(app.Object, "spec", "blueprintRef", "version")
	if bpVer == "" {
		return out, errors.New("spec.blueprintRef.version is required")
	}
	out.BlueprintVersion = bpVer

	// G93.2 (Refs #2667) — spec.placement is OPTIONAL. When the
	// operator omits it, the controller derives the effective default
	// from the Blueprint's placementSchema.{default,defaultOnMultiRegion}
	// + the Sovereign-wide BCP topology (SOVEREIGN_BCP_TOPOLOGY env).
	// Empty here is propagated; the reconciler stamps the derived value
	// before validating against placementSchema.modes[]. This is the
	// seam that makes a fresh marketplace install on a multi-region
	// Sovereign land on active-hotstandby zero-touch for every
	// CNPG-backed Blueprint that declares defaultOnMultiRegion.
	// #3373 — `spec.placement` is dual-form: legacy string (BCP-posture
	// enum) OR object {vcluster, regions, clusters, mode}. The object
	// form is the founder-ratified instance-placement law: WHERE an
	// instance runs is one declared Git-committed field, defaulted from
	// the Blueprint — never per-app code. Its vcluster is not read
	// (NET-223).
	if pl, found, serr := unstructured.NestedString(app.Object, "spec", "placement"); serr == nil && found {
		out.Placement = pl
	} else if plMap, mfound, merr := unstructured.NestedMap(app.Object, "spec", "placement"); merr == nil && mfound && plMap != nil {
		if mode, ok := plMap["mode"].(string); ok {
			out.Placement = mode
		}
		if raw, exists := plMap["clusters"]; exists {
			items, ok := raw.([]interface{})
			if !ok {
				return out, fmt.Errorf("spec.placement.clusters is not a list: %T", raw)
			}
			for _, it := range items {
				s, ok := it.(string)
				if !ok {
					return out, fmt.Errorf("spec.placement.clusters[] entry is not a string: %T", it)
				}
				out.PlacementClusters = append(out.PlacementClusters, s)
			}
		}
		if raw, exists := plMap["regions"]; exists {
			items, ok := raw.([]interface{})
			if !ok {
				return out, fmt.Errorf("spec.placement.regions is not a list: %T", raw)
			}
			for _, it := range items {
				s, ok := it.(string)
				if !ok {
					return out, fmt.Errorf("spec.placement.regions[] entry is not a string: %T", it)
				}
				out.PlacementRegions = append(out.PlacementRegions, s)
			}
		}

		// #3969 — the canonical desired-state placement: spec.placement.targets[].
		// Each target = {region, cluster, vcluster, role Primary|Standby,
		// standbyType Hot|Cold}. When present it is the source of truth; the
		// pattern is DERIVED (never stored) and the capability gate validates it.
		if raw, exists := plMap["targets"]; exists {
			targets, perr := parsePlacementTargets(raw)
			if perr != nil {
				return out, perr
			}
			out.PlacementTargets = targets
		}

		// #3969 — per-owned-dependency cascade overrides.
		// spec.placement.ownedDependencies[]. Absent ⇒ every owned dep follows;
		// an entry with follow:false decouples that owned dep.
		if raw, exists := plMap["ownedDependencies"]; exists {
			overrides, perr := parseOwnedDependencies(raw)
			if perr != nil {
				return out, perr
			}
			out.OwnedDependencies = overrides
		}
	}

	rgRaw, _, _ := unstructured.NestedSlice(app.Object, "spec", "regions")
	if len(rgRaw) == 0 {
		return out, errors.New("spec.regions[] is required and must be non-empty")
	}
	for _, r := range rgRaw {
		s, ok := r.(string)
		if !ok {
			return out, fmt.Errorf("spec.regions[] entry is not a string: %T", r)
		}
		out.Regions = append(out.Regions, s)
	}

	// #3373 — placement.regions (the instance's declared WHERE) wins
	// over the legacy top-level spec.regions[] when both are present.
	if len(out.PlacementRegions) > 0 {
		out.Regions = out.PlacementRegions
	}

	params, _, _ := unstructured.NestedMap(app.Object, "spec", "parameters")
	out.Parameters = params

	// UAT row 60 (Refs #3375) — the G117.6 `spec.topology` STRING read that
	// used to live here is gone, and no `Topology` field replaces it. The CRD
	// types `spec.topology` as an OBJECT (application.yaml:221 — autoFailover /
	// rto / rpo / minReplicas), so NestedString could only ever return "" and
	// the apiserver rejects a string there regardless. The field it fed was
	// therefore a permanently-empty "operator override" that silently disabled
	// ResolveTopology's override branch. The operator's posture is read from
	// `spec.placement(.mode)` above (out.Placement) and reaches the fan-out via
	// topologyOverrideFromPlacement.

	// #3370 — optional spec.dependsOn[] backing-service wiring.
	depsRaw, _, _ := unstructured.NestedSlice(app.Object, "spec", "dependsOn")
	for _, d := range depsRaw {
		dm, ok := d.(map[string]interface{})
		if !ok {
			continue
		}
		ref := dependsOnRef{}
		ref.Name, _ = dm["name"].(string)
		ref.Namespace, _ = dm["namespace"].(string)
		ref.Context, _ = dm["context"].(string)
		if ref.Name == "" {
			continue
		}
		out.DependsOn = append(out.DependsOn, ref)
	}

	return out, nil
}

// envSpec is the parsed view of Environment.spec.
type envParsedSpec struct {
	OrganizationRef string
	EnvType         string
	Placement       string
	Regions         []map[string]interface{}
}

func parseEnvSpec(env *unstructured.Unstructured) (envParsedSpec, error) {
	out := envParsedSpec{}
	orgRef, _, _ := unstructured.NestedString(env.Object, "spec", "organizationRef")
	if orgRef == "" {
		return out, errors.New("environment spec.organizationRef is required")
	}
	out.OrganizationRef = orgRef

	envType, _, _ := unstructured.NestedString(env.Object, "spec", "envType")
	if envType == "" {
		return out, errors.New("environment spec.envType is required")
	}
	out.EnvType = envType

	pl, _, _ := unstructured.NestedString(env.Object, "spec", "placement")
	out.Placement = pl

	regions, _, _ := unstructured.NestedSlice(env.Object, "spec", "regions")
	for _, r := range regions {
		m, ok := r.(map[string]interface{})
		if !ok {
			continue
		}
		out.Regions = append(out.Regions, m)
	}
	return out, nil
}

// blueprintAllowedModes reads spec.placementSchema.modes from a
// Blueprint and returns the list of allowed placement modes. Empty
// slice when the field is absent (treated as "all modes allowed" by
// placement.AllowedByBlueprint).
func blueprintAllowedModes(bp *unstructured.Unstructured) []string {
	raw, _, _ := unstructured.NestedSlice(bp.Object, "spec", "placementSchema", "modes")
	out := make([]string, 0, len(raw))
	for _, r := range raw {
		if s, ok := r.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// blueprintDefaultPlacement reads `spec.placementSchema.default` from a
// Blueprint — the single-knob default the Application CR picks up when
// `spec.placement` is empty AND the Sovereign is single-region OR the
// Blueprint did not declare `defaultOnMultiRegion`. Empty when absent.
// G93.2 (Refs #2667) companion of blueprintDefaultOnMultiRegion.
func blueprintDefaultPlacement(bp *unstructured.Unstructured) string {
	s, _, _ := unstructured.NestedString(bp.Object, "spec", "placementSchema", "default")
	return s
}

// blueprintDefaultOnMultiRegion reads
// `spec.placementSchema.defaultOnMultiRegion` from a Blueprint — the
// G93.2 (Refs #2667) declarative seam that lets a CNPG-backed Blueprint
// opt every Application of its kind into active-hotstandby on a
// multi-region Sovereign without per-call wiring. Empty when absent
// (the controller then falls back to placementSchema.default).
func blueprintDefaultOnMultiRegion(bp *unstructured.Unstructured) string {
	s, _, _ := unstructured.NestedString(bp.Object, "spec", "placementSchema", "defaultOnMultiRegion")
	return s
}

// parseBlueprintTopology reads `spec.topology` from a Blueprint and
// returns the typed v1alpha1.Topology. Returns nil when the field is
// absent OR the round-trip fails (defensive — admission gate is the
// authoritative shape check, but legacy Blueprints predating W1.B1
// have no topology block at all).
//
// G117.6 (Refs #2745).
func parseBlueprintTopology(bp *unstructured.Unstructured) *bpv1alpha1.Topology {
	if bp == nil {
		return nil
	}
	raw, found, err := unstructured.NestedMap(bp.Object, "spec", "topology")
	if err != nil || !found || raw == nil {
		return nil
	}
	// JSON round-trip via the standard library — unstructured maps use
	// the JSON tags on the typed struct.
	js, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	out := &bpv1alpha1.Topology{}
	if err := json.Unmarshal(js, out); err != nil {
		return nil
	}
	if len(out.Supported) == 0 {
		return nil
	}
	return out
}

// blueprintChart reads `spec.manifests.chart` from a Blueprint. Used
// as the per-cluster HR's chart name when the Blueprint declares the
// legacy short-form chart reference. Empty when absent.
func blueprintChart(bp *unstructured.Unstructured) string {
	if bp == nil {
		return ""
	}
	c, _, _ := unstructured.NestedString(bp.Object, "spec", "manifests", "chart")
	return c
}

// fanoutOwnerLabels builds the org / env-type / app-uid label set the
// reconciler stamps on every per-cluster HelmRelease AND (#3375 DoD-3)
// the per-app Continuum CR, so both participate in the same
// observability rollup + cascade-delete. Extracted into a helper so the
// fan-out and the Continuum producer cannot drift apart.
func fanoutOwnerLabels(envSpec envParsedSpec, app *unstructured.Unstructured) map[string]string {
	return map[string]string{
		"catalyst.openova.io/organization": envSpec.OrganizationRef,
		"catalyst.openova.io/env-type":     envSpec.EnvType,
		LabelAppUID:                        string(app.GetUID()),
	}
}

// recordedReleaseNames are the names of the releases this Application
// already has, per region id: status.perCluster[].hr by
// status.perCluster[].region, recorded by the reconcile that rendered those
// releases into the region files (NET-227). The fan-out keeps a recorded name
// (render.FanoutInputs.Existing), so stripping the tier prefix from the
// Blueprint data renames no release: a renamed release is an uninstall and a
// fresh install. The names are read from the object Reconcile holds, so this
// costs no call; the region file of each region would cost a Gitea read per
// region on every reconcile of an Application outside Continuum governance.
func recordedReleaseNames(app *unstructured.Unstructured) map[string][]string {
	rows, _, _ := unstructured.NestedSlice(app.Object, "status", "perCluster")
	out := map[string][]string{}
	for _, row := range rows {
		m, ok := row.(map[string]interface{})
		if !ok {
			continue
		}
		hr, _ := m["hr"].(string)
		region, _ := m["region"].(string)
		if hr == "" || region == "" {
			continue
		}
		out[region] = append(out[region], hr)
	}
	return out
}

// narrowToStoredClusters is the variant an Application renders when its
// spec.placement.clusters narrows the Blueprint's (#3373): the stored list in
// place of the Blueprint's clusters, each with the role the Blueprint declares
// for it. Copy-on-write: the Blueprint-derived variant is shared state. A
// stored identifier that is not a key of the Blueprint's roles takes the role
// declared for the cluster of the same region (clusterregistry.Position): a
// list stored before NET-227 names `rtz-A`/`mgmt-A` where the data now names
// `A`, and without this lookup it would find no role, so a singleton would
// render passive on every leg and an active-passive pair could swap.
func narrowToStoredClusters(variant *bpv1alpha1.TopologyVariant, stored []string) *bpv1alpha1.TopologyVariant {
	if len(stored) == 0 {
		return variant
	}
	v := *variant
	p := *variant.Placement
	p.Clusters = stored
	if len(p.Roles) > 0 {
		declared := p.Roles
		keys := make([]string, 0, len(declared))
		for k := range declared {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		roles := make(map[string]string, len(stored))
		for _, c := range stored {
			if role, ok := declared[c]; ok {
				roles[c] = role
				continue
			}
			pos, ok := clusterregistry.Position(c)
			if !ok {
				continue
			}
			for _, k := range keys {
				if kp, kok := clusterregistry.Position(k); kok && kp == pos {
					roles[c] = declared[k]
					break
				}
			}
		}
		p.Roles = roles
	}
	v.Placement = &p
	return &v
}

// placementClusters returns the variant's PlacementSpec.Clusters slice
// (or nil-safe empty slice) for diagnostic log lines.
func placementClusters(v *bpv1alpha1.TopologyVariant) []string {
	if v == nil || v.Placement == nil {
		return nil
	}
	return v.Placement.Clusters
}

// firstNonEmpty returns the first non-empty string from the args.
// Used as a Blueprint-chart fallback (Blueprint's manifest.chart >
// Blueprint name).
func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}

// logIgnoredTier logs, once per object, the placement tiers a stored
// Application or Blueprint still names. NET-223 removed the tier pivot:
// every release is placed on the region's host cluster, so these values
// change nothing. An object that names no tier is not logged.
func (r *Reconciler) logIgnoredTier(obj *unstructured.Unstructured) {
	if obj == nil {
		return
	}
	fields := ignoredTierFields(obj)
	if len(fields) == 0 {
		return
	}
	key := strings.Join([]string{obj.GetKind(), obj.GetNamespace(), obj.GetName(), string(obj.GetUID())}, "/")
	if _, seen := r.tierLogged.LoadOrStore(key, struct{}{}); seen {
		return
	}
	r.Log.Info("placement tier ignored: the release is placed on the region's host cluster",
		"kind", obj.GetKind(),
		"namespace", obj.GetNamespace(),
		"name", obj.GetName(),
		"fields", fields)
}

// ignoredTierFields returns `<path>=<value>` for every tier obj names: the
// vcluster of spec.placement and of each spec.placement.targets[] entry (an
// Application), spec.placementSchema.vcluster, spec.defaultPlacement.vcluster,
// spec.allowedPlacements[] and the placement.tier of each
// spec.topology.perTopology variant (a Blueprint). "" and "host" name no tier.
func ignoredTierFields(obj *unstructured.Unstructured) []string {
	var out []string
	add := func(path string, v interface{}) {
		s, isString := v.(string)
		if v == nil || (isString && bpv1alpha1.NormalizeVCluster(strings.TrimSpace(s)) == "") {
			return
		}
		out = append(out, fmt.Sprintf("%s=%v", path, v))
	}
	if pl, ok, _ := unstructured.NestedMap(obj.Object, "spec", "placement"); ok {
		add("spec.placement.vcluster", pl["vcluster"])
		targets, _ := pl["targets"].([]interface{})
		for i, t := range targets {
			if tm, ok := t.(map[string]interface{}); ok {
				add(fmt.Sprintf("spec.placement.targets[%d].vcluster", i), tm["vcluster"])
			}
		}
	}
	for _, path := range [][]string{{"spec", "placementSchema", "vcluster"}, {"spec", "defaultPlacement", "vcluster"}} {
		v, _, _ := unstructured.NestedFieldNoCopy(obj.Object, path...)
		add(strings.Join(path, "."), v)
	}
	allowed, _, _ := unstructured.NestedSlice(obj.Object, "spec", "allowedPlacements")
	for i, a := range allowed {
		add(fmt.Sprintf("spec.allowedPlacements[%d]", i), a)
	}
	perTopology, _, _ := unstructured.NestedMap(obj.Object, "spec", "topology", "perTopology")
	bcps := make([]string, 0, len(perTopology))
	for bcp := range perTopology {
		bcps = append(bcps, bcp)
	}
	sort.Strings(bcps)
	for _, bcp := range bcps {
		v, _, _ := unstructured.NestedFieldNoCopy(obj.Object, "spec", "topology", "perTopology", bcp, "placement", "tier")
		add("spec.topology.perTopology."+bcp+".placement.tier", v)
	}
	return out
}

// branchForEnvType maps env-type → Gitea branch name per NAMING §11.2.
// Mirrors core/controllers/environment/internal/gitops/render.go's
// BranchForEnvType — duplicated until CC1 consolidates.
func branchForEnvType(envType string) string {
	switch envType {
	case "dev":
		return "develop"
	case "stg":
		return "staging"
	case "prod":
		return "main"
	case "uat", "poc":
		return envType
	default:
		return envType
	}
}

// wordpressTenantBlueprints are the Blueprint names whose per-Org WordPress
// Application derives orgDomain + adminUser from the parent Organization
// context instead of requiring the customer to type them (#4936).
// `bp-wordpress` is the marketplace/funnel bare-slug alias of
// `bp-wordpress-tenant` (same chart bytes, see the catalog-seed).
var wordpressTenantBlueprints = map[string]bool{
	"bp-wordpress-tenant": true,
	"bp-wordpress":        true,
}

// injectOrgDerivedParameters fills in the per-Org WordPress parameters the
// console 'New instance' dialog + the marketplace funnel never collect —
// orgDomain (the Org's public hostname) and adminUser.{email,displayName}
// (the Org owner identity) — from the parent Organization CR (#4936). It names
// no issuer: where the Organization's people sign in is openova.identity alone
// (resolveOrgIdentity, ADR-0069).
//
// It is a no-op unless the Blueprint is the per-Org WordPress chart, and it
// never overwrites a value the operator supplied explicitly (operator
// overlay wins). The derived orgDomain mirrors the organization-controller's
// tenant-route formula:
// `<tenantPublic.subdomain||spec.slug>.<tenantPublic.parentDomain>`.
func injectOrgDerivedParameters(blueprintName string, org *unstructured.Unstructured, params map[string]interface{}) map[string]interface{} {
	if !wordpressTenantBlueprints[blueprintName] || org == nil {
		return params
	}
	out := make(map[string]interface{}, len(params)+2)
	for k, v := range params {
		out[k] = v
	}

	// orgDomain — derive only when absent AND resolvable from the Org CR.
	if _, set := out["orgDomain"]; !set {
		if d := deriveOrgDomain(org); d != "" {
			out["orgDomain"] = d
		}
	}

	// adminUser.{email,displayName} — copy any explicit map first so an
	// operator override of either sub-field is preserved, then fill the
	// absent sub-fields from Org context.
	admin := map[string]interface{}{}
	if existing, ok := out["adminUser"].(map[string]interface{}); ok {
		for k, v := range existing {
			admin[k] = v
		}
	}
	if _, ok := admin["email"]; !ok {
		if email := deriveOrgOwnerEmail(org); email != "" {
			admin["email"] = email
		}
	}
	if _, ok := admin["displayName"]; !ok {
		if display, _, _ := unstructured.NestedString(org.Object, "spec", "displayName"); strings.TrimSpace(display) != "" {
			admin["displayName"] = display
		}
	}
	if len(admin) > 0 {
		out["adminUser"] = admin
	}

	return out
}

// deriveOrgDomain returns `<subdomain||slug>.<parentDomain>` from the
// Organization CR's spec.tenantPublic, matching the organization-controller
// tenant-route derivation. Returns "" when the Org has no public hostname
// binding (parentDomain empty) so the caller leaves orgDomain unset.
func deriveOrgDomain(org *unstructured.Unstructured) string {
	parent, _, _ := unstructured.NestedString(org.Object, "spec", "tenantPublic", "parentDomain")
	parent = strings.TrimSpace(parent)
	if parent == "" {
		return ""
	}
	sub, _, _ := unstructured.NestedString(org.Object, "spec", "tenantPublic", "subdomain")
	sub = strings.TrimSpace(sub)
	if sub == "" {
		slug, _, _ := unstructured.NestedString(org.Object, "spec", "slug")
		sub = strings.TrimSpace(slug)
	}
	if sub == "" {
		return ""
	}
	return sub + "." + parent
}

// deriveOrgOwnerEmail returns the email of the Organization owner —
// spec.owners[] entry with role=="owner", falling back to the first owner
// with a non-empty email. Returns "" when no owner email is present.
func deriveOrgOwnerEmail(org *unstructured.Unstructured) string {
	owners, _, _ := unstructured.NestedSlice(org.Object, "spec", "owners")
	firstEmail := ""
	for _, o := range owners {
		m, ok := o.(map[string]interface{})
		if !ok {
			continue
		}
		email, _ := m["email"].(string)
		email = strings.TrimSpace(email)
		if email == "" {
			continue
		}
		if firstEmail == "" {
			firstEmail = email
		}
		if role, _ := m["role"].(string); strings.EqualFold(strings.TrimSpace(role), "owner") {
			return email
		}
	}
	return firstEmail
}

// replicasFor returns the rendered replicas count for a region row.
// Standby regions always render with replicas=0 (per render.mergeValues);
// primary/active regions render with the user-supplied count or 1 when
// unset.
func replicasFor(standby bool, params map[string]interface{}) int64 {
	if standby {
		return 0
	}
	if v, ok := params["replicas"]; ok {
		switch n := v.(type) {
		case int:
			return int64(n)
		case int64:
			return n
		case float64:
			return int64(n)
		}
	}
	return 1
}

// isNotFound reports whether err is a K8s 404. Used to distinguish
// "the parent CR doesn't exist" from "transport error" without
// pulling in another import.
func isNotFound(err error) bool {
	return apierrors.IsNotFound(err)
}

// ifEmpty returns `def` when `s` is empty, else `s`.
func ifEmpty(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// types.NamespacedName wrapper used in tests (kept here for
// availability without an extra import in test files).
var _ = types.NamespacedName{}

// ConditionOrgIdentity is the Application condition that names the identity
// values the controller passed under openova.identity, or says why it passed
// none.
const ConditionOrgIdentity = "IdentityValues"

// The reasons of ConditionOrgIdentity.
const (
	ReasonIdentitySovereignRealm    = "SovereignRealm"
	ReasonIdentityOrganizationRealm = "OrganizationRealm"
	ReasonIdentityNoSovereignFQDN   = "NoSovereignFQDN"
	ReasonIdentityRealmNotReported  = "RealmNotReported"
	ReasonIdentityRealmDisabled     = "RealmDisabled"
	ReasonIdentityRealmFailed       = "RealmFailed"
	ReasonIdentityRealmMalformed    = "RealmMalformed"
)

// resolveOrgIdentity returns the identity values every Application of org
// gets under openova.identity, and the condition that says so. Each value has
// one source:
//   - the issuer host: auth.<SOVEREIGN_FQDN>, Keycloak's frontend host, the
//     same in every region, so every region's file carries the same values;
//   - the Sovereign's own Organizations (spec.kind internal): the Sovereign
//     realm and its broker hint, constants of this file (#7067), and the
//     Organization's group in that shared realm, spec.slug, which the
//     organization-controller creates there and keeps its members of;
//   - every other Organization: the realm its organization-controller reports
//     in status.perOrgRealm, used only with state Ready and a realm name equal
//     to the Organization's own name; no broker hint.
//
// Anything else passes no value and the condition says why: never a default,
// never the Sovereign realm for another Organization's Application, never a
// realm named for another Organization. No value is a secret.
func (r *Reconciler) resolveOrgIdentity(org *unstructured.Unstructured) (*topo.Identity, condValue) {
	name := org.GetName()
	none := func(reason, format string, args ...interface{}) (*topo.Identity, condValue) {
		return nil, condValue{Status: "False", Reason: reason, Message: "no identity values are passed: " + fmt.Sprintf(format, args...)}
	}
	if r.Cfg.SovereignFQDN == "" {
		return none(ReasonIdentityNoSovereignFQDN, "the application-controller runs without SOVEREIGN_FQDN, so it cannot name the issuer of any realm")
	}
	issuer := func(realm string) string { return "https://auth." + r.Cfg.SovereignFQDN + "/realms/" + realm }
	kind, _, _ := unstructured.NestedString(org.Object, "spec", "kind")
	if strings.EqualFold(strings.TrimSpace(kind), "internal") {
		slug, _, _ := unstructured.NestedString(org.Object, "spec", "slug")
		return &topo.Identity{Realm: SovereignRealm, IssuerURL: issuer(SovereignRealm), IDPHint: SovereignRealmIDPHint, MemberGroup: slug},
			condValue{Status: "True", Reason: ReasonIdentitySovereignRealm, Message: fmt.Sprintf(
				"the Organization %s is the Sovereign's own (spec.kind internal): openova.identity names the Sovereign realm %s, issuer %s",
				name, SovereignRealm, issuer(SovereignRealm))}
	}
	state, realm, ok := orgRealmStatus(org)
	switch {
	case !ok:
		return none(ReasonIdentityRealmMalformed, "the Organization %s reports a status.perOrgRealm that is not an object of strings", name)
	case state == "":
		return none(ReasonIdentityRealmNotReported, "the Organization %s reports no realm yet (status.perOrgRealm.state is empty); the Application follows when it does", name)
	case state == "Disabled":
		return none(ReasonIdentityRealmDisabled, "the Organization %s has no realm of its own, because per-Organization realms are off in the organization-controller (status.perOrgRealm.state Disabled)", name)
	case state == "Failed":
		return none(ReasonIdentityRealmFailed, "the realm of the Organization %s failed (status.perOrgRealm.state Failed; its condition PerOrgRealmProvisioned says why)", name)
	case state != "Ready":
		return none(ReasonIdentityRealmMalformed, "the Organization %s reports a status.perOrgRealm.state that is none of Ready, Failed and Disabled", name)
	case realm != name:
		return none(ReasonIdentityRealmMalformed, "the Organization %s reports state Ready with a realm name that is not its own (status.perOrgRealm.realmName must be %s)", name, name)
	}
	return &topo.Identity{Realm: realm, IssuerURL: issuer(realm)},
		condValue{Status: "True", Reason: ReasonIdentityOrganizationRealm, Message: fmt.Sprintf(
			"openova.identity names the realm %s of the Organization %s, issuer %s", realm, name, issuer(realm))}
}

// orgRealmStatus reads the realm an Organization reports, written by the
// organization-controller (per_org_realm.go): status.perOrgRealm.state and
// .realmName. ok is false when either is there and is not a string, or when
// perOrgRealm is not an object. The Organization watch reads the same two
// fields (organizationChanged), so a change of either starts a pass.
func orgRealmStatus(org *unstructured.Unstructured) (state, realm string, ok bool) {
	raw, found, err := unstructured.NestedFieldNoCopy(org.Object, "status", "perOrgRealm")
	if err != nil {
		return "", "", false
	}
	if !found {
		return "", "", true
	}
	m, isMap := raw.(map[string]interface{})
	if !isMap {
		return "", "", false
	}
	state, _, errState := unstructured.NestedString(m, "state")
	realm, _, errRealm := unstructured.NestedString(m, "realmName")
	return state, realm, errState == nil && errRealm == nil
}

// withoutContractValues returns values without openova.identity and
// openova.endpoints: the controller is the one writer of both
// (resolveOrgIdentity, resolveAppEndpoints) and leaves them out when it knows
// none, so a value a Blueprint or an Application's parameters carry never
// reaches a chart. The input is never changed.
func withoutContractValues(values map[string]interface{}) map[string]interface{} {
	ns, ok := values[topo.TopologyValuesKey].(map[string]interface{})
	if !ok {
		return values
	}
	_, identity := ns["identity"]
	_, published := ns["endpoints"]
	if !identity && !published {
		return values
	}
	out := make(map[string]interface{}, len(values))
	for k, v := range values {
		out[k] = v
	}
	clean := make(map[string]interface{}, len(ns))
	for k, v := range ns {
		if k != "identity" && k != "endpoints" {
			clean[k] = v
		}
	}
	out[topo.TopologyValuesKey] = clean
	return out
}

// SovereignRealm is the Keycloak realm of the Sovereign itself.
const SovereignRealm = "sovereign"

// SovereignRealmIDPHint is that realm's broker for the console's PIN session
// (the alias bp-guacamole and bp-powerdns-admin already hint with).
const SovereignRealmIDPHint = "catalyst-pin"

// resolveAppEndpoints resolves the Blueprint's public endpoints for app with
// core/controllers/pkg/endpoints — the SAME resolver catalyst-api reports
// from — so the chart routes exactly the host the console shows (ADR-0015
// D2/D7). Every render path (fan-out and per-region) uses it.
func (r *Reconciler) resolveAppEndpoints(app, bp, org *unstructured.Unstructured, orgRef string) []endpoints.Endpoint {
	orgSlug := orgRef
	if org != nil {
		if s, _, _ := unstructured.NestedString(org.Object, "spec", "slug"); s != "" {
			orgSlug = s
		}
	}
	eps, errs := endpoints.FromBlueprint(bp, endpoints.Vars{
		SovereignFQDN: r.Cfg.SovereignFQDN,
		OrgSlug:       orgSlug,
		AppName:       app.GetName(),
		OrgDomain:     endpoints.OrgDomain(org, orgSlug, r.Cfg.SovereignFQDN),
	})
	for _, e := range errs {
		r.Log.Warn("Application endpoint hostname unresolved; not rendered", "app", app.GetNamespace()+"/"+app.GetName(), "error", e.Error())
	}
	return eps
}
