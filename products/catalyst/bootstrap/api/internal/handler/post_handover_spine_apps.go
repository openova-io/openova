// post_handover_spine_apps.go: the Applications of the bootstrap spine (#4212
// Seam 3, folds #3829; #3969 placement.targets[] rides on it).
//
// The object model and the DR backbone are keyed off the Application CR: the
// application-controller resolves the Blueprint topology and mints one
// `Continuum.dr.openova.io` CR per DR-capable Application (core/controllers/
// application/internal/controller/continuum.go reconcileContinuumCR). The spine
// (openbao / keycloak / harbor / gitea) installs as bare Flux HelmReleases, so
// it needs an Application of its own to enter that fan-out.
//
// This file renders those entries (PlatformApplications); it writes nothing.
// The Sovereign's own API commits each to its fleet repository once its
// HelmRelease is present, and Flux applies the file (CTL-650, ADR-0021 C1:
// cmd/api platform_applications_wire.go, intent.CommitPlatformApplications).
//
// ADOPT, never roll (Invariant #3). The CR carries a
// `catalyst.openova.io/adopts-helmrelease` label naming the EXISTING spine
// HR. The application-controller's upsertHostResource contract is byte-equal
// short-circuiting, so stamping the CR over an already-converged spine HR
// ADOPTS it (label/own) — it NEVER re-renders or rolls a healthy spine pod.
// The CR is purely additive: it makes the spine VISIBLE to the object model
// + mints its Continuum contract; it does not change the spine's install.
//
// Observe / autoFailover:false locked (Invariant #4). The produced
// Continuum CR defaults to k8s-lease witness + autoFailover:false (set by
// the continuum-controller / continuum.go DefaultContinuumLeaseKind) —
// lighting Healthy + lease-holder status WITHOUT arming unattended
// switchover.
package handler

import (
	"fmt"
	"os"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// spineComponent describes one DR-capable bootstrap-spine component the
// producer enrolls. `Chart` is the bare upstream chart identity; `HRName`
// is the Flux HelmRelease name (always `bp-<chart>` in flux-system — the
// canonical bootstrap-kit convention, same as jobs_retry's reconcile
// target). `BlueprintName` / `BlueprintVersion` pin the catalog Blueprint
// the application-controller fetches to resolve the topology variant that
// drives the Continuum contract.
//
// These four are the spine set the EPIC #4212 acceptance walk asserts:
// "every DR-capable spine app (openbao/keycloak/harbor/gitea) carries a CR;
// zero DR-capable HR on the no-CR fallback". The list is keyed off the
// Blueprints that declare a `spec.topology` block with a switchover
// mechanism (platform/{openbao,keycloak,harbor,gitea}/blueprint.yaml) — the
// SAME gate buildContinuumPlan applies controller-side, so a spine app whose
// Blueprint is not DR-capable produces no Continuum CR even once enrolled.
type spineComponent struct {
	Chart            string
	HRName           string
	BlueprintName    string
	BlueprintVersion string

	// MultiRegionMode is the canonical placement mode this spine
	// component resolves to on a MULTI-region Sovereign — it mirrors the
	// Blueprint's `spec.topology.defaults.multi-region`
	// (platform/<chart>/blueprint.yaml). The producer stamps this verbatim
	// onto the Application CR's spec.placement when the deployment carries
	// ≥2 regions (singleton otherwise). This is load-bearing: the
	// application-controller's per-app Continuum producer
	// (continuum.go buildContinuumPlan) mints a Continuum CR ONLY when the
	// resolved placement plan carries a standby region — i.e. an
	// active-passive / active-hot-standby plan. Omitting placement made the
	// controller derive `singleton` (the spine Blueprints declare no
	// placementSchema.defaultOnMultiRegion), so the plan had no standby and
	// NO Continuum CR was ever minted — the producer-write reached no
	// consumer. Stamping the explicit multi-region mode here closes that
	// half of Seam 3 so the write actually flows to the Continuum reader.
	MultiRegionMode string

	// Config is the minimal spec.config the producer must stamp so the
	// Application passes the Blueprint configSchema validation in the
	// application-controller (#4402). Most spine Blueprints declare no
	// required config; bp-keycloak's live catalog-seed configSchema has
	// `required: [realmName]`, so a spine-keycloak CR with no config Fails
	// validation (`missing properties: 'realmName'`) BEFORE it can reach the
	// Continuum producer. The spine adopts the already-installed bootstrap
	// HR (catalyst.openova.io/adopts-helmrelease) and never re-renders it, so
	// this value only has to satisfy schema validation — the realm value is
	// the platform SSO realm the bootstrap Keycloak already serves.
	Config map[string]interface{}
}

// drCapableSpine — the canonical DR-capable bootstrap-spine roster.
//
// BlueprintName is the name the application-controller resolves the live
// Blueprint CR by (fetchBlueprint is a by-NAME Get). On a Sovereign the
// resolvable Blueprint CRs come from the catalog-seed
// (products/catalyst/chart/templates/catalog-seed/blueprints.yaml), which
// names all four with the `bp-` prefix (bp-openbao / bp-keycloak / bp-harbor
// / bp-gitea) — so the roster uses those names. (Note: platform/harbor/
// blueprint.yaml's own metadata.name is the bare `harbor`, but that file is
// only mirrored to Gitea post-cutover; the LIVE catalog CR is bp-harbor.)
// The HelmRelease the CR adopts is `bp-<chart>` for all four (the
// bootstrap-kit convention).
//
// BlueprintVersion is the catalog-seed `spec.version` (the version present in
// the live catalog at bootstrap). fetchBlueprint is by-name not version-
// pinned, so the pin only needs to be a valid exact semver the Application CR
// can carry; tracking the seeded value keeps `kubectl get applications`
// honest about the version actually in the catalog. An exact-semver miss
// surfaces as Pending (ReasonBlueprintMissing), never a hard failure — the
// next enrollment pass picks up the rolled-forward pin (idempotent).
//
// MultiRegionMode mirrors each Blueprint's `spec.topology.defaults.multi-region`:
// openbao's raft stream is async → active-passive; keycloak/harbor/gitea ride
// a synchronous cnpg-pair → active-hot-standby. These are the SAME modes
// ResolveTopology picks from `defaults.multi-region`, so stamping them
// explicitly keeps the placement plan (placement.Resolve) and the topology
// variant (ResolveTopology) in agreement — both then describe a primary +
// standby pair, which buildContinuumPlan needs to mint the Continuum CR.
var drCapableSpine = []spineComponent{
	{Chart: "openbao", HRName: "bp-openbao", BlueprintName: "bp-openbao", BlueprintVersion: "1.2.25", MultiRegionMode: "active-passive"},
	{Chart: "keycloak", HRName: "bp-keycloak", BlueprintName: "bp-keycloak", BlueprintVersion: "1.0.0", MultiRegionMode: "active-hot-standby", Config: map[string]interface{}{"realmName": "sovereign"}},
	{Chart: "harbor", HRName: "bp-harbor", BlueprintName: "bp-harbor", BlueprintVersion: "1.2.26", MultiRegionMode: "active-hot-standby"},
	{Chart: "gitea", HRName: "bp-gitea", BlueprintName: "bp-gitea", BlueprintVersion: "1.2.24", MultiRegionMode: "active-hot-standby"},
}

// spineApplicationNamespace — where the spine Application CRs land. The
// control-plane env namespace (`catalyst`) is the Sovereign-self namespace
// the catalyst-api + its CRDs live in; placing the spine Application CRs
// here keeps them out of any per-Org namespace and groups them with the
// rest of the platform object model. The application-controller is
// cluster-scoped (watches Applications in every namespace), so the
// namespace choice does not gate reconcile.
const spineApplicationNamespace = "catalyst"

// ApplicationGVR is declared in applications.go; reused here.

// renderSpineApplicationCR composes the idempotent Application CR for one
// spine component. Pure function — no client calls. The shape mirrors the
// REST install path (newApplicationUnstructured) + parseSpec's required set
// (environmentRef, blueprintRef.{name,version}, regions[], placement).
//
// spec.placement is stamped EXPLICITLY (singleton on a single-region
// Sovereign, the Blueprint's topology.defaults.multi-region —
// active-passive / active-hot-standby — on a multi-region one). It is NOT
// omitted: the spine Blueprints declare no `placementSchema.defaultOnMultiRegion`,
// so an omitted placement makes the application-controller's EffectiveDefault
// derive `singleton` regardless of region count — and a singleton plan has
// no standby region, so buildContinuumPlan returns (zero,false) and NO
// Continuum CR is ever minted. Worse, a singleton placement with >1 region
// fails placement.Resolve outright (Application → Failed). Stamping the
// explicit multi-region mode makes placement.Resolve emit a primary+standby
// plan that agrees with the topology variant ResolveTopology picks from the
// same `defaults.multi-region` — the two halves the Continuum producer reads
// — so the producer-write actually reaches the Continuum reader (Seam 3).
//
// spec.organizationRef pins the control-plane Organization the spine
// Environment references, so the application-controller's
// fetchOrganization existence check passes (it would otherwise leave the
// Application at Pending/ReasonOrganizationMissing).
//
// The CR name is `platform-<chart>` (platformApplicationName), distinct from the
// Applications of an Organization. The
// `catalyst.openova.io/adopts-helmrelease` label names the EXISTING spine
// HR the CR adopts (Invariant #3 — adopt, never roll).
func renderSpineApplicationCR(sc spineComponent, envRef, orgRef string, regions []string, ownerLabels map[string]string, envUID string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetAPIVersion(ApplicationGVR().Group + "/" + ApplicationGVR().Version)
	obj.SetKind("Application")
	obj.SetName(platformApplicationName(sc.Chart))
	obj.SetNamespace(spineApplicationNamespace)

	// #5476 — own the spine Application by its control-plane Environment so
	// deletion cascade + GC are Kubernetes-native rather than resting entirely
	// on label hygiene (which is how orphans survive a wipe). The Environment
	// is cluster-scoped, so a namespaced Application may reference it as an
	// owner. Only wire the ref when the Environment's UID is known — an empty
	// UID would be a dangling owner reference, worse than none.
	if envUID != "" {
		obj.SetOwnerReferences([]metav1.OwnerReference{{
			APIVersion: EnvironmentGVR().Group + "/" + EnvironmentGVR().Version,
			Kind:       "Environment",
			Name:       envRef,
			UID:        types.UID(envUID),
		}})
	}

	lbls := map[string]string{}
	for k, v := range ownerLabels {
		lbls[k] = v
	}
	lbls["catalyst.openova.io/managed-by"] = "catalyst-api"
	lbls["catalyst.openova.io/organization"] = orgRef
	lbls["catalyst.openova.io/blueprint"] = sc.BlueprintName
	lbls["catalyst.openova.io/blueprint-version"] = sc.BlueprintVersion
	// Spine marker + adopt back-pointer: the object model can tell a spine
	// CR apart from an Org install, and the adopt label names the existing
	// HelmRelease this CR ENROLLS (never re-renders).
	lbls["catalyst.openova.io/spine"] = "true"
	lbls[spineAdoptsHelmReleaseLabel] = sc.HRName
	obj.SetLabels(lbls)

	rgs := make([]interface{}, 0, len(regions))
	for _, r := range regions {
		rgs = append(rgs, r)
	}

	spec := map[string]interface{}{
		"environmentRef":  envRef,
		"organizationRef": orgRef,
		// #3969 — ONE stored shape: the placement object `{mode}`, never the
		// bare posture string.
		"placement": map[string]interface{}{"mode": spinePlacementMode(sc, len(regions))},
		"blueprintRef": map[string]interface{}{
			"name":    sc.BlueprintName,
			"version": sc.BlueprintVersion,
		},
		"regions": rgs,
		// #4416 — ADOPT, never roll (Invariant #3). The spine HelmRelease is
		// ALREADY installed + healthy by the bootstrap-kit (flux-system/bp-<chart>);
		// stamping spec.bootstrap=true + spec.helmRelease routes the
		// application-controller down its bootstrap-owned ADOPTION path
		// (reconcileBootstrapOwned), which observes that existing HR's Ready
		// condition for status and NEVER renders a fan-out HelmRelease.
		//
		// THE BUG THIS FIXES. The prior shape stamped only the
		// `catalyst.openova.io/adopts-helmrelease` LABEL and left
		// spec.bootstrap=false — but the controller's adoption guard
		// (isBootstrapOwned) keys ONLY off spec.bootstrap, never the label. So
		// the controller ran the full fan-out render and stamped DUPLICATE
		// HelmReleases (spine-<chart>, spine-<chart>-mgmt-a/-b) carrying the
		// producer's STALE catalog-seed chart pin (e.g. bp-harbor@1.2.26 vs the
		// live healthy bootstrap bp-harbor@1.2.40). Those duplicate installs
		// failed `context deadline exceeded`, wedging the spine app at
		// Degraded/Provisioning and violating Invariant #3. The adoption path
		// makes the spine app a pure status-mirror of the healthy bootstrap HR.
		"bootstrap": true,
		"helmRelease": map[string]interface{}{
			"name":      sc.HRName,
			"namespace": spineHRNamespace,
		},
	}
	// #4402/#4416 — stamp the minimal spec.parameters the Blueprint configSchema
	// requires (e.g. bp-keycloak's required `realmName`) so the Application
	// passes validation and reaches the Continuum producer. The controller
	// validates spec.PARAMETERS (parseSpec reads `spec.parameters`; the CRD
	// declares `spec.parameters`; the REST install path writes `spec.parameters`)
	// — the prior `spec.config` key was never read, so spine-keycloak Failed
	// validation `missing properties: 'realmName'` despite carrying the value
	// under the wrong key. Components with no required config carry a nil Config
	// and stamp nothing.
	if len(sc.Config) > 0 {
		params := make(map[string]interface{}, len(sc.Config))
		for k, v := range sc.Config {
			params[k] = v
		}
		spec["parameters"] = params
	}
	obj.Object["spec"] = spec
	return obj
}

// spineHRNamespace — the namespace the bootstrap-spine HelmRelease CRs live in.
// The bootstrap-kit installs every spine HR (bp-gitea/-harbor/-keycloak/-openbao)
// as a Flux HelmRelease object in `flux-system` (the canonical bootstrap-kit
// convention — the HR OBJECT is in flux-system even though it targets a
// per-component release namespace). The adoption path (reconcileBootstrapOwned)
// GETs the HelmRelease at spec.helmRelease.{name,namespace}; this is that
// namespace.
const spineHRNamespace = "flux-system"

// spinePlacementMode picks the explicit placement mode to stamp on a spine
// Application CR. On a single-region Sovereign the spine is a singleton; on
// a multi-region Sovereign it rides the Blueprint's declared
// topology.defaults.multi-region (active-passive for the async raft spine,
// active-hot-standby for the synchronous cnpg-pair spine). The number of
// regions is authoritative — a spine component whose roster row carries no
// MultiRegionMode (defensive) falls back to singleton so the producer never
// stamps an unrenderable mode.
func spinePlacementMode(sc spineComponent, regionCount int) string {
	if regionCount > 1 && sc.MultiRegionMode != "" {
		return sc.MultiRegionMode
	}
	return "singleton"
}

// platformApplicationPrefix — the CR-name prefix for the Sovereign's own
// control-plane Applications.
//
// #6849: this was `spine-`, which collides with **Spine**, the portfolio name
// of the network product. The collision is not confined to source: these are
// Application CR NAMES, so `kubectl get applications` on any live Sovereign
// printed the product's name against unrelated platform components. That is
// the banned-term-from-a-runtime-object-name class — a source-only grep of the
// console trees cannot see it.
//
// `platform-` is accurate (these components live under platform/ and are the
// Sovereign's own control plane) and collides with no portfolio name.
const platformApplicationPrefix = "platform-"

// platformApplicationName composes the platform Application CR name
// (`platform-<chart>`). Helper so tests reference the same convention.
func platformApplicationName(chart string) string {
	return platformApplicationPrefix + chart
}

// spineEnvironmentRef returns the RFC-1123-label control-plane Environment
// ref for the spine Application CRs. The application-controller's parseSpec
// requires a non-empty environmentRef; the spine is the Sovereign-self
// control plane, so we use a stable `<sovereign>-cp`-shaped label derived
// from the deployment, slugged the same way the REST install path slugs its
// env ref (sanitizeEnvironmentRef) so the apiserver's pattern-validated
// spec.environmentRef accepts it.
func spineEnvironmentRef(dep *Deployment) string {
	dep.mu.Lock()
	fqdn := strings.TrimSpace(dep.Request.SovereignFQDN)
	dep.mu.Unlock()
	base := fqdn
	if base == "" {
		base = dep.ID
	}
	return sanitizeEnvironmentRef(base + "-cp")
}

// spineRegions returns the deployment's declared cloud regions, in order,
// for the spine Application CR spec.regions[]. Falls back to the single
// Request.Region when Regions[] is empty. Mirrors the region derivation in
// the adoption applier + clusterRegionMap.
func spineRegions(dep *Deployment) []string {
	dep.mu.Lock()
	regs := append([]provisioner.RegionSpec(nil), dep.Request.Regions...)
	single := strings.TrimSpace(dep.Request.Region)
	dep.mu.Unlock()

	out := make([]string, 0, len(regs))
	for _, rs := range regs {
		if r := strings.TrimSpace(rs.CloudRegion); r != "" {
			out = append(out, r)
		}
	}
	if len(out) == 0 && single != "" {
		out = append(out, single)
	}
	return out
}

// spineOwnerLabels mirrors the org/env identity onto the spine Application
// CRs so they participate in the same observability rollup the Org apps use.
// The spine is Sovereign-self-owned (no per-Org tenant), so the org label is
// the Sovereign FQDN.
func spineOwnerLabels(dep *Deployment) map[string]string {
	dep.mu.Lock()
	fqdn := strings.TrimSpace(dep.Request.SovereignFQDN)
	dep.mu.Unlock()
	out := map[string]string{}
	if fqdn != "" {
		out["catalyst.openova.io/organization"] = fqdn
	}
	out["catalyst.openova.io/environment"] = spineEnvironmentRef(dep)
	return out
}

// spineOrganizationSlug returns the control-plane Organization slug the
// spine Environment + Application CRs reference. It is the slugged Sovereign
// FQDN (e.g. "t99-omani-works" for "t99.omani.works") — an RFC-1123 label
// the Organization CRD's slug pattern accepts, derived the same way the REST
// install path slugs its namespace. This is the Sovereign-self "platform"
// Organization, distinct from any customer tenant Org.
func spineOrganizationSlug(dep *Deployment) string {
	dep.mu.Lock()
	fqdn := strings.TrimSpace(dep.Request.SovereignFQDN)
	dep.mu.Unlock()
	base := fqdn
	if base == "" {
		base = dep.ID
	}
	return orgNamespace(base)
}

// ControlPlaneIntent is the control-plane Organization and Environment of the
// Sovereign this API runs on, which its own API commits to its fleet
// repository at start-up (intent.CommitControlPlane, CTL-182, ADR-0039 E4):
// the objects that the parent applied in this cluster until then, with the
// names and spec fields the spine render computes (spineOrganization,
// spineEnvironment), without owner references. They are computed from the
// record of this Sovereign that its environment gives (SOVEREIGN_FQDN, the
// regions of SOVEREIGN_REGIONS_JSON or SOVEREIGN_PRIMARY_REGION, OPERATOR_EMAIL
// and ORG_NAME; chrootRegionsFromEnv) and CLOUD_PROVIDER. Without
// SOVEREIGN_FQDN or any region it is an error and no object. A region with no
// provider (its own, else CLOUD_PROVIDER) gives org, a nil env and an error.
func ControlPlaneIntent() (org, env *unstructured.Unstructured, err error) {
	dep, regions, err := selfDeployment()
	if err != nil {
		return nil, nil, err
	}
	orgRef := spineOrganizationSlug(dep)
	org = spineOrganization(dep, orgRef)
	env, err = spineEnvironment(dep, spineEnvironmentRef(dep), orgRef, regions, os.Getenv("CLOUD_PROVIDER"))
	if err != nil {
		return org, nil, fmt.Errorf("control plane: the Environment of %s is not computed: %w", dep.Request.SovereignFQDN, err)
	}
	return org, env, nil
}

// PlatformApplications renders the Application of each member of drCapableSpine
// whose HelmRelease is in present (names in flux-system), for the Sovereign this
// API runs on and from the same record as ControlPlaneIntent. An entry carries
// no owner reference: the UID of its Environment is not known in Git, its labels
// tie it to it. An absent HelmRelease gives no entry, so none is invented.
func PlatformApplications(present map[string]bool) ([]*unstructured.Unstructured, error) {
	dep, regions, err := selfDeployment()
	if err != nil {
		return nil, err
	}
	var out []*unstructured.Unstructured
	for _, sc := range drCapableSpine {
		if present[sc.HRName] {
			out = append(out, renderSpineApplicationCR(sc, spineEnvironmentRef(dep), spineOrganizationSlug(dep), regions, spineOwnerLabels(dep), ""))
		}
	}
	return out, nil
}

// selfDeployment is the record of this Sovereign that its environment gives,
// with its regions.
func selfDeployment() (*Deployment, []string, error) {
	fqdn := strings.TrimSpace(os.Getenv("SOVEREIGN_FQDN"))
	if fqdn == "" {
		return nil, nil, fmt.Errorf("control plane: SOVEREIGN_FQDN is empty")
	}
	dep := &Deployment{Request: provisioner.Request{
		SovereignFQDN: fqdn,
		Regions:       chrootRegionsFromEnv(),
		OrgEmail:      strings.TrimSpace(os.Getenv("OPERATOR_EMAIL")),
		OrgName:       strings.TrimSpace(os.Getenv("ORG_NAME")),
	}}
	regions := spineRegions(dep)
	if len(regions) == 0 {
		return nil, nil, fmt.Errorf("control plane: no region of %s in SOVEREIGN_REGIONS_JSON or SOVEREIGN_PRIMARY_REGION", fqdn)
	}
	return dep, regions, nil
}

// spineOrganization is the Sovereign-self (platform-scope) Organization the
// spine Environment references. It is existence-only from the
// application-controller's perspective (fetchOrganization is a presence
// check), so it carries the minimal valid spec the Organization CRD requires
// (slug, displayName, kind, tier, billingMode, sovereignRef + one owner). The
// `openova.io/scope: platform` label marks it as the control-plane self-org,
// distinct from a customer tenant Org. Pure function.
func spineOrganization(dep *Deployment, orgRef string) *unstructured.Unstructured {
	dep.mu.Lock()
	fqdn := strings.TrimSpace(dep.Request.SovereignFQDN)
	email := strings.TrimSpace(dep.Request.OrgEmail)
	name := strings.TrimSpace(dep.Request.OrgName)
	dep.mu.Unlock()
	if fqdn == "" {
		fqdn = orgRef
	}
	display := name
	if display == "" {
		display = fqdn + " (platform spine)"
	}
	owners := []interface{}{}
	if email != "" {
		owners = append(owners, map[string]interface{}{"email": email, "role": "owner"})
	}
	// CRD-valid enums (#4402): the Organization CRD admits tier∈{org,corporate},
	// billingMode∈{real,chargeback,showback}, kind∈{customer,internal}. An earlier
	// draft stamped tier:"platform"/billingMode:"free" — both rejected by the live
	// CRD, so the control-plane Organization never landed → the spine Environment
	// could not resolve → spine apps wedged and minted no Continuum. The spine is
	// the Sovereign-self internal control plane, billed to no one: tier:"org",
	// billingMode:"showback" (cost-attribution-only, never invoiced), kind:"internal".
	// The `openova.io/scope: platform` label below is what marks it the control-plane
	// self-org, distinct from a customer tenant Org.
	spec := map[string]interface{}{
		"slug":         orgRef,
		"displayName":  display,
		"kind":         "internal",
		"tier":         "org",
		"billingMode":  "showback",
		"sovereignRef": fqdn,
	}
	if len(owners) > 0 {
		spec["owners"] = owners
	}
	obj := &unstructured.Unstructured{}
	obj.SetAPIVersion("orgs.openova.io/v1")
	obj.SetKind("Organization")
	obj.SetName(orgRef)
	obj.SetLabels(map[string]string{
		"catalyst.openova.io/managed-by": "catalyst-api",
		"openova.io/scope":               "platform",
		"openova.io/sovereign":           fqdn,
	})
	obj.Object["spec"] = spec
	return obj
}

// spineEnvironment is the Sovereign-self control-plane Environment
// (`<sovereign>-cp`) the spine Application CRs reference. The
// application-controller reads ONLY spec.organizationRef, spec.envType,
// spec.placement, and len(spec.regions) off the Environment (parseEnvSpec) —
// the per-region provider/region/buildingBlock VALUES are only used by the
// environment-controller to derive Gitea host-cluster paths, and the spine
// install pivots through the Blueprint topology, not those strings. So the
// load-bearing field for Seam 3 is len(spec.regions): it MUST equal the
// deployment's real region count so ResolveTopology resolves multi-region
// (defaults.multi-region) on a ≥2-region Sovereign. It carries one CRD-valid
// region triple per real region (spineEnvRegionObject; provider is the
// Sovereign's provider pack) and no owner reference: it lives as long as its
// file (ADR-0039 E5). A region with no provider is an error. Pure function.
func spineEnvironment(dep *Deployment, envRef, orgRef string, regions []string, provider string) (*unstructured.Unstructured, error) {
	specs := spineRegionSpecs(dep)
	// Defensive: if the deployment carried region strings but no RegionSpec
	// rows (single Request.Region path), synthesise rows from the count so
	// len(spec.regions) still drives the topology resolution.
	for len(specs) < len(regions) {
		specs = append(specs, provisioner.RegionSpec{})
	}
	regionObjs := make([]interface{}, 0, len(specs))
	for _, sc := range specs {
		r, err := spineEnvRegionObject(sc, provider)
		if err != nil {
			return nil, err
		}
		regionObjs = append(regionObjs, r)
	}
	// #5476 — make the region codes pairwise distinct. spineEnvRegionCode
	// collapses ab-east-1-a and ab-east-1-b to the SAME 3-letter base
	// ("abea"), so a 2-region Sovereign wrote two IDENTICAL region triples and
	// the -cp Environment could not tell its regions apart (issue Part 2). De-
	// dupe in place, staying CRD-pattern-valid (`^[a-z]{3}[a-z0-9]?$`).
	dedupeSpineEnvRegionCodes(regionObjs)
	placement := "single-region"
	if len(regionObjs) > 1 {
		placement = "multi-region"
	}
	spec := map[string]interface{}{
		"organizationRef": orgRef,
		"envType":         "prod",
		"placement":       placement,
		"regions":         regionObjs,
	}
	dep.mu.Lock()
	fqdn := strings.TrimSpace(dep.Request.SovereignFQDN)
	dep.mu.Unlock()
	obj := &unstructured.Unstructured{}
	obj.SetAPIVersion(EnvironmentGVR().Group + "/" + EnvironmentGVR().Version)
	obj.SetKind("Environment")
	obj.SetName(envRef)
	obj.SetLabels(map[string]string{
		"catalyst.openova.io/managed-by": "catalyst-api",
		"openova.io/scope":               "platform",
		"openova.io/organization":        orgRef,
		"openova.io/sovereign":           fqdn,
	})
	obj.Object["spec"] = spec
	return obj, nil
}

// spineRegionSpecs returns the deployment's RegionSpec rows (provider +
// cloud-region), falling back to a single synthesised row from the umbrella
// Request.Region when Regions[] is empty. Mirrors spineRegions but keeps the
// provider so the Environment region triple carries a real provider enum.
func spineRegionSpecs(dep *Deployment) []provisioner.RegionSpec {
	dep.mu.Lock()
	regs := append([]provisioner.RegionSpec(nil), dep.Request.Regions...)
	single := strings.TrimSpace(dep.Request.Region)
	dep.mu.Unlock()
	out := make([]provisioner.RegionSpec, 0, len(regs))
	for _, rs := range regs {
		if strings.TrimSpace(rs.CloudRegion) != "" {
			out = append(out, rs)
		}
	}
	if len(out) == 0 && single != "" {
		out = append(out, provisioner.RegionSpec{CloudRegion: single})
	}
	return out
}

// spineEnvRegionObject maps a RegionSpec onto a CRD-valid Environment
// region triple. The Environment CRD constrains region to `^[a-z]{3}[a-z0-9]?$`
// (3-4 chars), provider to a provider pack name and buildingBlock to a fixed
// enum; a cloud-region like "ab-east-1-a" does not satisfy the region
// pattern, so we derive a short canonical code. The provider is the region's
// own, else provider (intent.EnvironmentProvider), and is never guessed.
func spineEnvRegionObject(sc provisioner.RegionSpec, provider string) (map[string]interface{}, error) {
	p, err := intent.EnvironmentProvider(sc.Provider, provider)
	if err != nil {
		return nil, fmt.Errorf("region %q: %w", sc.CloudRegion, err)
	}
	return map[string]interface{}{
		"provider":      p,
		"region":        spineEnvRegionCode(sc.CloudRegion),
		"buildingBlock": "rtz",
	}, nil
}

// spineEnvRegionCode derives a CRD-pattern-valid (`^[a-z]{3}[a-z0-9]?$`)
// region code from a cloud-region string. It takes the first run of
// lowercase letters/digits, keeps at most the first 3 letters + an optional
// trailing alphanumeric, and falls back to "reg" when the input yields no
// pattern-valid prefix. The exact code is cosmetic for the spine path
// (only len(spec.regions) is read by the application-controller), so a
// stable schema-valid value is all that's required.
func spineEnvRegionCode(cloudRegion string) string {
	s := strings.ToLower(strings.TrimSpace(cloudRegion))
	letters := make([]rune, 0, 3)
	var tail rune
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z':
			if len(letters) < 3 {
				letters = append(letters, r)
			} else if tail == 0 {
				tail = r
			}
		case r >= '0' && r <= '9':
			if len(letters) == 3 && tail == 0 {
				tail = r
			}
		}
		if len(letters) == 3 && tail != 0 {
			break
		}
	}
	if len(letters) < 3 {
		return "reg"
	}
	code := string(letters)
	if tail != 0 {
		code += string(tail)
	}
	return code
}

// dedupeSpineEnvRegionCodes makes the -cp Environment's region codes pairwise
// distinct in place (#5476, issue Part 2). spineEnvRegionCode derives a code
// from the first three letters + the first trailing alnum, so it collapses
// ab-east-1-a and ab-east-1-b to the SAME "abea" — the -a/-b discriminator
// is never reached — and a 2-region Sovereign ends up with two identical region
// triples that the Environment cannot tell apart. On a collision we keep the
// 3-letter stem and swap the 4th character for the first unused value from
// [a-z0-9], which stays CRD-pattern-valid (`^[a-z]{3}[a-z0-9]?$`). The region
// VALUES are cosmetic for the spine path (the application-controller reads only
// len(spec.regions)); distinctness is what the object model needs.
func dedupeSpineEnvRegionCodes(regionObjs []interface{}) {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	seen := map[string]bool{}
	for _, ro := range regionObjs {
		m, ok := ro.(map[string]interface{})
		if !ok {
			continue
		}
		code, _ := m["region"].(string)
		if code != "" && !seen[code] {
			seen[code] = true
			continue
		}
		stem := code
		if len(stem) > 3 {
			stem = stem[:3]
		}
		if stem == "" {
			stem = "reg"
		}
		for _, c := range alphabet {
			cand := stem + string(c)
			if !seen[cand] {
				code = cand
				break
			}
		}
		seen[code] = true
		m["region"] = code
	}
}
