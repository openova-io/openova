// Package gitops renders the per-Organization manifests that Flux on
// the host cluster reconciles into a vCluster + supporting resources.
//
// Per ADR-0001 §2.1 (GitOps is the only deployment path) and EPICS-1-6
// §3.7 the controller writes a HelmRelease + Namespace + ingress
// manifest into the per-Org Gitea repo. Flux on the host cluster's
// `clusters/<host>/tenants/<org>/` Kustomization picks them up.
//
// Per docs/NAMING-CONVENTION.md §1.5 Org identity lives in the
// vCluster name (= the Organization slug); the namespace on the host
// cluster is also the slug per §4.6. Resource names below the namespace
// don't repeat the slug.
//
// Per EPICS-1-6 §1.1 every Catalyst-managed resource carries the
// canonical label set; rendered manifests include them.

package gitops

import (
	"bytes"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"text/template"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation"

	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	"github.com/openova-io/openova/core/controllers/pkg/offer"
	"github.com/openova-io/openova/core/controllers/pkg/platformscope"
	"github.com/openova-io/openova/core/controllers/pkg/storetls"
)

// Inputs is the subset of Organization spec the renderer needs. The
// reconciler builds this from the CR + controller-level config (chart
// version, vcluster repo URL).
type Inputs struct {
	// Slug is the Organization slug (= vCluster name = Gitea Org name).
	Slug string

	// DisplayName is the human-readable Organization name (label-safe
	// or annotation only — display strings don't go in resource names).
	DisplayName string

	// Tier is org | corporate.
	Tier string

	// OrgKind is customer | internal (spec.kind). It is a label of the
	// Organization's namespace, which Flux applies in every region: the
	// Organization itself exists only where the control plane runs, and
	// bp-sso-bridge asks for the kind in every region. Any other value
	// renders as customer, the kind with fewer rights.
	OrgKind string

	// SovereignFQDN is the Sovereign domain (e.g. omantel.omani.works).
	SovereignFQDN string

	// HostCluster is the canonical name of the host cluster the
	// vCluster lives on (e.g. hz-fsn-rtz-prod). Drives the
	// openova.io/host-cluster label per NAMING §6.2.
	HostCluster string

	// VClusterChartVersion is the exact version of the chart of the Blueprint
	// bp-vcluster, the umbrella over the upstream vcluster chart and named
	// vcluster like it. It is never the upstream chart's version: the source
	// controller would then keep a stored upstream archive, which refuses the
	// values rendered here. Per Inviolable Principle #4 this is configurable
	// (env var) — never hardcoded in the renderer.
	VClusterChartVersion string

	// VClusterHelmRepoName is the in-cluster Flux HelmRepository to
	// source that chart from. Default: "loft" in "vcluster-system"
	// (bootstrap-kit slot 60), which follows the registry variables: the
	// parent's registry before the sovereignty cutover, the Sovereign's own
	// one after it.
	VClusterHelmRepoName      string
	VClusterHelmRepoNamespace string

	// VClusterImageRegistry is the registry host every vCluster image
	// (syncer StatefulSet + the k8s-distro init image) pulls through.
	// Default defaultVClusterImageRegistry.
	//
	// MIRROR-EVERYTHING (#3760, Refs #3376 #3754): the per-Org vCluster
	// StatefulSet is admission-gated by the `harbor-proxy-pull` Kyverno
	// ClusterPolicy (Enforce), which DENIES any image not matching the
	// `*/proxy-*/*` glob. vcluster 0.33.x renders TWO denied initContainer
	// images off ghcr.io — the k8s distro `loft-sh/kubernetes` AND the
	// `loft-sh/vcluster-oss` syncer — so BOTH must be re-tagged through
	// the registry's proxy-cache (`<registry>/proxy-ghcr/loft-sh/...`),
	// exactly like the platform's own bp-dmz/mgmt/rtz-vcluster charts.
	// The controller hands in the configured origin host until the cutover has
	// moved the region to the Sovereign's own registry, and that registry's
	// host afterwards (controller/image_registry.go).
	VClusterImageRegistry string

	// PlanSlug is the plan slug (a package sku of the offer without "plan.";
	// a retired "flexi" renders as S in grow mode, EffectivePlan) the customer
	// purchased — the SINGLE truth-source for the resource cap that
	// materializes on the Org boundary namespace (Workstream B, #4292 /
	// EPIC #4293). Stored as the slug by the tenant service, sent as it is by
	// the two CR-minting emitters (funnel + BSS) and carried on the
	// Organization CR `spec.planSlug`. Drives planQuotaIn(Offer, ...): the
	// ResourceQuota + LimitRange the org-controller co-renders on the `<slug>`
	// host namespace. Empty or unknown is the offer's smallest package so a
	// legacy Org CR without the field still gets a quota rather than running
	// uncapped. 5-pillar Pillar 1: the cap the customer pays for IS the cap
	// that materializes.
	PlanSlug string

	// OverageMode is the package's overage mode, from the Organization CR
	// spec.commerce.overageMode (founder model, 2026-10-10): "capped" — the
	// ResourceQuota limits are the plan headline, exactly the render before
	// the field existed — or "grow" — the limits are raised to the grow
	// ceiling and usage above the headline is billed in arrears by BSS.
	// Empty (no spec.commerce, or a block without the field) and any other
	// value read as "capped". A flexi Organization is grow whatever this
	// says (EffectivePlan).
	OverageMode string

	// GrowCeilingCPU / GrowCeilingMemory are the grow ceiling as Kubernetes
	// quantities ("8", "16Gi"), from spec.commerce.growCeiling.vcpu /
	// .memoryGB. Read only when OverageMode is "grow". Empty (or
	// unparseable) = the package's grow ceiling (growTops: its grow block,
	// else the largest package's headline). See quotaLimitsFor for the clamps.
	GrowCeilingCPU    string
	GrowCeilingMemory string
	// GrowCeilingDisk is the grow ceiling for the customer's application
	// storage as a Kubernetes quantity ("250Gi"), from
	// spec.commerce.growCeiling.diskGB. Read only in grow mode; empty =
	// the package's disk grow ceiling (growTops). See quotaDiskFor.
	GrowCeilingDisk string

	// OverageStoppedUntil is spec.overageStoppedUntil (RFC3339) while the
	// BSS spend-limit stop is IN FORCE — the controller sets it only when
	// the clock is before that instant, so Render stays pure. Non-empty on a
	// grow Organization renders it capped: the headline on the limits term
	// and the package disk on the app-storage quota, with
	// openova.io/overage-stopped-until stamped on both quotas. Empty =
	// no stop. Ignored in capped mode (nothing to stop).
	OverageStoppedUntil string

	// ClasslessPlatformCredit is the summed effective requests/limits of
	// the platform pods in the namespace that do NOT carry PriorityClass
	// catalyst-org-platform — every pod admitted before the Policy existed
	// (platform_scope.go, "classless platform credit"). plan-quota is ALWAYS
	// scoped NotIn [catalyst-org-platform], so it charges exactly these pods
	// as if they were the customer's; adding their usage to its hard cancels
	// that charge. Recomputed by the controller every reconcile: as each pod
	// is replaced, Kyverno stamps the new one, platform-quota charges it, and
	// the credit shrinks to zero. Zero value = no credit.
	ClasslessPlatformCredit PlatformCredit

	// CreditUnknown — the controller could not list the namespace's pods
	// (on a fresh rollout the read RBAC lands in the same Flux apply as this
	// render, so the FIRST render after the upgrade is always unknown). The
	// hard cap then never shrinks: per resource it is the larger of the live
	// plan-quota hard (LivePlanQuotaHard) and the static safe bound — plan +
	// coredns + vcluster-0 + the whole modelled platform stack as credit.
	CreditUnknown     bool
	LivePlanQuotaHard map[string]string

	// RetiringReleases names the retiring releases (platform_scope.go,
	// retiring) that still run a pod in the namespace, read from the pods by
	// the same reconcile (gitops.RetiringReleaseOf). Their rows are added to
	// platform-quota while they exist; empty = the static table.
	// LivePlatformQuotaHard is platform-quota's hard cap on the cluster, the
	// floor when the pods are unlistable (CreditUnknown).
	RetiringReleases      []string
	LivePlatformQuotaHard map[string]string

	// ControllerServiceAccount / ControllerNamespace name the org-controller's
	// own ServiceAccount, bound to read the Org namespace's pods for the
	// credit above (vcluster/platform-scope-rbac.yaml). Empty = the chart defaults
	// catalyst-organization-controller / catalyst-system.
	ControllerServiceAccount string
	ControllerNamespace      string

	// ConsoleCertificate is the name of the Secret with the issued certificate
	// of the Organization's console, and ConsoleCertificateNamespace where it
	// stands: the controller may read it there (controller_secrets.go). Empty =
	// the Organization has no address under a pool domain.
	ConsoleCertificate          string
	ConsoleCertificateNamespace string

	// OrgFenceAllowNamespaces are the namespaces outside its own that a pod
	// synced out of the Organization's vCluster may reach: the controller flag
	// --org-fence-allow-namespaces, parsed by ParseOrgFenceAllowNamespaces.
	// Empty = DefaultOrgFenceAllowNamespaces.
	OrgFenceAllowNamespaces []string

	// AuthzListener (NET-171) is true when the Organization declares the
	// open-banking product (DeclaresAuthzListener: its
	// spec.tenantPublic.passthroughHosts holds "fingate"), whose authorization
	// listener Keycloak's consent step dials on 8081. It renders the exception
	// org-fence-authz (orgFenceAuthzTemplate) and takes the pods labelled
	// fingate.openova.io/listener=authz out of the fence's own selector. False
	// renders neither.
	AuthzListener bool

	// AgentPodModelProvider (SEC-627) is the Organization's
	// spec.agentPodModelProvider: true renders agent-pod-model-provider
	// (agentPodModelProviderTemplate).
	AgentPodModelProvider bool

	// PlatformStandbys (SVC-672) is what the volumes of the database copies
	// hold that the platform adds to this Organization's websites on a
	// Sovereign of more than one region, read by the controller from the live
	// databases. StandbysUnknown: it could not read them yet; plan-storage then
	// never falls below LivePlanStorageHard, its hard cap on the cluster.
	PlatformStandbys    resource.Quantity
	StandbysUnknown     bool
	LivePlanStorageHard map[string]string

	// PairedRegions is true on a Sovereign of more than one region. The
	// website's database then runs its local standbys (ADR-0054), and the
	// plan-quota credits them (includedCreditIn).
	PairedRegions bool

	// OrgTenant (CTL-208) is the per-Organization Keycloak and own-domain
	// Certificate of an Organization with a sign-in of its own (org_tenant.go); nil
	// renders neither.
	OrgTenant *OrgTenantInputs

	// AgentRuntime is the version and the chart source of the Organization's
	// agent runtime, read from the installation's own release of the chart
	// (org_agent_runtime.go); nil, on an installation without the agent
	// platform, renders none.
	AgentRuntime *AgentRuntimeInputs

	// Offer is the committed offer, the document of the ConfigMap
	// catalyst-system/commerce-offer the controller watches (offer_source.go).
	// The plan's quota, its grow ceiling and its plan-cap figures are read
	// from it (planQuotaIn, growTops). Nil is the default offer embedded in
	// core/controllers/pkg/offer: the Sovereign has published none.
	Offer *offer.Document

	// OpenBaoAddr is the address of this region's OpenBao at the listener
	// stage, the controller's OPENBAO_ADDR, which the chart derives from the
	// one stage value (SEC-330): the Organization's SecretStore dials it.
	// Empty is the address of the stage (storetls.AddressOf).
	OpenBaoAddr string

	// OpenBaoListenerStage is that one stage value, the controller's
	// OPENBAO_LISTENER_STAGE, which the chart passes beside OPENBAO_ADDR. The
	// Organization's releases get it as global.openbaoListenerStage, and the
	// namespace's egress to the store admits the ports the store serves at it
	// (storetls.ServedPorts). Empty is read from OpenBaoAddr
	// (storetls.StageOf); a stage that disagrees with the address, or neither
	// value given, fails the render: there is no default.
	OpenBaoListenerStage string
}

// RetiredPlanFlexi is the pay-per-use plan the commercial model retired
// (founder model, 2026-10-10: grow on any package IS pay as you go above a
// commitment). An Organization still carrying spec.planSlug "flexi" is
// rendered as the S package in grow mode on every reconcile (EffectivePlan):
// the S headline as its commitment, the S grow ceiling (the XL shape) as its
// limit. Nothing renders, sells or rates a flexi boundary any more; the slug
// stays readable so an older CR still reconciles.
const RetiredPlanFlexi = "flexi"

// EffectivePlan is the plan and overage mode a boundary is rendered with:
// flexi → S in grow (its ceiling, if any, is honoured as for any grow
// package); every other slug without the blanks around it, as flexi is read
// (no slug of the offer has a blank, and a padded slug is not a label value
// the openova.io/plan label could carry). Exported so the controller's
// postcondition readback and any caller that reports the plan agree with
// the render.
func EffectivePlan(planSlug, overageMode string) (slug, mode string, retired bool) {
	planSlug = strings.TrimSpace(planSlug)
	if strings.EqualFold(planSlug, RetiredPlanFlexi) {
		return "s", OverageModeGrow, true
	}
	return planSlug, overageMode, false
}

// Overage modes Inputs.OverageMode carries (spec.commerce.overageMode).
const (
	OverageModeCapped = "capped"
	OverageModeGrow   = "grow"
)

// PlanQuota is the per-plan resource cap the org-controller materializes on
// the Org boundary host namespace (#4292). It REPLACES both the retired
// marketplace-api `SizeResources` (raw req.Size string, dev-tiny, no
// LimitRange) and the provisioning `planLimits` (syncer-pod-only). The cap is
// keyed by the plan SLUG of a package of the offer (the sku without "plan."),
// so the resource the customer pays for is exactly the resource that
// materializes.
//
// The overcommit model (#6971, NC-OO-Pricing.xlsx 2026-06-28): a package is
// sold by its HEADLINE shape — S 1 vCPU / 2 GB, M 2 / 4, L 4 / 8, XL 8 / 16 —
// and that headline is the LIMIT: the ceiling the customer's workloads may
// burst to and the cap the customer pays for. What the Sovereign PROVISIONS
// for it — the guaranteed share, reserved on the node — is the headline over
// the workbook's overcommit ratios, CPU 6× and memory 3×: S 167m / 683Mi,
// M 334m / 1366Mi, L 667m / 2731Mi, XL 1334m / 5462Mi (headline ÷ 6 and ÷ 3,
// rounded UP to the millicore / MiB so the ratio is never exceeded). That
// guaranteed share is the REQUEST.
//
//	CPULimit   / MemLimit   — the headline the customer bought; the
//	                          ResourceQuota's limits.cpu / limits.memory term.
//	CPURequest / MemRequest — the guaranteed share the Sovereign reserves;
//	                          the ResourceQuota's requests.cpu / requests.memory
//	                          term. The hard cap on each side is that term PLUS
//	                          the vCluster control-plane overhead
//	                          (vclusterControlPlaneOverhead) PLUS the
//	                          per-Organization platform-stack overhead
//	                          (platformStack), each side with its own figures,
//	                          so neither overhead eats into the plan.
//	Burstable — a plan with no hard ceiling and no ResourceQuota (the
//	            LimitRange still renders a small floor). No plan in the table
//	            is Burstable since flexi retired (RetiredPlanFlexi → S grow);
//	            the gate is kept so a future soft plan is one row away.
//	            Fixed tiers (S/M/L/XL) are hard-capped.
type PlanQuota struct {
	Slug       string
	CPULimit   string // headline, e.g. "1", "2", "4", "8"
	MemLimit   string // headline, e.g. "2Gi", "4Gi"
	CPURequest string // guaranteed = headline ÷ 6, e.g. "167m"
	MemRequest string // guaranteed = headline ÷ 3, e.g. "683Mi"
	// DiskLimit is the package's disk headline (the workbook's GB as Gi,
	// like the memory headline): the requests.storage cap of the in-vCluster
	// app-storage quota in capped mode (appStorageQuotaTemplate).
	DiskLimit string
	Burstable bool
}

// planOvercommitCPU / planOvercommitMemory are the workbook's overcommit
// ratios — the headline limit over the guaranteed request. They are stamped
// on the live LimitRange (openova.io/plan-overcommit-cpu / -memory) and size
// its per-container default request from its default limit.
const (
	planOvercommitCPU    = 6
	planOvercommitMemory = 3
)

// offerOr is the offer a render reads: d, or the default offer embedded in
// core/controllers/pkg/offer when d is nil (a Sovereign whose
// catalyst-system/commerce-offer ConfigMap does not exist).
func offerOr(d *offer.Document) *offer.Document {
	if d == nil {
		return offer.Default()
	}
	return d
}

// quotaOf is the quota rule of the offer contract for one package: the
// limits are its shape (vcpu cores, memory_gb and disk_gb as Gi) and the
// requests those limits over the planOvercommitCPU / planOvercommitMemory
// ratios, rounded up to the millicore and the MiB
// (TestPlanQuota_RequestIsHeadlineOverOvercommit). offer.Parse has checked
// every shape is a positive decimal, so every quantity parses.
func quotaOf(p offer.Package) PlanQuota {
	cpu, mem := resource.MustParse(p.VCPU), resource.MustParse(p.MemoryGB+"Gi")
	cpuMilli, memBytes := cpu.MilliValue(), mem.Value()
	return PlanQuota{
		Slug:       p.Slug,
		CPULimit:   p.VCPU,
		MemLimit:   p.MemoryGB + "Gi",
		CPURequest: fmt.Sprintf("%dm", (cpuMilli+planOvercommitCPU-1)/planOvercommitCPU),
		MemRequest: fmt.Sprintf("%dMi", (memBytes+planOvercommitMemory<<20-1)/(planOvercommitMemory<<20)),
		DiskLimit:  p.DiskGB + "Gi",
	}
}

// planQuotaIn is the cap of a plan slug in the offer d (nil: the default
// offer): the package whose sku is "plan.<slug>" (case and surrounding space
// ignored), or the offer's smallest package (offer.Document.Smallest) for an
// empty or unknown slug, so an Organization without a known plan still gets
// the smallest paid cap rather than running uncapped. PlanKnown tells the
// two apart.
func planQuotaIn(d *offer.Document, planSlug string) PlanQuota {
	d = offerOr(d)
	if p, ok := d.PackageBySlug(planSlug); ok {
		return quotaOf(p)
	}
	return quotaOf(d.Smallest())
}

// PlanKnown reports whether the offer d (nil: the default offer) sells the
// plan an Organization's spec.planSlug names, after EffectivePlan (the retired
// flexi reads as s). False means Render sized the boundary from the offer's
// smallest package instead; the controller reports it as the condition
// PlanKnown.
func PlanKnown(d *offer.Document, planSlug string) bool {
	slug, _, _ := EffectivePlan(planSlug, "")
	_, ok := offerOr(d).PackageBySlug(slug)
	return ok
}

// ONE boundary primitive (founder, 2026-09-10: "the 1 SME customer must have
// 1 vcluster"). Every Organization — any package slug of the committed offer,
// the retired flexi, an empty legacy slug, "free", or a slug nobody has heard
// of — is backed by a dedicated Org
// vCluster rendered into its host `<slug>` namespace. The plan slug sizes the
// boundary (planQuotaIn → ResourceQuota + LimitRange, and the QoS shape) and
// never selects it.
//
// Until 2026-09-10 a "tier gate" here (boundaryIsVcluster, Refs #4292 #4297)
// put free/S Organizations onto the bare host namespace and only paid M+ onto
// a vCluster, behind a `const allTiersVcluster = false` whose comment promised
// a one-line flip. The flip was never safe to take: the predicate had been
// copied into three more modules (the funnel's BoundaryIsVcluster, the BSS
// door's isolationForTier, the console's isolationForPlan), each carrying its
// own copy of the constant, and behind it a second file set, a second pod-name
// shape, a second readiness rule and a second status stamp had grown. The gate
// is REMOVED rather than flipped: there is no predicate left to keep in
// lockstep, so nothing can drift, and Render below has exactly one shape.

// BoundaryResourceQuotaName / BoundaryLimitRangeName are the object names the
// boundary templates below render into the `<slug>` host namespace. They are
// exported AND interpolated into the templates through renderView (never
// re-typed as a string literal in either place) so the controller's
// provisioning-postcondition readback (provisioning_postconditions.go, #5395)
// probes for EXACTLY the objects this renderer authored — one source of truth,
// so a rename here can never leave the verifier looking for a name nothing
// writes (a verifier that silently checks the wrong name is worse than none).
const (
	BoundaryResourceQuotaName = "plan-quota"
	BoundaryLimitRangeName    = "plan-limits"
	// AppStorageQuotaName is the in-vCluster ResourceQuota that caps the
	// customer's application storage (appStorageQuotaTemplate).
	AppStorageQuotaName = "app-storage"
)

// appStorageQuotaDoc is the apps-tree filename of the app-storage quota.
const appStorageQuotaDoc = "storagequota.yaml"

// PlanRendersResourceQuota reports whether Render emits
// `vcluster/resourcequota.yaml` for a plan — i.e. whether the Org's boundary
// namespace is EXPECTED to carry a `plan-quota` ResourceQuota once Flux has
// applied the boundary tree.
//
// This is the exported form of the `!quota.Burstable` gate inside Render, and
// it exists so that "this Org has no ResourceQuota" becomes a DECIDED outcome
// instead of an ambiguous one (#5395). Fixed tiers (S/M/L/XL — plus the
// ""/free/unknown slugs planQuotaIn sizes from the offer's smallest package)
// are hard-capped and MUST
// carry the quota. The retired flexi plan renders as S in grow mode
// (EffectivePlan), so it carries the quota too (#6971); only a Burstable row —
// none today — would carry none. Without this predicate an operator looking at
// a quota-less namespace could not distinguish "uncapped by design" from "the
// boundary tree never landed" — the two are byte-identical on the cluster,
// which is exactly how a partially-provisioned Org passed for a healthy one.
//
// The LimitRange (BoundaryLimitRangeName) has no such gate — Render emits it
// for EVERY plan — so its absence is ALWAYS a delivery gap.
// That asymmetry is what makes the pair a usable diagnostic; see
// provisioning_postconditions.go.
//
// NOTE (Refs #5393, decided with the #6902 follow-ups): the SIZE of the cap is
// the purchased plan PLUS the vCluster control-plane overhead PLUS the
// per-Organization platform-stack overhead — see vclusterControlPlaneOverhead
// and platformStack below. This predicate answers only "is a quota object
// expected at all", never "how big it is".
func PlanRendersResourceQuota(planSlug string) bool {
	slug, _, _ := EffectivePlan(planSlug, "")
	return !planQuotaIn(nil, slug).Burstable
}

// ─── The vCluster control plane is overhead, not purchased capacity ─────────
//
// Every Organization's vCluster control plane runs in the SAME host `<slug>`
// namespace the plan ResourceQuota caps (#6902): the `vcluster-0` StatefulSet
// pod (the syncer container behind the k8s-distro init container) and the
// vCluster's own coredns, which the syncer mirrors down from the virtual
// `kube-system` into the host namespace. Both are charged to `plan-quota` at
// admission. With the quota equal to the bare plan an S Organization bought
// 2 vCPU and could schedule ~1.48 of them — the control plane ate the rest.
// Decision (follow-up to #6902, Refs #4292 #6867): the hard cap is the
// purchased plan PLUS the control plane's own requests/limits, so the control
// plane never eats into what the customer bought and the customer's usable
// share equals the plan exactly. Chargeback is unchanged by this: the platform
// collector meters the Organization's workload requests and excludes these
// control-plane pods (products/chargeback/.../collector.go) — they are overhead
// the Sovereign pays, not usage the customer bought.
//
// The figures are derived from THIS renderer's own values: vclusterControlPlane
// is the ONE place the vcluster HelmRelease template below takes its resource
// numbers from, and vclusterControlPlaneOverhead is computed from it — never
// from a chart default read elsewhere or a figure quoted in a PR. The pin test
// (TestVClusterControlPlaneOverhead_PinnedToRenderedValues) parses the rendered
// HelmRelease, walks EVERY `resources` block under spec.values and recomputes
// the overhead; a block the classification there does not know fails the
// build, so a new sidecar cannot land in the quota unaccounted.
//
// Quota arithmetic follows the pod-usage rule the ResourceQuota admission
// plugin applies: a pod's effective request (and limit) per resource is
// max(sum of its app containers, its largest init container). vcluster-0 is
// one app container (syncer) behind one init container (k8s distro), so it
// costs max(syncer, distro); coredns is a pod of its own and adds in full.
// Requests and limits are carried SEPARATELY: coredns runs Burstable (20m
// requests, 1000m limits — the vcluster chart's own shape, which #4758 already
// had to admit by dropping the LimitRange ratio), so a single figure would
// leave one of the two hard caps short.

// containerShape is one container's requests/limits exactly as the vcluster
// HelmRelease template renders them.
type containerShape struct {
	RequestsCPU    string
	RequestsMemory string
	LimitsCPU      string
	LimitsMemory   string
}

// vclusterControlPlaneShape is every resource figure this renderer writes into
// the vCluster HelmRelease values. The template interpolates these fields; the
// overhead is computed from them. Change a figure here and both move together.
type vclusterControlPlaneShape struct {
	// Syncer is controlPlane.statefulSet.resources — vcluster-0's app
	// container (apiserver + controller-manager + syncer processes).
	Syncer containerShape
	// Distro is controlPlane.distro.k8s.resources — vcluster-0's `kubernetes`
	// init container (copies the k8s binaries; #4389/#4297 shape).
	Distro containerShape
	// CoreDNS is controlPlane.coredns.deployment.resources — the vCluster's
	// coredns pod, synced into the host namespace from the virtual kube-system.
	CoreDNS containerShape
	// VolumeSize is controlPlane.statefulSet.persistence.volumeClaim.size —
	// the `data-vcluster-0` PVC (embedded SQLite backing store).
	VolumeSize string
}

// vclusterControlPlane is the shape rendered today. The syncer and distro
// figures are the requests==limits shapes #4389/#4297 introduced; the coredns
// figures are the vcluster 0.33 chart's own defaults, restated here so the
// overhead is derived from this render rather than from a default read off
// the chart (identical to the merged default, so the chart's
// vClusterConfigHash — and vcluster-0 — do not move).
var vclusterControlPlane = vclusterControlPlaneShape{
	Syncer:     containerShape{RequestsCPU: "500m", RequestsMemory: "1Gi", LimitsCPU: "500m", LimitsMemory: "1Gi"},
	Distro:     containerShape{RequestsCPU: "200m", RequestsMemory: "256Mi", LimitsCPU: "200m", LimitsMemory: "256Mi"},
	CoreDNS:    containerShape{RequestsCPU: "20m", RequestsMemory: "64Mi", LimitsCPU: "1000m", LimitsMemory: "170Mi"},
	VolumeSize: "5Gi",
}

// ControlPlaneOverhead is what the per-Org vCluster control plane charges to
// the host-namespace ResourceQuota, per hard-cap resource, plus the storage its
// backing-store volume claims. CPU is exact in millicores
// (Quantity.MilliValue), memory and storage in bytes (Quantity.Value).
type ControlPlaneOverhead struct {
	RequestsCPU    resource.Quantity
	RequestsMemory resource.Quantity
	LimitsCPU      resource.Quantity
	LimitsMemory   resource.Quantity
	Storage        resource.Quantity
}

// vclusterControlPlaneOverhead is THE overhead value the ResourceQuota adds to
// every hard-capped plan: computed once from vclusterControlPlane, pinned to
// the rendered HelmRelease by test.
var vclusterControlPlaneOverhead = controlPlaneOverheadOf(vclusterControlPlane)

// controlPlaneOverheadOf applies the ResourceQuota pod-usage rule to the
// rendered shape: vcluster-0 = max(syncer, distro) per resource (one app
// container behind one init container), coredns = its own pod, summed.
func controlPlaneOverheadOf(s vclusterControlPlaneShape) ControlPlaneOverhead {
	vc0 := podEffectiveShape([]containerShape{s.Syncer}, []containerShape{s.Distro})
	dns := podEffectiveShape([]containerShape{s.CoreDNS}, nil)
	return ControlPlaneOverhead{
		RequestsCPU:    sumQuantities(vc0.RequestsCPU, dns.RequestsCPU),
		RequestsMemory: sumQuantities(vc0.RequestsMemory, dns.RequestsMemory),
		LimitsCPU:      sumQuantities(vc0.LimitsCPU, dns.LimitsCPU),
		LimitsMemory:   sumQuantities(vc0.LimitsMemory, dns.LimitsMemory),
		Storage:        mustQuantity(s.VolumeSize),
	}
}

// podEffectiveShape is the Kubernetes effective pod request/limit per resource:
// max(sum(app containers), max(init containers)) — the figure the ResourceQuota
// admission plugin charges for the pod.
func podEffectiveShape(containers, inits []containerShape) containerShape {
	eff := func(pick func(containerShape) string) string {
		var sum resource.Quantity
		for _, c := range containers {
			sum.Add(mustQuantity(pick(c)))
		}
		for _, c := range inits {
			if q := mustQuantity(pick(c)); q.Cmp(sum) > 0 {
				sum = q
			}
		}
		return sum.String()
	}
	return containerShape{
		RequestsCPU:    eff(func(c containerShape) string { return c.RequestsCPU }),
		RequestsMemory: eff(func(c containerShape) string { return c.RequestsMemory }),
		LimitsCPU:      eff(func(c containerShape) string { return c.LimitsCPU }),
		LimitsMemory:   eff(func(c containerShape) string { return c.LimitsMemory }),
	}
}

func sumQuantities(a, b string) resource.Quantity {
	q := mustQuantity(a)
	q.Add(mustQuantity(b))
	return q
}

// mustQuantity parses a resource literal from this file's own constants. A
// typo is a build-time defect of this package, so it panics at init rather
// than rendering a quota nobody asked for.
func mustQuantity(s string) resource.Quantity {
	q, err := resource.ParseQuantity(s)
	if err != nil {
		panic(fmt.Sprintf("gitops: bad resource literal %q: %v", s, err))
	}
	return q
}

// quotaHard is the four hard-cap strings a ResourceQuota template renders, in
// the canonical Quantity spelling. Since #7067 there are two per Organization:
// plan-quota (planQuotaHard — the plan term + the synced coredns + what every
// Organization is given; plan M requests "334m" + 20m + 428m → "782m", limits
// "2" + 1000m + 2500m → "5500m") and
// platform-quota (platformQuotaHard — vcluster-0 + the platform stack + the
// transient headroom).
type quotaHard struct {
	RequestsCPU    string
	RequestsMemory string
	LimitsCPU      string
	LimitsMemory   string
}

// packageIn is the package of the offer d (nil: the default offer) a plan
// slug is sized from: the package the slug names, else the smallest. It is
// the package planQuotaIn read, so packageIn(d, planQuotaIn(d, s).Slug) is
// the same package.
func packageIn(d *offer.Document, planSlug string) offer.Package {
	d = offerOr(d)
	if p, ok := d.PackageBySlug(planSlug); ok {
		return p
	}
	return d.Smallest()
}

// topPackage is the offer's largest package: the highest price, ties to the
// later sku (plan.xl in the default offer). Its headline is the DEFAULT grow
// ceiling of every other package, and it grows to TWICE its own headline
// (decided 2026-10-10 — otherwise the largest package could not grow
// at all). Read from the offer, never restated as a literal, so a published
// change of the largest package moves the ceilings with it.
func topPackage(d *offer.Document) offer.Package {
	top := d.Packages[0]
	for _, p := range d.Packages[1:] {
		if p.PriceMinor > top.PriceMinor || (p.PriceMinor == top.PriceMinor && p.SKU > top.SKU) {
			top = p
		}
	}
	return top
}

// growAllowed reports whether the package q was sized from may grow. Only a
// grow block with allowed false refuses it: a package without a grow block
// grows to the derived ceiling (growTops), as every package of the default
// offer does.
func growAllowed(d *offer.Document, q PlanQuota) bool {
	g := packageIn(d, q.Slug).Grow
	return g == nil || g.Allowed
}

// growTops is the grow ceiling of the package q was sized from — the default
// and the most a customer may choose — per dimension (cpu cores, memory and
// disk as Gi): the ceiling the package's grow block sets, else the top
// package's headline (twice it for the top package itself); never below the
// package's own headline, so grow never caps tighter than what was bought.
func growTops(d *offer.Document, q PlanQuota) (cpu, mem, disk string) {
	d = offerOr(d)
	p, top := packageIn(d, q.Slug), topPackage(d)
	twice := p.SKU == top.SKU
	var set offer.Grow
	if p.Grow != nil && p.Grow.Allowed {
		set = *p.Grow
	}
	return growDimension(p.VCPU, top.VCPU, set.VCPU, "", twice),
		growDimension(p.MemoryGB, top.MemoryGB, set.MemoryGB, "Gi", twice),
		growDimension(p.DiskGB, top.DiskGB, set.DiskGB, "Gi", twice)
}

// growDimension is one dimension of growTops: set (the grow block's ceiling)
// when not empty, else the top headline (doubled when twice), raised to the
// package's own headline when below it. offer.Parse has checked every value
// is a decimal quantity, so each parses.
func growDimension(own, topHeadline, set, unit string, twice bool) string {
	var c resource.Quantity
	switch {
	case set != "":
		c = mustQuantity(set + unit)
	case twice:
		c = mustQuantity(topHeadline + unit)
		c.Add(mustQuantity(topHeadline + unit))
	default:
		c = mustQuantity(topHeadline + unit)
	}
	if f := mustQuantity(own + unit); c.Cmp(f) < 0 {
		return f.String()
	}
	return c.String()
}

// quotaLimitsFor is the plan term on the ResourceQuota LIMITS side for a
// fixed-tier plan, per overage mode (founder model, 2026-10-10):
//
//   - capped (also empty or any unknown mode): the headline, q.CPULimit /
//     q.MemLimit, returned as the table's own strings so the render is
//     byte-for-byte the pre-overage one.
//   - grow: the grow ceiling. An empty, unparseable or non-positive value is
//     the package's grow ceiling (growTops). Two clamps, per resource:
//     a ceiling BELOW the plan headline is raised to the headline (grow can
//     never cap tighter than the package the customer paid for); a ceiling
//     ABOVE the package's grow ceiling (growTops: its grow block's ceiling,
//     else the largest package's headline, twice it for the largest) is
//     lowered to it. The order path validates the same bounds upstream;
//     these clamps keep a CR that reached the controller another way inside
//     them. A package whose grow block says allowed false renders as capped.
//
// The REQUESTS side is not this function's: it stays the guaranteed share
// (headline ÷ overcommit) in both modes. grow reports whether the ceiling was
// applied. Burstable plans have no limits term (they render no quota).
func quotaLimitsFor(d *offer.Document, q PlanQuota, mode, ceilCPU, ceilMem string) (cpu, mem string, grow bool) {
	if q.Burstable {
		return "", "", false
	}
	if mode != OverageModeGrow || !growAllowed(d, q) {
		return q.CPULimit, q.MemLimit, false
	}
	topCPU, topMem, _ := growTops(d, q)
	return clampCeiling(ceilCPU, q.CPULimit, topCPU),
		clampCeiling(ceilMem, q.MemLimit, topMem), true
}

// clampCeiling resolves one grow-ceiling value into [floor, top] (both this
// file's own literals), defaulting to top when v is empty, unparseable or not
// positive. It returns the canonical Quantity spelling.
func clampCeiling(v, floor, top string) string {
	t := mustQuantity(top)
	c, err := resource.ParseQuantity(strings.TrimSpace(v))
	if err != nil || c.Sign() <= 0 {
		return t.String()
	}
	if f := mustQuantity(floor); c.Cmp(f) < 0 {
		return f.String()
	}
	if c.Cmp(t) > 0 {
		return t.String()
	}
	return c.String()
}

// quotaDiskFor is the requests.storage cap of the in-vCluster app-storage
// quota per overage mode: capped (also empty / unknown, and a package whose
// grow block says allowed false) → the package disk; grow → the disk ceiling
// clamped into [package disk, the disk of growTops] (empty or unparseable =
// that ceiling). Burstable plans carry no disk cap.
func quotaDiskFor(d *offer.Document, q PlanQuota, mode, ceilDisk string) (disk string, grow bool) {
	if q.Burstable || q.DiskLimit == "" {
		return "", false
	}
	if mode != OverageModeGrow || !growAllowed(d, q) {
		v := mustQuantity(q.DiskLimit)
		return v.String(), false
	}
	_, _, top := growTops(d, q)
	return clampCeiling(ceilDisk, q.DiskLimit, top), true
}

// QuotaDiskFor is the exported form of quotaDiskFor keyed by plan slug,
// after EffectivePlan (flexi → S grow), against the default offer.
func QuotaDiskFor(planSlug, overageMode, growCeilingDisk string) (disk string, grow bool) {
	slug, mode, _ := EffectivePlan(planSlug, overageMode)
	return quotaDiskFor(nil, planQuotaIn(nil, slug), mode, growCeilingDisk)
}

// QuotaLimitsFor is the exported form of quotaLimitsFor keyed by plan slug,
// against the default offer: the cpu / memory plan term the ResourceQuota
// renders on its limits side (before the control-plane and platform-stack
// overheads are added), and whether the grow ceiling replaced the headline.
// Burstable plans return empty strings. PlanRendersResourceQuota still
// answers whether a quota renders at all — the overage mode never changes
// that.
func QuotaLimitsFor(planSlug, overageMode, growCeilingCPU, growCeilingMemory string) (cpu, memory string, grow bool) {
	slug, mode, _ := EffectivePlan(planSlug, overageMode)
	return quotaLimitsFor(nil, planQuotaIn(nil, slug), mode, growCeilingCPU, growCeilingMemory)
}

// String renders the overhead the way the ResourceQuota annotation carries it,
// so an operator reading the live object sees the split without the source.
func (o ControlPlaneOverhead) String() string {
	return fmt.Sprintf("requests cpu=%s memory=%s; limits cpu=%s memory=%s; storage=%s",
		o.RequestsCPU.String(), o.RequestsMemory.String(),
		o.LimitsCPU.String(), o.LimitsMemory.String(), o.Storage.String())
}

// ─── The per-Organization platform stack is overhead, not purchased capacity ─
//
// Every Organization is delivered with the SAME set of platform HelmReleases
// in its host `<slug>` namespace, none of which the customer chose from the
// catalog: bp-keycloak (the Organization's own Keycloak plus its bundled
// PostgreSQL) and bp-agenity (the agentic dashboard plus the oidc-gate in
// front of it). No per-Organization gateway and no proxy shell are among them
// (AIP-181, ADR-0030). The BSS door renders both for every
// Organization unconditionally (products/catalyst/bootstrap/api/internal/
// handler/organization_gitops.go orgTenantTemplates; bp-wordpress-tenant and
// bp-stalwart-tenant in that same map are given to every Organization too, but
// in the CUSTOMER scope: they are NOT in this list, and plan-quota holds them
// on top of the plan — includedStack, plan_quota_included.go). Every one of
// their pods — and every hook, CronJob and
// surge pod they create — carries PriorityClass catalyst-org-platform and is
// charged to `platform-quota`, never to the customer's `plan-quota`
// (platform_scope.go).
//
// Measured on hw307 (Acme Walk, plan S, 2026-09-10 17:10Z): with the quota
// equal to plan + control plane, vcluster-0 was admitted and bp-keycloak-0 was
// refused — `requested: limits.cpu=1,limits.memory=2Gi | used:
// limits.cpu=3450m,limits.memory=4394Mi | limited: limits.cpu=3500m,
// limits.memory=5290Mi` — so the Helm install timed out and every release
// behind the keycloak dependency, the purchased WordPress and Stalwart among
// them, waited on it forever. The stack then was ~4.5 CPU / 7 GiB of limits,
// larger than the S plan by itself.
//
// Decision (Refs #6902 #6867; same principle as the control plane): the stack
// is OpenOva's overhead delivered with every Organization, not the customer's
// purchase. Since #7067 it is admitted in its OWN scope: platform-quota =
// vcluster-0 + this stack + the transient headroom; plan-quota = the
// purchased plan + the synced coredns + the website and mail server every
// Organization is given (plan_quota_included.go), and the customer's
// applications consume the plan (platform_scope.go explains why one shared quota wedged
// hw307). Chargeback draws the same line
// (products/chargeback/internal/adapter/openova/collector.go isPlatformStack):
// these pods stay off the customer's k8s.* meters.
//
// WHAT IS COUNTED: the long-running pods each release keeps in the namespace,
// with every container the pod carries — the app container, native sidecars
// (which count like app containers) and plain init containers under the
// pod-usage max rule (podEffectiveShape). The figures come from the ONE place
// each is set: the BSS door pins keycloak and its postgresql; every other
// figure is the chart's own default, because the door does not override it.
// The pin test (plan_quota_plus_platform_stack_test.go) re-reads each of
// those sources, fails on drift, and checks the release list against
// orgTenantTemplates.
//
// A container the chart leaves UNSIZED (bp-agenity's `workspace-home` and
// `tool-identity-init` init containers) is admitted with the per-Org
// LimitRange defaults of the plan (limitRangeDefaults: default limit =
// headline/8, default request = that over the overcommit ratio) — so its cost, and with it the stack overhead, depends
// on the plan in principle. With the #6971 headlines (XL 8 vCPU / 16 GiB →
// defaults 1 CPU / 2Gi limit, 167m / 683Mi request) the agenity app
// containers dominate the pod on every plan, so the four figures coincide
// today; the rule is still applied per plan, and a larger headline would
// change XL first. A zero-value containerShape below means exactly that, and
// platformStackOverheadOf resolves it per plan.
//
// TRANSIENTS (Refs #7067): Helm hook Jobs (keycloak-config-cli 250m/256Mi)
// and the surge replica of a rolling Deployment are NOT in this
// long-running table; they are platformTransients and the Surge flag below,
// and platform-quota holds the largest of each on top of the stack
// (transientHeadroomOf). Until #7067 they were left to "ride the plan's
// unconsumed slack" in a quota shared with the customer — and on hw307 the
// customer took that slack and the keycloak hook was refused for 14h+, which
// wedged every release that depends on bp-keycloak. In its own scope the
// headroom is reserved for exactly those pods. The volumes of the stack are
// counted by the namespace's third quota, plan-storage (plan_storage.go).

// platformStackWorkload is one long-running pod the per-Organization platform
// stack keeps in the host namespace, with the requests/limits of every
// container it carries exactly as the source named in Source sets them.
type platformStackWorkload struct {
	// Name is the pod (or pod-name prefix) as it appears in the host namespace.
	Name string
	// Release is the HelmRelease that installs it — one of the two the BSS
	// door renders for every Organization.
	Release string
	// Source names where each figure is pinned, for the pin test and the reader.
	Source string
	// Containers are the app containers plus native sidecars; their shapes sum.
	Containers []containerShape
	// Inits are plain init containers; the largest competes with the sum above
	// under the pod-usage rule. A zero-value shape is a container the chart
	// leaves unsized, which the LimitRange defaults size per plan.
	Inits []containerShape
	// Surge marks a Deployment on the RollingUpdate strategy: a rollout
	// creates one extra pod before it removes the old one, which the
	// platform-quota's transient headroom must hold (transientHeadroomOf).
	// StatefulSets and the CNPG instance replace in place and do not surge.
	Surge bool
	// Volumes are the sizes of the claims the workload holds in the host
	// namespace, counted by plan-storage (plan_storage.go).
	Volumes []string
}

// platformStack is the stack rendered today. Change a figure at its Source
// and the pin test names this table; change it here and the pin test names
// the Source — the two cannot drift apart silently.
var platformStack = []platformStackWorkload{
	{
		Name: OrgTenantKeycloakRelease + "-0", Release: OrgTenantKeycloakRelease,
		Source: "org_tenant.go orgTenantKeycloakTemplate spec.values.keycloak.resources",
		// The bitnami subchart's own init containers are preset-sized below the
		// keycloak container on every plan; the hw307 admission message quoted
		// above charges this pod at exactly 1 CPU / 2Gi.
		Containers: []containerShape{{RequestsCPU: "1", RequestsMemory: "2Gi", LimitsCPU: "1", LimitsMemory: "2Gi"}},
	},
	{
		Name: OrgTenantKeycloakRelease + "-postgresql-0", Release: OrgTenantKeycloakRelease,
		Source: "org_tenant.go orgTenantKeycloakTemplate spec.values.keycloak.postgresql.primary.resources; " +
			"volume: the default of the bundled PostgreSQL chart (platform/keycloak/chart/charts), primary.persistence.size",
		Volumes:    []string{"8Gi"},
		Containers: []containerShape{{RequestsCPU: "500m", RequestsMemory: "512Mi", LimitsCPU: "500m", LimitsMemory: "512Mi"}},
	},
	{
		Name: "bp-agenity-0", Release: AgentWorkspaceName,
		Source: "products/agenity/chart/values.yaml resources (chepherd) and toolIdentity.resources (tool-identity, rendered under openovaMCP.enabled); " +
			"workspace-home and tool-identity-init are unsized in templates/statefulset.yaml and take the LimitRange defaults",
		Containers: []containerShape{
			{RequestsCPU: "1", RequestsMemory: "2Gi", LimitsCPU: "1", LimitsMemory: "2Gi"},       // chepherd
			{RequestsCPU: "10m", RequestsMemory: "32Mi", LimitsCPU: "10m", LimitsMemory: "32Mi"}, // tool-identity (AIP-155)
		},
		Volumes: []string{"5Gi", "10Gi"},  // persistence.state.size, persistence.repo.size
		Inits:   []containerShape{{}, {}}, // workspace-home, tool-identity-init → LimitRange defaults of the plan
	},
	{
		Name: "oidc-gate-agenity-<slug>", Release: AgentWorkspaceName,
		Source:     "products/agenity/chart/values.yaml oidcGate.resources",
		Surge:      true,
		Containers: []containerShape{{RequestsCPU: "50m", RequestsMemory: "64Mi", LimitsCPU: "50m", LimitsMemory: "64Mi"}},
	},
}

// PlatformStackOverhead is what the per-Organization platform stack charges to
// the host-namespace ResourceQuota, per hard-cap resource, for one plan. CPU is
// exact in millicores (Quantity.MilliValue), memory in bytes (Quantity.Value).
type PlatformStackOverhead struct {
	RequestsCPU    resource.Quantity
	RequestsMemory resource.Quantity
	LimitsCPU      resource.Quantity
	LimitsMemory   resource.Quantity
}

// platformStackOverheadOf applies the ResourceQuota pod-usage rule to every
// workload in the stack and sums the pods. def is the plan's LimitRange
// per-container defaults (limitRangeDefaults: defaultRequest on the request
// side, default on the limit side), which size any container the chart
// leaves unsized — so the result is per plan.
func platformStackOverheadOf(stack []platformStackWorkload, def containerShape) PlatformStackOverhead {
	sized := func(cs []containerShape) []containerShape {
		out := make([]containerShape, len(cs))
		for i, c := range cs {
			if c == (containerShape{}) {
				c = def
			}
			out[i] = c
		}
		return out
	}
	var o PlatformStackOverhead
	for _, w := range stack {
		eff := podEffectiveShape(sized(w.Containers), sized(w.Inits))
		o.RequestsCPU.Add(mustQuantity(eff.RequestsCPU))
		o.RequestsMemory.Add(mustQuantity(eff.RequestsMemory))
		o.LimitsCPU.Add(mustQuantity(eff.LimitsCPU))
		o.LimitsMemory.Add(mustQuantity(eff.LimitsMemory))
	}
	return o
}

// platformStackOverheadFor is the stack overhead for a plan: the shared table
// resolved against that plan's LimitRange defaults.
func platformStackOverheadFor(q PlanQuota) PlatformStackOverhead {
	return platformStackOverheadOf(platformStack, limitRangeDefaults(q))
}

// String renders the overhead the way the ResourceQuota annotation carries it.
func (o PlatformStackOverhead) String() string {
	return fmt.Sprintf("requests cpu=%s memory=%s; limits cpu=%s memory=%s",
		o.RequestsCPU.String(), o.RequestsMemory.String(),
		o.LimitsCPU.String(), o.LimitsMemory.String())
}

// renderTemplates is the named template set the controller uses.
// Keep these inline (text/template) — the rendered output is YAML
// that Flux applies via Kustomization. Per Inviolable Principle #4
// no values are hardcoded inside; every knob comes from Inputs.
//
// The three pod-security.kubernetes.io labels make the API server's built-in
// Pod Security admission refuse, in every Organization host namespace, a Pod
// below the baseline level (privileged, host namespaces, host paths, added
// capabilities) and warn on one below restricted. They are the same for every
// Organization, so they are not an Inputs knob. Admission only judges new
// Pods: a running Pod is never evicted when the labels land. Baseline admits a
// Pod with an inline CSI volume, which is how a workload reads its secrets.
const namespaceTemplate = `apiVersion: v1
kind: Namespace
metadata:
  name: {{ .Slug }}
  labels:
    openova.io/organization: {{ .Slug }}
    openova.io/host-cluster: {{ .HostCluster }}
    openova.io/sovereign: {{ .SovereignFQDN }}
    openova.io/managed-by: catalyst
    openova.io/tier: {{ .Tier }}
    openova.io/organization-kind: {{ .OrgKind }}
    pod-security.kubernetes.io/enforce: baseline
    pod-security.kubernetes.io/enforce-version: latest
    pod-security.kubernetes.io/warn: restricted
  annotations:
    openova.io/display-name: {{ .DisplayName | quote }}
`

// vclusterTemplate is the HelmRelease of an Organization's vCluster. Its list
// networking.replicateServices.fromHost mirrors four host Services into the
// vCluster: keycloak/keycloak and the model gateway model-gateway/model-gateway
// under their host names, and the tool server, whose host Service is
// catalyst-system/openova-mcp-bp-openova-mcp (the fullname of chart
// bp-openova-mcp under release openova-mcp of kit slot 13d), as
// openova-mcp/openova-mcp. So inside the vCluster the names
// model-gateway.model-gateway.svc.cluster.local and
// openova-mcp.openova-mcp.svc.cluster.local resolve (AIP-170). No virtual
// namespace of this list may bear the name of a host platform namespace: the
// acceptance check ISO-1 fails an Organization whose vCluster lists one
// (isoHostNamespaces, tests/acceptance/sovereign/internal/suite/
// check_org_isolation.go), so the tool server is not mirrored into
// catalyst-system. The names answer because agentPlaneServices opens the pods
// behind the two Services on port 8080 in the host-side policy and exempts
// exactly those pods from the egress deny of orgFenceTemplate (AIP-202). Axon
// and the meter are not mirrored. The fourth entry mirrors catalyst-api, whose
// host Service catalyst-system/catalyst-api serves the signer key set at
// GET /api/v1/auth/signers.jwks, as catalyst-api/catalyst-api, so
// catalyst-api.catalyst-api.svc.cluster.local resolves too, behind the same
// rules (AIP-171).
const vclusterTemplate = `apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: vcluster
  namespace: {{ .Slug }}
  labels:
    openova.io/organization: {{ .Slug }}
    openova.io/vcluster: {{ .Slug }}
    openova.io/host-cluster: {{ .HostCluster }}
    openova.io/sovereign: {{ .SovereignFQDN }}
    openova.io/managed-by: flux
    app.kubernetes.io/managed-by: flux
spec:
  interval: 10m
  # #5003 (Refs #3376): a FRESH funnel Org's FIRST vcluster install pulls the
  # k8s-distro init image (proxy-ghcr/loft-sh/kubernetes:vX) through a COLD
  # Sovereign-Harbor proxy-ghcr cache — ~3m11s live on hw241 — which blows past
  # Flux's default 5m Helm-operation timeout as "context deadline exceeded".
  # WORSE, with install.remediation.retries UNSET (=0) Flux marks the HR
  # Stalled=True / RetriesExceeded ("terminal error: cannot remediate failed
  # release") and it NEVER self-heals — even though vcluster-0 actually comes up
  # 1/1 Running once the pull finally lands. That strands the org-controller
  # (vcluster_ready:false forever) → the tenant-<slug>-kubeconfig secret is never
  # minted → the per-Org apps Kustomization fails "unable to read KubeConfig
  # secret" → WordPress/the customer app never deploys → the app FQDN 404s (the
  # last terminal blocker for zero-touch marketplace-funnel app-serve).
  #
  # Durable fix, two parts:
  #   (1) timeout: 10m — widen the Helm-operation deadline so the first cold
  #       proxy-ghcr pull of the vcluster images (k8s-distro + vcluster-oss
  #       syncer) fits inside a single install attempt.
  #   (2) install/upgrade.remediation.retries: -1 — retry INDEFINITELY instead of
  #       terminally stalling, so any residual transient cold-pull timeout
  #       self-heals on the next reconcile rather than requiring an operator to
  #       manually kick the wedged HR. Harbor warms after the first pull, so the
  #       retry converges quickly. (-1 is Flux's "infinite retries" sentinel; the
  #       vcluster boundary is load-bearing for the whole Org, so we never want it
  #       to give up — unlike the day-2 app HRs which cap at 3.)
  timeout: 10m
  install:
    remediation:
      retries: -1
  upgrade:
    remediation:
      retries: -1
  chart:
    spec:
      # The upstream chart's name is also the name of the Blueprint chart over it.
      # helm-controller uninstalls a release whose chart name changes, and with
      # it the virtual cluster and its volumes: never change this line.
      chart: vcluster
      version: {{ .VClusterChartVersion | quote }}
      sourceRef:
        kind: HelmRepository
        name: {{ .VClusterHelmRepoName }}
        namespace: {{ .VClusterHelmRepoNamespace }}
  values:
    # The Blueprint chart wraps the upstream chart as its subchart
    # vcluster: every value below belongs to that subchart.
    vcluster:
      controlPlane:
        distro:
          k8s:
            enabled: true
            # MIRROR-EVERYTHING (#3760): the k8s-distro image is
            # initContainers[0] of the vcluster StatefulSet (vcluster 0.33.x
            # renders ghcr.io/loft-sh/kubernetes:vX). The harbor-proxy-pull
            # Kyverno ClusterPolicy (Enforce) DENIES it off ghcr.io — re-tag
            # through the Sovereign Harbor proxy-cache so it matches the
            # */proxy-*/* glob, lockstep with bp-dmz/mgmt/rtz-vcluster.
            image:
              registry: {{ .VClusterImageRegistry }}
              repository: proxy-ghcr/loft-sh/kubernetes
            # #4389/#4297: the k8s-distro is initContainers[0] with an asymmetric
            # 40m/100m + 64Mi/256Mi shape (ratio 2.5/4) — the per-Org LimitRange
            # of the time (#4292, maxLimitRequestRatio 1; the ratio is gone since
            # #4758) rejected it alongside the syncer. Rendered requests==limits
            # since then so the whole vcluster-0 pod is admitted; kept as is.
            # Figures come from vclusterControlPlane.Distro — the same values the
            # plan ResourceQuota's control-plane overhead is computed from.
            resources:
              requests:
                cpu: {{ .ControlPlane.Distro.RequestsCPU }}
                memory: {{ .ControlPlane.Distro.RequestsMemory }}
              limits:
                cpu: {{ .ControlPlane.Distro.LimitsCPU }}
                memory: {{ .ControlPlane.Distro.LimitsMemory }}
        coredns:
          # #3859 (first proven walkorg/hw167): vcluster 0.33.x's baked-in default
          # coredns is coredns/coredns:1.14.1 — a tag that does NOT exist on
          # docker.io (real tags are 1.11.x/1.12.x). The per-Org vCluster's coredns
          # then ImagePullBackOffs ("unexpected media type text/html … not found"),
          # the vCluster never gets cluster DNS, and the customer's purchased app
          # can never resolve/serve → the #3376 funnel terminal is unreachable.
          # The platform vClusters (mgmt/rtz/dmz) only escape because they pin the
          # vcluster subchart at 0.23.0 (baked-in coredns 1.11.3, valid). Pin the
          # same valid 1.11.3 through the Sovereign Harbor proxy-cache (docker.io →
          # proxy-dockerhub, the same project the provisioning alpine/k8s init uses)
          # so it ALSO satisfies the harbor-proxy-pull Kyverno Enforce (*/proxy-*/*).
          deployment:
            image: {{ .VClusterImageRegistry }}/proxy-dockerhub/coredns/coredns:1.11.3
            # The vcluster 0.33 chart's own default coredns shape (requests
            # 20m/64Mi, limits 1000m/170Mi), restated from vclusterControlPlane.CoreDNS
            # so the control-plane overhead the plan ResourceQuota carries is
            # derived from THIS render, not from a default read off the chart. The
            # syncer mirrors this pod into the host <slug> ns where the quota
            # charges it. Byte-identical to the merged chart default, so the
            # chart's vClusterConfigHash — and vcluster-0 — do not move. #4758 is
            # why this pod can never be Guaranteed (and why requests and limits
            # carry separate overhead figures).
            resources:
              requests:
                cpu: {{ .ControlPlane.CoreDNS.RequestsCPU }}
                memory: {{ .ControlPlane.CoreDNS.RequestsMemory }}
              limits:
                cpu: {{ .ControlPlane.CoreDNS.LimitsCPU }}
                memory: {{ .ControlPlane.CoreDNS.LimitsMemory }}
        backingStore:
          database:
            embedded:
              enabled: true
        statefulSet:
          # MIRROR-EVERYTHING (#3760): the syncer image is initContainers[1]
          # (+ the main container). Pull it through the Sovereign Harbor
          # proxy-cache too — ghcr.io is denied by harbor-proxy-pull.
          image:
            registry: {{ .VClusterImageRegistry }}
            repository: proxy-ghcr/loft-sh/vcluster-oss
          # #4389/#4297: the per-Org LimitRange of the time (#4292,
          # maxLimitRequestRatio {cpu:1,memory:1}; the ratio is gone since #4758)
          # ALSO applied to the vcluster control-plane StatefulSet (it runs
          # natively in the Org host ns, NOT inside the vcluster) — the asymmetric
          # 100m/2000m + 192Mi/2Gi shape was 'forbidden: cpu limit to request
          # ratio is 20' → vcluster-0 never scheduled → m-tier Orgs could not
          # provision their vcluster at all (#4297 keystone). Rendered
          # requests==limits (Guaranteed QoS) since then and kept as is: the
          # LimitRange carries no ratio today, but the shape is what the plan
          # ResourceQuota's control-plane overhead is derived from.
          # Figures come from vclusterControlPlane.Syncer — the same values the
          # plan ResourceQuota's control-plane overhead is computed from.
          resources:
            requests:
              cpu: {{ .ControlPlane.Syncer.RequestsCPU }}
              memory: {{ .ControlPlane.Syncer.RequestsMemory }}
            limits:
              cpu: {{ .ControlPlane.Syncer.LimitsCPU }}
              memory: {{ .ControlPlane.Syncer.LimitsMemory }}
          persistence:
            volumeClaim:
              size: {{ .ControlPlane.VolumeSize }}
        service:
          enabled: true
          spec:
            type: ClusterIP
      exportKubeConfig:
        context: vcluster
        server: https://vcluster.{{ .Slug }}:443
        insecure: false
        # The vCluster always writes its default vc-vcluster with the
        # properties above. The additional Secret is the SOURCE of the
        # region-local kubeconfig producer (region_local.go): same bytes, the
        # name its readers in <slug> use, auto-reflected into flux-system. No
        # namespace: another namespace would join the vCluster's cache.
        additionalSecrets:
          - name: tenant-{{ .Slug }}-kubeconfig
            server: https://vcluster.{{ .Slug }}:443
            insecure: false
            context: vcluster
      sync:
        toHost:
          services:
            enabled: true
          ingresses:
            enabled: false
          # ENABLE networkPolicy SYNC (#4292, MANDATORY). loft-sh vcluster
          # defaults this to false, so a NetworkPolicy authored INSIDE the
          # Org-vcluster lives only in the vcluster apiserver and is NEVER
          # reflected to Cilium on the host where it is actually enforced —
          # intra-Org isolation between Environments would silently not exist
          # (the wide-open-vcluster bug). With this on, the syncer mirrors the
          # default-deny + same-Org-allow NetworkPolicy this controller co-renders
          # in the apps tree to the host <slug> ns. (Distinct from the
          # bp-mgmt/rtz-vcluster networkPolicy.enabled knob, which is a HOST
          # whole-ns NetworkPolicy -- a different mechanism.)
          networkPolicies:
            enabled: true
          # #4785: sync gateway-api HTTPRoutes to the host <slug> ns. A customer
          # app's Helm chart (e.g. bp-openclaw, bp-wordpress-tenant) renders an
          # HTTPRoute for its external ingress and is installed INTO the
          # Org-vcluster (apps tree, via kubeConfig). A vanilla vcluster has NO
          # gateway.networking.k8s.io CRD, so the install fails with
          # 'no matches for kind HTTPRoute in gateway.networking.k8s.io' and no
          # customer app ever serves (proven live hw225 uat225wp). Enabling the
          # custom-resource sync imports the HTTPRoute CRD (copied from host) so
          # the app can create it, AND reflects it to the host <slug> ns where the
          # Cilium Gateway routes external traffic to the app pod — the same
          # host-reflection model as services/networkPolicies above.
          customResources:
            httproutes.gateway.networking.k8s.io:
              enabled: true
        fromHost:
          ingressClasses:
            enabled: true
      # #4739/#4803/#4821: mirror the HOST keycloak Service INTO the vcluster so a
      # vcluster-hosted app (bp-openclaw) resolves keycloak.keycloak.svc.cluster.
      # local and fetches the realm JWKS IN-CLUSTER — dodging the kom4dc NAT-EIP
      # hairpin that 503s /readyz when the JWKS is pulled from the public issuer's
      # EXTERNAL jwks_uri (the gateway EIP, unreachable from a Pod on kom4dc).
      # Pairs with openclaw's OIDC_INTERNAL_ISSUER_URL seam (#4803).
      #
      # #4821: loft vcluster 0.33.4 has NO sync.fromHost.services key — its
      # values.schema.json rejects it ("Additional property services is not
      # allowed"), so the vcluster HelmRelease InstallFailed and the ENTIRE
      # customer-Org provision stalled (dns/certs/keycloak/registry never ran;
      # first surfaced on the first real customer-Org vcluster prov, hw228 acme).
      # The correct vcluster config to import a host Service is
      # networking.replicateServices.fromHost (a list of {from,to} — host-ns/svc
      # to virtual-ns/svc) — the same key the platform's bp-mgmt-vcluster chart
      # uses for shared-pg.
      networking:
        replicateServices:
          fromHost:
            - from: keycloak/keycloak
              to: keycloak/keycloak
            - from: model-gateway/model-gateway
              to: model-gateway/model-gateway
            - from: catalyst-system/openova-mcp-bp-openova-mcp
              to: openova-mcp/openova-mcp
            - from: catalyst-system/catalyst-api
              to: catalyst-api/catalyst-api
      # #4785: REGISTER the Gateway-API HTTPRoute CRD inside the per-Org vcluster so
      # a customer app's chart (bp-wordpress etc.) can CREATE its ingress HTTPRoute.
      # A vanilla vcluster has NO gateway.networking.k8s.io CRD, and vcluster 0.33.4
      # sync.toHost.customResources (above) does NOT register the CRD in the vcluster
      # apiserver — it only reflects instances host-ward — so the kubeConfig-targeted
      # tenant-<slug>-apps Kustomization dry-run fails 'no matches for kind HTTPRoute
      # in gateway.networking.k8s.io/v1' and wedges the ENTIRE app tree (no customer
      # app ever serves). VALIDATED live on hw228 acme 2026-07-06: the moment this
      # CRD was registered the apps Kustomization flipped False->Ready/Applied and
      # WordPress+MySQL reached 1/1 Running. A STRUCTURAL stub
      # (x-kubernetes-preserve-unknown-fields) is sufficient — the vcluster only needs
      # to ACCEPT the create; the HOST Cilium Gateway-API operator holds the
      # authoritative full schema + does the real validation when toHost reflects the
      # route. Same mechanism bp-mgmt-vcluster uses (values.yaml experimental.deploy,
      # proven hw130) — see #4785 conclusive diagnosis.
      experimental:
        deploy:
          vcluster:
            manifests: |
              apiVersion: apiextensions.k8s.io/v1
              kind: CustomResourceDefinition
              metadata:
                name: httproutes.gateway.networking.k8s.io
                annotations:
                  api-approved.kubernetes.io: "https://github.com/kubernetes-sigs/gateway-api/pull/1111"
                  catalyst.openova.io/managed-by: org-controller
              spec:
                group: gateway.networking.k8s.io
                scope: Namespaced
                names:
                  kind: HTTPRoute
                  listKind: HTTPRouteList
                  plural: httproutes
                  singular: httproute
                versions:
                  - name: v1
                    served: true
                    storage: true
                    schema:
                      openAPIV3Schema:
                        type: object
                        x-kubernetes-preserve-unknown-fields: true
                  - name: v1beta1
                    served: true
                    storage: false
                    schema:
                      openAPIV3Schema:
                        type: object
                        x-kubernetes-preserve-unknown-fields: true
`

// resourceQuotaTemplate is the CUSTOMER-scope quota of the Org boundary host
// namespace (#4292; split by admission scope in #7067 — platform_scope.go):
// scoped PriorityClass NotIn [catalyst-org-platform], so it admits every pod
// the platform scope does not — the website and mail server every
// Organization is given (bp-wordpress-tenant, bp-stalwart-tenant), every
// Application the customer adds and every pod the syncer mirrors out of the
// Org vCluster — against the plan the customer purchased PLUS the vCluster's
// coredns (a synced pod, and so in this scope; added as overhead so it never
// eats the plan) PLUS the given applications (includedCreditFor,
// plan_quota_included.go: their pods and the room of their Helm operations,
// so the plan's part is left as sold for what the customer adds). The vcluster-0
// pod and the per-Organization platform stack are charged to platform-quota
// (platformQuotaTemplate) instead; until #7067 they shared this object with
// the customer, which let customer usage starve a platform hook (hw307).
//
// The plan term is NOT the same on both sides (#6971 overcommit model): the
// limits.* cap carries the HEADLINE the customer bought (M: 2 CPU / 4Gi), the
// requests.* cap carries the GUARANTEED share the Sovereign provisions for it
// (M: 334m / 1366Mi — headline ÷ 6 and ÷ 3). The customer's workloads may
// request up to the guaranteed share and burst up to the headline; what they
// pay for is the headline, what is reserved for them is the guarantee. A
// Burstable plan (none today; flexi retired and renders as S grow) would
// render NO ResourceQuota — the controller skips this file for Burstable plans.
//
// Overage mode (spec.commerce.overageMode, founder model 2026-10-10): in
// "capped" the limits plan term is the headline as above; in "grow" it is the
// grow ceiling (quotaLimitsFor) and the requests side does not move. The mode
// and, in grow, the ceiling are stamped as openova.io/overage-mode and
// openova.io/grow-ceiling.
//
// The scopeSelector is immutable on a live ResourceQuota, and every
// Organization created before #7067 carries an UNSCOPED plan-quota: the
// kustomize.toolkit.fluxcd.io/force annotation lets Flux recreate the object
// once instead of wedging the boundary Kustomization on "field is immutable".
//
// The split is stamped as annotations so an operator reading the LIVE object
// (`kubectl get resourcequota plan-quota -o yaml`) can reconcile the number to
// the plan without this source: annotations survive apply, the YAML comment
// block does not.
//
// 5-pillar Pillar 1: the cap the customer pays for IS the cap that
// materializes — and is usable in full, because the platform's own pods are in
// another scope.
const resourceQuotaTemplate = `# The customer's quota. Scoped to every pod that is NOT PriorityClass
# {{ .PlatformPriorityClass }} - the website and mail server every Organization
# is given, every Application the customer adds and every pod synced out of
# the Organization vCluster. The per-Org vCluster control plane (vcluster-0)
# and the per-Organization platform stack carry that class and are admitted
# against {{ .PlatformQuotaName }}, so nothing OpenOva runs eats into what the
# customer bought, and nothing the customer runs can starve OpenOva's pods.
# The plan term is the headline on limits and the guaranteed share (headline
# over the CPU 6x / memory 3x overcommit) on requests; the vCluster's synced
# coredns and the given website and mail server are added on top, so the
# plan's part is left as sold for what the customer adds.
#   plan {{ .PlanSlug }} headline (limits): {{ .PlanCapText }}
#   plan {{ .PlanSlug }} guaranteed (requests): {{ .PlanGuaranteedText }}
#   vcluster coredns (synced): {{ .CoreDNSText }}
#   given to every Organization (bp-wordpress-tenant, bp-stalwart-tenant): {{ .IncludedText }}
#     (the website and mail server the funnel installs for every
#     Organization, not chosen by the customer: their pods, the largest hook
#     pod and one surge replica, so the plan's part stays as sold)
#   classless platform credit: {{ .CreditText }}
#     (platform pods admitted before the platform scope existed carry no
#     class and are charged here; their usage is added back so they never eat
#     the plan. It shrinks to zero as they are replaced - every new platform
#     pod is stamped and charged to {{ .PlatformQuotaName }})
#   overage mode: {{ .EffectiveOverageMode }}
{{- if .GrowCeilingText }}
#   grow ceiling (limits, in place of the headline): {{ .GrowCeilingText }}
#   usage above the headline is billed in arrears by BSS; the namespace's
#   storage is counted by {{ .PlanStorageQuotaName }}
{{- end }}
{{- if .OverageStoppedUntil }}
#   grow held at the headline until {{ .OverageStoppedUntil }}: the BSS spend
#   limit was reached this billing period (spec.overageStoppedUntil)
{{- end }}
apiVersion: v1
kind: ResourceQuota
metadata:
  name: {{ .ResourceQuotaName }}
  namespace: {{ .Slug }}
  labels:
    openova.io/organization: {{ .Slug }}
    openova.io/plan: {{ .PlanSlug | labelValue }}
    openova.io/managed-by: catalyst
    openova.io/quota-scope: customer
  annotations:
    openova.io/quota-formula: "purchased plan + the vCluster's synced coredns + what every Organization is given + the classless platform credit (every pod not in PriorityClass {{ .PlatformPriorityClass }})"
    openova.io/included-applications-credit: {{ .IncludedText | quote }}
    openova.io/classless-platform-credit: {{ .CreditText | quote }}
    openova.io/plan-cap: {{ .PlanCapText | quote }}
    openova.io/plan-guaranteed-cpu: {{ .Quota.CPURequest | quote }}
    openova.io/plan-guaranteed-memory: {{ .Quota.MemRequest | quote }}
    openova.io/plan-overcommit-cpu: "{{ .OvercommitCPU }}"
    openova.io/plan-overcommit-memory: "{{ .OvercommitMemory }}"
    openova.io/vcluster-coredns-overhead: {{ .CoreDNSText | quote }}
    openova.io/overage-mode: {{ .EffectiveOverageMode | quote }}
{{- if .GrowCeilingText }}
    openova.io/grow-ceiling: {{ .GrowCeilingText | quote }}
{{- end }}
{{- if .OverageStoppedUntil }}
    openova.io/overage-stopped-until: {{ .OverageStoppedUntil | quote }}
{{- end }}
    kustomize.toolkit.fluxcd.io/force: enabled
spec:
  scopeSelector:
    matchExpressions:
      - scopeName: PriorityClass
        operator: NotIn
        values:
          - {{ .PlatformPriorityClass }}
  hard:
    requests.cpu: "{{ .Hard.RequestsCPU }}"
    requests.memory: "{{ .Hard.RequestsMemory }}"
    limits.cpu: "{{ .Hard.LimitsCPU }}"
    limits.memory: "{{ .Hard.LimitsMemory }}"
`

// appStorageQuotaTemplate caps the CUSTOMER's application storage - and only
// that (#6971, founder model 2026-10-10: capped mode caps disk). It is a
// ResourceQuota rendered into the apps tree, so the per-Org apps Kustomization
// (spec.kubeConfig -> the Org vCluster apiserver, targetNamespace=<slug>,
// per_org_flux.go) applies it INSIDE the vCluster, into the namespace every
// Catalyst Application install targets. The vCluster's own apiserver enforces
// requests.storage at PVC admission there.
//
// Why inside the vCluster too, beside the host's plan-storage: only the
// customer's Applications exist there, so a claim above the plan's disk is
// refused where the Application that made it runs. The host namespace also
// holds the volumes of the platform and of what every Organization is given;
// plan-storage counts those beside the plan (plan_storage.go).
//
// The figure: capped -> the package disk of the committed offer (default
// offer: S 25Gi, M 50Gi, L 100Gi, XL 250Gi); grow -> the disk ceiling
// (spec.commerce.growCeiling.diskGB, default and top the package's grow
// block, else the top package's disk, twice it on the top package); a grow
// Organization whose BSS spend limit is reached renders capped
// until spec.overageStoppedUntil. Lowering the cap never deletes a volume: the
// apiserver refuses NEW claims while usage is above it.
//
// Known limit, stated plainly: the quota covers the Applications namespace. A
// customer on a package with kube-API access could create a second namespace
// inside its vCluster, which this quota does not cover; its claims are synced
// to the host namespace, where plan-storage counts them.
const appStorageQuotaTemplate = `apiVersion: v1
kind: ResourceQuota
metadata:
  name: {{ .AppStorageQuotaName }}
  namespace: {{ .AppNamespace }}
  labels:
    openova.io/organization: {{ .Slug }}
    openova.io/plan: {{ .PlanSlug | labelValue }}
    openova.io/managed-by: catalyst
  annotations:
    openova.io/quota-formula: "the customer's application storage only; the host namespace as a whole is counted by {{ .PlanStorageQuotaName }}"
    openova.io/plan-disk: {{ .Quota.DiskLimit | quote }}
    openova.io/overage-mode: {{ .EffectiveOverageMode | quote }}
{{- if .RetiredPlan }}
    openova.io/retired-plan: {{ .RetiredPlan | quote }}
{{- end }}
{{- if .GrowDiskText }}
    openova.io/grow-ceiling-disk: {{ .GrowDiskText | quote }}
{{- end }}
{{- if .OverageStoppedUntil }}
    openova.io/overage-stopped-until: {{ .OverageStoppedUntil | quote }}
{{- end }}
spec:
  hard:
    requests.storage: "{{ .StorageHard }}"
`

// limitRangeTemplate seeds defaultRequest/default so pods authored without
// explicit requests/limits still ADMIT once a ResourceQuota exists (a quota
// rejects any pod missing the limited resources).
//
// The defaults carry the plan's overcommit shape (#6971): the default LIMIT
// is the headline / 8, the default REQUEST is that over the workbook's ratio
// (CPU ÷ 6, memory ÷ 3) — limitRangeDefaults. A container authored without
// resources is therefore admitted requests<limits, Burstable, at the same
// guaranteed:headline proportion the plan itself has; an Application that
// needs more sets its own explicit requests, up to the ResourceQuota's caps.
// Until #6971 the two defaults were EQUAL (plan / 8 on both), which made every
// defaulted container Guaranteed and reserved the whole headline on the node;
// the headline is the cap the customer pays for, the guarantee is what the
// Sovereign provisions, and the defaults now say so.
//
// The overcommit ratios are stamped as annotations (openova.io/plan-
// overcommit-cpu / -memory) with the headline and the guarantee, so the live
// object states the model the defaults were derived from. They are NOT
// enforced as maxLimitRequestRatio — see the note inside the template.
const limitRangeTemplate = `apiVersion: v1
kind: LimitRange
metadata:
  name: {{ .LimitRangeName }}
  namespace: {{ .Slug }}
  labels:
    openova.io/organization: {{ .Slug }}
    openova.io/plan: {{ .PlanSlug | labelValue }}
    openova.io/managed-by: catalyst
  annotations:
    openova.io/plan-cap: {{ .PlanCapText | quote }}
    openova.io/plan-guaranteed-cpu: {{ .Quota.CPURequest | quote }}
    openova.io/plan-guaranteed-memory: {{ .Quota.MemRequest | quote }}
    openova.io/plan-overcommit-cpu: "{{ .OvercommitCPU }}"
    openova.io/plan-overcommit-memory: "{{ .OvercommitMemory }}"
{{- if .EffectiveOverageMode }}
    openova.io/overage-mode: {{ .EffectiveOverageMode | quote }}
{{- end }}
{{- if .GrowCeilingText }}
    openova.io/grow-ceiling: {{ .GrowCeilingText | quote }}
{{- end }}
spec:
  limits:
    - type: Container
      defaultRequest:
        cpu: "{{ .Defaults.RequestsCPU }}"
        memory: "{{ .Defaults.RequestsMemory }}"
      default:
        cpu: "{{ .Defaults.LimitsCPU }}"
        memory: "{{ .Defaults.LimitsMemory }}"
{{- /*
  NO maxLimitRequestRatio here — not 1 (#4758) and not the plan's 6 / 3
  (#6971) either. This template renders the HOST ns of a per-Org vCluster, and
  that namespace holds pods this plan does not size: the vcluster syncer
  reflects the vcluster's own bundled system pods into it (coredns: 20m
  requests / 1000m limits, ratio 50:1 cpu, 2.66:1 mem) and the per-Organization
  platform stack runs here too (platformStack). A LimitRange ratio applies to
  EVERY container admitted into the namespace, so any ratio tighter than 50:1
  forbids those pods at admission → coredns Pending → the vcluster runs
  nothing → the customer's first app (WordPress) 404s. Live-confirmed on hw223
  uatwalk223 with ratio 1 (syncer: "forbidden: cpu max limit to request ratio
  ... is 1, but provided 50"); the same admission rule would reject the same
  pods at 6. The plan's overcommit is therefore carried where it can be
  enforced without touching those pods — the ResourceQuota (guaranteed share on
  requests.*, headline on limits.*) and the defaults above — and stated on this
  object as annotations. The defaultRequest/default stay (they satisfy the
  ResourceQuota's "limited resource must be set" admission rule without
  imposing a ratio).
*/}}
`

// networkPolicyTemplate is the default-deny + same-Org-allow baseline rendered
// INSIDE the Org-vcluster apps tree (#4292). With sync.toHost.networkPolicies
// enabled (above) the syncer reflects it to the host `<slug>` ns where Cilium
// enforces it. Without the sync flag it is inert; without this policy the
// vcluster is wide open. Together they make intra-Org isolation REAL:
//
//   - default-deny: an empty podSelector selects all pods; absent Ingress
//     rules deny all ingress. The companion allow re-opens same-namespace.
//   - same-Org-allow: pods may talk to pods in the same namespace (the Org's
//     own Environments/Applications) and ask the cluster DNS pods, port 53 to
//     no other address. Cross-Org traffic — which would land in a DIFFERENT
//     host ns after sync — is denied. Products installed as releases beside
//     each other in the host ns are closed to each other by the release fence
//     of the application-controller.
const networkPolicyTemplate = `apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: default-deny-all
  namespace: {{ .AppNamespace }}
  labels:
    openova.io/organization: {{ .Slug }}
    openova.io/managed-by: catalyst
spec:
  podSelector: {}
  policyTypes:
    - Ingress
    - Egress
---
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: allow-same-org
  namespace: {{ .AppNamespace }}
  labels:
    openova.io/organization: {{ .Slug }}
    openova.io/managed-by: catalyst
spec:
  podSelector: {}
  policyTypes:
    - Ingress
    - Egress
  ingress:
    - from:
        - podSelector: {}
  egress:
    # Same-Org pod-to-pod.
    - to:
        - podSelector: {}
    # DNS resolution: the DNS pods of the cluster and of the virtual cluster,
    # and no other address.
    - to:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: kube-system
          podSelector:
            matchLabels:
              k8s-app: kube-dns
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: kube-system
          podSelector:
            matchLabels:
              k8s-app: vcluster-kube-dns
      ports:
        - protocol: UDP
          port: 53
        - protocol: TCP
          port: 53
`

// ciliumNetworkPolicyTemplate is the MANDATORY companion to the default-deny
// K8s NetworkPolicy above (#4292). A vanilla `networking.k8s.io/v1`
// NetworkPolicy expresses its allow-set PURELY as podSelector / namespaceSelector
// / ipBlock rules — none of which can match the Cilium RESERVED ENTITIES. On a
// Sovereign (every cluster runs the Cilium Gateway API) two reserved entities
// MUST be admitted or the default-deny silently breaks the Org's real workloads:
//
//   - `ingress` (+ `remote-node`): the Cilium Gateway / Envoy proxies
//     external traffic to the backend pod under the reserved `ingress` security
//     identity (Envoy runs in the host netns; the backend may sit on a peer
//     node). NO K8s NetworkPolicy selector matches it, so the customer's
//     purchased Application behind its HTTPRoute returns "upstream connect error
//     … connection timeout" / 503 (the #2940/#3374 app-plane wedge, fixed live
//     on hw165). fromEntities is the canonical expression. The gateway of the
//     peer region reaches the pod as `remote-node`, so that entity stays.
//     `host` is not admitted (NET-170).
//   - `kube-apiserver`: an in-vcluster Org app pod (and any in-cluster client)
//     reaches the cluster API as the special `kube-apiserver` entity, which no
//     podSelector/namespaceSelector/ipBlock (not even 0.0.0.0/0) covers (the
//     sso-bridge 0.2.14 saga). toEntities is the canonical expression.
//
// Cilium computes the UNION of every policy selecting an endpoint, so this CNP
// is PURELY ADDITIVE to the K8s default-deny: it grants gateway reachability +
// apiserver egress without weakening the cross-Org/cross-Environment denial
// (note: NO `world` — only the gateway, never direct public ingress).
//
// HOST-SIDE, NOT IN-VCLUSTER (#4475)
// ----------------------------------
// CRITICAL: this CNP renders into the HOST-applied `vcluster/host-apps` tree,
// NOT the `vcluster/apps` tree the syncer reflects from the vcluster apiserver.
// A vanilla vcluster has NO `cilium.io/v2` CRD — a CiliumNetworkPolicy applied
// INTO the vcluster apiserver fails the kustomize-controller dry-run
// (`no matches for kind "CiliumNetworkPolicy" in version "cilium.io/v2"`) and
// WEDGES the entire kubeConfig-targeted apps Kustomization for a vcluster-tier
// Org — taking the K8s NPs AND every day-2 Application install down with it
// (#4475 §1). A CNP is also NOT a syncable workload object (sync.toHost only
// reflects the K8s `networkPolicies` kind), so routing it through the vcluster
// at all is wrong. Instead it applies DIRECTLY to the host `<slug>` namespace,
// where Cilium's CRD lives AND where the syncer reflects the Org's vcluster
// pods — so `endpointSelector: {}` binds the actual reflected endpoints, the
// same de-vcluster host-ns enforcement pattern other host-enforced policies
// follow.
//
// endpointSelector {} = every endpoint in the namespace (matching the K8s
// default-deny's podSelector {} scope). On a CRD-less cluster (kind CI) the
// host-apps tree is simply not exercised by an enforcing agent — the K8s NP
// path in apps/ still applies; there the identity-aware datapath isn't
// enforcing anyway. On a real Sovereign the org-controller always emits it
// host-side.
const ciliumNetworkPolicyTemplate = `apiVersion: cilium.io/v2
kind: CiliumNetworkPolicy
metadata:
  name: allow-gateway-and-apiserver
  namespace: {{ .AppNamespace }}
  labels:
    openova.io/organization: {{ .Slug }}
    openova.io/managed-by: catalyst
    catalyst.openova.io/component: org-vcluster-gateway-netpol
spec:
  endpointSelector: {}
  ingress:
    # Admit the Cilium Gateway / Envoy datapath (reserved entities no K8s
    # NetworkPolicy selector can match) so the Org's Application behind its
    # HTTPRoute is reachable — without this the gateway→pod hop is dropped → 503.
    - fromEntities:
        - ingress
        - remote-node
    # SAME-ORG (same-namespace) intra-Org allow. WITHOUT this the vcluster's own
    # synced coredns (host ns pod) is denied reaching the vcluster apiserver pod
    # (vcluster-0 :8443 — a regular pod, NOT the reserved kube-apiserver entity),
    # so coredns never becomes ready and the vcluster never functions. The #4475
    # host-apps move left the same-Org-allow baseline stranded in the
    # vcluster/apps/ tree, which can ONLY apply AFTER the vcluster is functional →
    # chicken-and-egg deadlock (proven live hw225: coredns 0/1 forever, no app
    # ever deploys). endpointSelector {} default-denies every ns pod, so the
    # same-Org allow MUST be host-side + unconditional here. Same-namespace only
    # ⇒ cross-Org / cross-Environment denial is preserved.
    - fromEndpoints:
        - {}
    # PLATFORM GITOPS reach: the flux kustomize-controller (flux-system) applies
    # the Org's day-2 apps INTO the vcluster + mints the tenant-<slug>-kubeconfig
    # secret — it must reach the vcluster apiserver pod :8443. Cross-namespace, so
    # neither fromEntities nor the same-Org fromEndpoints covers it (proven live:
    # flux 10.42.x → vcluster-0:8443 tcp SYN dropped "Policy denied" → apps
    # Kustomization wedged "kubeConfig secret not found" forever). Scoped to the
    # trusted flux-system ns only.
    - fromEndpoints:
        - matchLabels:
            k8s:io.kubernetes.pod.namespace: flux-system
    # CNPG OPERATOR status (8000) + metrics (9187). The Organization namespace
    # holds the CNPG Clusters on the host: the WordPress database and the
    # funnel's CNPG primary. endpointSelector {} default-denies their ingress,
    # and the operator in cnpg-system is in none of the rules above, so it
    # cannot read an instance: CNPG reports "Instance Status Extraction Error:
    # HTTP communication issue" and the Cluster stays Ready=False while
    # Postgres runs (measured for the WordPress database on hw296, #6311). Two
    # charts carry their own carve-out for it (platform/postgres
    # networkpolicy-singleton-operator-probe.yaml, platform/wordpress-tenant
    # networkpolicy-cnpg-operator-probe.yaml) and others did not; like DNS
    # below, it belongs in the namespace baseline. Only those two ports, only
    # from that namespace. The pods the vCluster syncs stay closed to it: the
    # organization fence (org-fence.yaml) denies them ingress from every
    # namespace but this one and flux-system, and a deny wins.
    - fromEndpoints:
        - matchLabels:
            k8s:io.kubernetes.pod.namespace: cnpg-system
      toPorts:
        - ports:
            - port: "8000"
              protocol: TCP
            - port: "9187"
              protocol: TCP
    # CALLERS OF THE AGENT RUNTIME (AIP-202). The Organization's agent runtime
    # install (bp-kagent) runs in this namespace on the host and serves its API
    # on port 8083, Service kagent-controller (placement and a2aURLTemplate of
    # docs/ledger/plan/spikes/AIP-030.yaml). One rule per caller, port 8083
    # only: catalyst-api, ops-records, and the Substrate's egress gateway in
    # ate-system, through which the agents call. The workers of every
    # Organization run in ate-system too and are not admitted. The install's
    # Service is not global, so its callers are in this cluster and no
    # selector names the cluster label. The pods the vCluster syncs stay
    # closed to these callers: the organization fence (org-fence.yaml) denies
    # them ingress from every namespace but this one and flux-system, and a
    # deny wins.
{{- range .AgentRuntimeCallers }}
    - fromEndpoints:
        - matchLabels:
            k8s:io.kubernetes.pod.namespace: {{ .Namespace }}
            k8s:{{ .LabelKey }}: {{ .LabelValue }}
      toPorts:
        - ports:
            - port: "{{ $.AgentRuntimeAPIPort }}"
              protocol: TCP
{{- end }}
  egress:
    # CLUSTER DNS — 53 UDP + TCP to kube-system CoreDNS.
    #
    # #5617 ROOT CAUSE. This policy carries an egress section under
    # endpointSelector {}, and in Cilium the moment ANY policy selecting an
    # endpoint declares egress, that endpoint's egress becomes deny-by-default
    # outside the union of every such policy. So this one rule set decides
    # egress for EVERY pod in the Org namespace. It used to name kube-apiserver
    # and same-namespace endpoints and NOTHING else — no DNS — which left every
    # workload that ships no DNS egress of its own unable to resolve a single
    # name. Measured live on hw292 Org uatco: the bp-oidc-gate companion
    # (ingress-only CNP) 500'd every OAuth callback AFTER a successful login —
    # oauthproxy.go:881, lookup keycloak.keycloak.svc.cluster.local on
    # 10.96.0.10:53 i/o timeout — while the sibling agenity pod in the SAME
    # namespace resolved fine because its chart ships an egress CNP with DNS.
    #
    # Fixing it per-chart is a per-instance patch that the NEXT per-Org chart
    # re-breaks (#4437 was the first recurrence, #5617 the second). DNS belongs
    # in the namespace baseline: it is required by every workload without
    # exception, and admitting it weakens no isolation boundary — CoreDNS is a
    # read-only name service, and cross-Org/cross-Environment denial is
    # unchanged because this grants nothing but :53 to kube-system.
    #
    # toEndpoints, NEVER toCIDR/ipBlock: a CIDR rule cannot match an in-cluster
    # pod identity under Cilium (#4360) and never matches a ClusterMesh remote
    # identity (#4656), so a CIDR-shaped DNS allow would be inert here and
    # silently re-break the second region of a 2-region Sovereign.
    #
    # L3/L4 ONLY — deliberately no L7 dns rule here. An L7 DNS rule would put
    # EVERY pod in the Organization namespace behind the cilium-agent DNS proxy,
    # which is a datapath and latency change this policy has no reason to make:
    # the goal is to stop denying DNS, not to filter it. A per-workload chart CNP
    # may still add an L7 DNS rule for its own pods; Cilium unions the two.
    - toEndpoints:
        - matchLabels:
            k8s:io.kubernetes.pod.namespace: kube-system
            k8s-app: kube-dns
      toPorts:
        - ports:
            - port: "53"
              protocol: UDP
            - port: "53"
              protocol: TCP
    # Admit egress to the cluster API (the reserved kube-apiserver entity) so an
    # in-vcluster Org app pod / in-cluster client can reach :443/:6443.
    - toEntities:
        - kube-apiserver
      toPorts:
        - ports:
            - port: "443"
              protocol: TCP
            - port: "6443"
              protocol: TCP
    # SAME-ORG egress: coredns / app pods → the vcluster apiserver pod + each
    # other. Same-namespace only ⇒ no cross-Org weakening. Completes the bootstrap
    # path that the vcluster-gated baseline could never deliver in time.
    - toEndpoints:
        - {}
    # THE SECRETS STORE (SEC-265): the seed and birth Jobs of the secrets
    # library (platform/secrets-lib) log in and write at OpenBao on the ports
    # it serves at the listener stage (SEC-330, storetls.ServedPorts): the plain
    # 8200 and the TLS 8202 at the two transitional stages, where a chart pinned
    # before the stage still dials 8200, and 8202 alone at tls. They dial it
    # here at openbao.openbao.svc and at a peer at openbao-<peer>.openbao.svc,
    # which ClusterMesh routes to that region's server Pods. The cluster label term
    # keeps Cilium from narrowing the selector to the local cluster (the
    # selector of the store's own egress to its peers,
    # platform/openbao/chart/templates/peer-trust.yaml). Only the server Pods,
    # only the stage's ports. The pods the vCluster syncs stay closed to the store: the
    # organization fence (org-fence.yaml) denies them egress to every namespace
    # but this one and OrgFenceAllowNamespaces, and a deny wins.
    - toEndpoints:
        - matchLabels:
            k8s:io.kubernetes.pod.namespace: openbao
            k8s:app.kubernetes.io/name: openbao
            k8s:component: server
          matchExpressions:
            - key: io.cilium.k8s.policy.cluster
              operator: Exists
      toPorts:
        - ports:
{{- range .OpenBaoPorts }}
            - port: "{{ . }}"
              protocol: TCP
{{- end }}
    # THE MODEL GATEWAY AND THE TOOL SERVER (AIP-202): one rule per entry of
    # agentPlaneServices. Every pod of the Organization reaches them, the pods
    # of every namespace of its vCluster as well as its agent runtime on the
    # host. Only the pods behind each Service, only its port. All run in the
    # primary region behind a global Service, so the cluster label term keeps
    # Cilium from narrowing the selector to the local cluster. The
    # organization fence (org-fence.yaml) exempts exactly these pods from its
    # egress deny. AIP-171 adds the catalyst-api pod, which serves the signer
    # key set (GET /api/v1/auth/signers.jwks), on its whole API port 8080.
{{- range .AgentPlane }}
    - toEndpoints:
        - matchLabels:
            k8s:io.kubernetes.pod.namespace: {{ .Namespace }}
            k8s:{{ .LabelKey }}: {{ .LabelValue }}
          matchExpressions:
            - key: io.cilium.k8s.policy.cluster
              operator: Exists
      toPorts:
        - ports:
            - port: "{{ .Port }}"
              protocol: TCP
{{- end }}
    # THE NOTIFICATION SERVICE (SVC-612): a product of the Organization sends
    # its own notices with the token of its service account in this namespace.
    # Only the service's Pods, only its port, in the primary region behind a
    # global Service. It is no entry of agentPlaneServices on purpose: the
    # service checks a token at the API server of the host, which knows no
    # token of a vCluster, so the organization fence keeps denying the way to
    # the pods the vCluster syncs.
    - toEndpoints:
        - matchLabels:
            k8s:io.kubernetes.pod.namespace: notification
            k8s:app.kubernetes.io/name: notification
          matchExpressions:
            - key: io.cilium.k8s.policy.cluster
              operator: Exists
      toPorts:
        - ports:
            - port: "8080"
              protocol: TCP
`

// networkPolicyDoc is the apps-tree filename for the default-deny +
// same-Org-allow baseline. It lives under vcluster/apps/ so the funnel's
// apps-sync Kustomization reconciles it INTO the Org-vcluster (alongside the
// customer's app manifests); the syncer then reflects it to the host `<slug>`
// ns. It is NOT listed in the boundary kustomization (a different path).
const networkPolicyDoc = "networkpolicy.yaml"

// ciliumNetworkPolicyDoc is the host-apps-tree filename for the reserved-entity
// CNP companion (gateway ingress + apiserver egress). It lives under
// vcluster/host-apps/ — a SEPARATE tree from the syncer-reflected apps/ — because
// a CiliumNetworkPolicy CANNOT be applied into a vanilla vcluster apiserver (no
// cilium.io/v2 CRD → kustomize dry-run rejection wedges the whole tree, #4475 §1).
// The host-apps tree is ALWAYS applied host-side to the `<slug>` ns where Cilium
// enforces and the syncer reflects the Org's vcluster pods.
const ciliumNetworkPolicyDoc = "ciliumnetworkpolicy.yaml"

// ORGANIZATION FENCE (NET-170)
// ----------------------------
// Two host-side deny objects per Organization, next to the host-side policy
// above, in the host-apps tree. An Organization cannot change host-side
// objects, and in Cilium a deny rule wins over every allow rule, so a policy
// synced out of the vCluster cannot widen the fence.
//
// Both select only the pods the vCluster syncer wrote (label
// vcluster.loft.sh/managed-by, the label platform_scope.go uses for the same
// set) that are not session pods (label access.openova.io/session). The
// platform stack of the namespace (bp-keycloak, bp-agenity, oidc-gate) and
// vcluster-0 itself are not selected: they keep
// the policies of their charts.
//
//   - org-fence denies ingress from every namespace but the Organization's own
//     and flux-system, egress to every namespace but the Organization's own and
//     OrgFenceAllowNamespaces, and egress to the entities host and remote-node.
//     Its egress deny exempts the pods of agentPlaneServices (AIP-202): it
//     denies every other pod of their namespaces, one selector per namespace,
//     the namespace In it and the pod label of each of its entries NotIn that
//     entry's value, so a pod is denied when it is none of them (AIP-171).
//     An entry whose namespace OrgFenceAllowNamespaces names already opens
//     that namespace whole and renders no selector of its own.
//   - org-fence-api denies egress to the entity kube-apiserver.
//
// Each deny selector names the namespace key (an Exists or In term), so Cilium
// does not narrow the selector to this policy's own namespace; it carries the
// cluster label Exists term, which names the cluster key, so Cilium does not
// narrow it to the local cluster and the deny reaches the pods of the peer
// region; and with both a reserved identity, which has neither label, is never
// denied (precedent platform/postgres/chart/templates/dr-failback.yaml). The
// gateway reaches a pod as the entity ingress, which the fence does not deny.
// The fence denies no internet egress.

// agentPlaneService is a platform Service that every pod of an Organization
// reaches (AIP-202): the pods behind it, by their namespace and one label, and
// its port.
type agentPlaneService struct {
	Namespace, LabelKey, LabelValue string
	Port                            int
}

// agentPlaneServices are the host Services the vCluster mirrors besides
// keycloak (vclusterTemplate, AIP-170): the model gateway's proxy pods
// (platform/model-gateway, label catalyst.openova.io/model-plane) and the tool
// server's pods (kit slot 13d: release openova-mcp, which its Service selects
// by the label app.kubernetes.io/instance, in namespace catalyst-system;
// products/openova-mcp/chart/templates/_helpers.tpl, selectorLabels). The
// host-side policy opens each on its port; the
// organization fence exempts each from its egress deny. AIP-171 adds the
// catalyst-api pod, which serves the signer key set, by the label its Service
// selects (products/catalyst/chart/templates/api-service.yaml). It shares
// catalyst-system with the tool server, so fenceExemptions groups the entries
// by namespace and the fence holds the label term of each in one selector.
var agentPlaneServices = []agentPlaneService{
	{Namespace: "model-gateway", LabelKey: "catalyst.openova.io/model-plane", LabelValue: "gateway", Port: 8080},
	{Namespace: "catalyst-system", LabelKey: "app.kubernetes.io/instance", LabelValue: "openova-mcp", Port: 8080},
	{Namespace: "catalyst-system", LabelKey: "app.kubernetes.io/name", LabelValue: "catalyst-api", Port: 8080},
}

// agentRuntimeCaller is a workload outside the Organization that may call the
// API of its agent runtime install: the pods of Namespace with the label
// LabelKey LabelValue. Never a whole namespace.
type agentRuntimeCaller struct{ Namespace, LabelKey, LabelValue string }

// agentRuntimePlatformCallers are the callers the release of bp-kagent is
// given as its value callers (org_agent_runtime.go).
var agentRuntimePlatformCallers = []agentRuntimeCaller{
	{Namespace: "catalyst-system", LabelKey: "app.kubernetes.io/name", LabelValue: "catalyst-api"},
	{Namespace: "ops-records", LabelKey: "app.kubernetes.io/name", LabelValue: "ops-records"},
}

// agentRuntimeCallers are those and the Substrate's egress gateway, which
// carries the agents' own calls and which the chart admits by itself. The
// workers of every Organization run in the gateway's namespace, so the rule
// names the gateway, not the namespace. agentRuntimeAPIPort is the port of
// the install's API, from a2aURLTemplate of docs/ledger/plan/spikes/AIP-030.yaml.
var agentRuntimeCallers = append(append([]agentRuntimeCaller(nil), agentRuntimePlatformCallers...),
	agentRuntimeCaller{Namespace: agentSubstrateNamespace, LabelKey: "app", LabelValue: "atenet-egress"})

const agentRuntimeAPIPort = 8083

// fenceExemption is one namespace of fenceExemptions and its entries.
type fenceExemption struct {
	Namespace string
	Pods      []agentPlaneService
}

// fenceExemptions is the part of agentPlaneServices whose namespace the
// allow list of the fence does not name, grouped by namespace in order.
func fenceExemptions(allow []string) []fenceExemption {
	var out []fenceExemption
	for _, s := range agentPlaneServices {
		if i := slices.IndexFunc(out, func(e fenceExemption) bool { return e.Namespace == s.Namespace }); i >= 0 {
			out[i].Pods = append(out[i].Pods, s)
		} else if !slices.Contains(allow, s.Namespace) {
			out = append(out, fenceExemption{Namespace: s.Namespace, Pods: []agentPlaneService{s}})
		}
	}
	return out
}

// DefaultOrgFenceAllowNamespaces is the default of the controller flag
// --org-fence-allow-namespaces: the cluster resolver (kube-system) and the
// identity service that is synced into the vCluster (keycloak).
const DefaultOrgFenceAllowNamespaces = "kube-system,keycloak"

// ParseOrgFenceAllowNamespaces reads the value of the flag
// --org-fence-allow-namespaces: namespace names separated by commas. Spaces
// around a name are dropped and an empty entry is skipped. Every name must be
// a namespace name (an RFC 1123 label), and at least one must be given.
func ParseOrgFenceAllowNamespaces(value string) ([]string, error) {
	var out []string
	for _, part := range strings.Split(value, ",") {
		name := strings.TrimSpace(part)
		if name == "" {
			continue
		}
		if errs := validation.IsDNS1123Label(name); len(errs) > 0 {
			return nil, fmt.Errorf("org-fence-allow-namespaces: %q is not a namespace name: %s", name, strings.Join(errs, "; "))
		}
		out = append(out, name)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("org-fence-allow-namespaces: %q names no namespace", value)
	}
	return out, nil
}

// orgFenceDoc and orgFenceAPIDoc are the host-apps-tree filenames of the two
// fence objects; orgFenceAuthzDoc that of the exception for the authorization
// listener of the open-banking product (NET-171).
const (
	orgFenceDoc      = "org-fence.yaml"
	orgFenceAPIDoc   = "org-fence-api.yaml"
	orgFenceAuthzDoc = "org-fence-authz.yaml"
)

// The host-apps-tree filenames of the agent Pod's network (SEC-627).
const (
	agentPodFenceDoc         = "agent-pod-fence.yaml"
	agentPodWorkspaceDoc     = "agent-pod-workspace.yaml"
	agentPodModelProviderDoc = "agent-pod-model-provider.yaml"
)

// AgentWorkspaceName is the app.kubernetes.io/name label of the agent
// workspace's Pod, which is the name of its chart, and AgentWorkspacePort the
// port it serves agent Pods on (service.mcpPort): products/agenity/chart. An
// agent Pod and the spawner (agentSpawnerComponent) come from the same product
// and wear the same name; the workspace's Pod carries no component label.
const (
	AgentWorkspaceName = "bp-agenity"
	AgentWorkspacePort = 9090

	agentSpawnerComponent = "agent-spawner"
)

// AuthzProductHost is the label of spec.tenantPublic.passthroughHosts that the
// open-banking product's install writes for the Organization (NET-171): while
// the Organization declares it, the fence's exception org-fence-authz is
// rendered.
const AuthzProductHost = "fingate"

// DeclaresAuthzListener reports whether the Organization's passthrough hosts
// declare the open-banking product, whose authorization listener the
// exception admits the sign-in service to. It reads the declared state only:
// the policy itself selects the listener's pods, so it opens nothing while
// none runs.
func DeclaresAuthzListener(passthroughHosts []string) bool {
	for _, host := range passthroughHosts {
		if host == AuthzProductHost {
			return true
		}
	}
	return false
}

// RetiredHostAppsDocs names the host-apps documents an earlier render may have
// written and this one leaves out: the exception of an Organization that no
// longer declares the open-banking product (NET-171), and the model provider's
// rule of one that switched it off (SEC-627).
func RetiredHostAppsDocs(files map[string][]byte) (retired []string) {
	if _, ok := files[SharedHostAppsDir+"/"+orgFenceAuthzDoc]; !ok {
		retired = append(retired, orgFenceAuthzDoc)
	}
	if _, ok := files[SharedHostAppsDir+"/"+agentPodModelProviderDoc]; !ok {
		retired = append(retired, agentPodModelProviderDoc)
	}
	return retired
}

// MergeHostAppsIndexWithout merges the controller's rendered
// `vcluster/host-apps/kustomization.yaml` baseline into the existing (possibly
// funnel-merged) index, less the retired documents, which the union never
// prunes.
func MergeHostAppsIndexWithout(existing, rendered string, retired []string) (string, bool) {
	return mergeKustomizationResources(existing, rendered, retired)
}

const orgFenceTemplate = `apiVersion: cilium.io/v2
kind: CiliumNetworkPolicy
metadata:
  name: org-fence
  namespace: {{ .AppNamespace }}
  labels:
    openova.io/organization: {{ .Slug }}
    openova.io/managed-by: catalyst
    catalyst.openova.io/component: org-fence
spec:
  endpointSelector:
    matchExpressions:
      - key: vcluster.loft.sh/managed-by
        operator: Exists
      - key: access.openova.io/session
        operator: DoesNotExist
{{- if .AuthzListener }}
      - key: fingate.openova.io/listener
        operator: NotIn
        values:
          - "authz"
{{- end }}
  enableDefaultDeny:
    ingress: false
    egress: false
  ingressDeny:
    - fromEndpoints:
        - matchExpressions:
            - key: k8s:io.kubernetes.pod.namespace
              operator: Exists
            - key: io.cilium.k8s.policy.cluster
              operator: Exists
            - key: k8s:io.kubernetes.pod.namespace
              operator: NotIn
              values:
                - {{ .Slug | quote }}
                - "flux-system"
` + orgFenceEgressDeny

// orgFenceEgressDeny is the egress part of the fence, which org-fence and its
// exception org-fence-authz both carry.
const orgFenceEgressDeny = `  egressDeny:
    - toEndpoints:
        - matchExpressions:
            - key: k8s:io.kubernetes.pod.namespace
              operator: Exists
            - key: io.cilium.k8s.policy.cluster
              operator: Exists
            - key: k8s:io.kubernetes.pod.namespace
              operator: NotIn
              values:
                - {{ .Slug | quote }}
{{- range .OrgFenceAllowNamespaces }}
                - {{ . | quote }}
{{- end }}
{{- range .FenceExemptions }}
                - {{ .Namespace | quote }}
{{- end }}
{{- range .FenceExemptions }}
        - matchExpressions:
            - key: k8s:io.kubernetes.pod.namespace
              operator: In
              values:
                - {{ .Namespace | quote }}
            - key: io.cilium.k8s.policy.cluster
              operator: Exists
{{- range .Pods }}
            - key: k8s:{{ .LabelKey }}
              operator: NotIn
              values:
                - {{ .LabelValue | quote }}
{{- end }}
{{- end }}
    - toEntities:
        - host
        - remote-node
`

// orgFenceAuthzTemplate (NET-171) is the fence's exception for the
// authorization listener of the open-banking product: the pods synced out of
// the vCluster with the label fingate.openova.io/listener=authz, which org-fence
// leaves out of its selector while this object stands; while no such pod runs
// it admits nothing, so a label alone, in an Organization that does not
// declare the product, opens nothing. Keycloak's consent step
// asks the listener for the grant on 8081 (authz-url of
// platform/keycloak/extensions/fapi-consent; the listener of
// products/fingate/cmd/fingate-api), so it admits the namespace keycloak, of
// either region, on 8081/TCP and denies it every other port; every other
// namespace but the Organization's own and flux-system stays denied as by
// org-fence, and the egress is org-fence's. A deny wins over every allow, so the
// ingress allow is what the synced default-deny NetworkPolicy of the vCluster
// needs to let Keycloak in.
const orgFenceAuthzTemplate = `apiVersion: cilium.io/v2
kind: CiliumNetworkPolicy
metadata:
  name: org-fence-authz
  namespace: {{ .AppNamespace }}
  labels:
    openova.io/organization: {{ .Slug }}
    openova.io/managed-by: catalyst
    catalyst.openova.io/component: org-fence
spec:
  endpointSelector:
    matchExpressions:
      - key: vcluster.loft.sh/managed-by
        operator: Exists
      - key: access.openova.io/session
        operator: DoesNotExist
      - key: fingate.openova.io/listener
        operator: In
        values:
          - "authz"
  enableDefaultDeny:
    ingress: false
    egress: false
  ingress:
    - fromEndpoints:
        - matchLabels:
            k8s:io.kubernetes.pod.namespace: keycloak
          matchExpressions:
            - key: io.cilium.k8s.policy.cluster
              operator: Exists
      toPorts:
        - ports:
            - port: "8081"
              protocol: TCP
  ingressDeny:
    - fromEndpoints:
        - matchExpressions:
            - key: k8s:io.kubernetes.pod.namespace
              operator: Exists
            - key: io.cilium.k8s.policy.cluster
              operator: Exists
            - key: k8s:io.kubernetes.pod.namespace
              operator: NotIn
              values:
                - {{ .Slug | quote }}
                - "flux-system"
                - "keycloak"
    - fromEndpoints:
        - matchLabels:
            k8s:io.kubernetes.pod.namespace: keycloak
          matchExpressions:
            - key: io.cilium.k8s.policy.cluster
              operator: Exists
      toPorts:
        - ports:
            - port: "1"
              endPort: 8080
              protocol: ANY
            - port: "8082"
              endPort: 65535
              protocol: ANY
            - port: "8081"
              protocol: UDP
            - port: "8081"
              protocol: SCTP
` + orgFenceEgressDeny

const orgFenceAPITemplate = `apiVersion: cilium.io/v2
kind: CiliumNetworkPolicy
metadata:
  name: org-fence-api
  namespace: {{ .AppNamespace }}
  labels:
    openova.io/organization: {{ .Slug }}
    openova.io/managed-by: catalyst
    catalyst.openova.io/component: org-fence
spec:
  endpointSelector:
    matchExpressions:
      - key: vcluster.loft.sh/managed-by
        operator: Exists
      - key: access.openova.io/session
        operator: DoesNotExist
  enableDefaultDeny:
    ingress: false
    egress: false
  egressDeny:
    - toEntities:
        - kube-apiserver
`

// The agent Pod's network (SEC-627). An agent Pod
// (component label platformscope.AgentPod) runs beside the Organization's
// sign-in service, its databases and the control plane of its vCluster, and
// allow-gateway-and-apiserver opens the API server, the secret store, the
// model gateway, the tool server and every Pod of the namespace to every Pod
// of it. An allow closes nothing there, so agent-pod-fence carries denies, and
// a deny wins over every allow: every namespace but its own and kube-system;
// in kube-system every Pod but the cluster's DNS; in its own namespace every
// Pod but the agent workspace's, and of the workspace every port but
// AgentWorkspacePort; the API server, the gateway and the nodes. It opens no
// port itself. Left are the workspace's port and the cluster's DNS.
//
// The outside is closed because nothing allows it (enableDefaultDeny), not by
// a deny: a deny of world would also close the four names of
// agentPodModelProviderTemplate.
//
// The workspace's name alone does not make a Pod the workspace. A Pod synced
// out of the vCluster is the customer's to label, and an agent Pod and the
// spawner wear the product's name themselves: neither end of the dial takes
// one of them for the workspace.
//
// Known limits: the DNS answers questions about outside names, and Cilium's
// port rules do not cover an ICMP echo to the workspace's Pod.
const agentPodFenceTemplate = `apiVersion: cilium.io/v2
kind: CiliumNetworkPolicy
metadata:
  name: agent-pod-fence
  namespace: {{ .AppNamespace }}
  labels:
    openova.io/organization: {{ .Slug }}
    openova.io/managed-by: catalyst
    catalyst.openova.io/component: agent-pod-fence
spec:
  endpointSelector:
    matchLabels:
      app.kubernetes.io/component: {{ .AgentPodComponent }}
  enableDefaultDeny:
    ingress: true
    egress: true
  ingressDeny:
    - fromEndpoints:
        - matchExpressions:
            - key: k8s:io.kubernetes.pod.namespace
              operator: Exists
            - key: io.cilium.k8s.policy.cluster
              operator: Exists
    - fromEntities:
        - ingress
        - remote-node
  egress:
    - toEndpoints:
        - matchLabels:
            app.kubernetes.io/name: {{ .AgentWorkspaceName }}
      toPorts:
        - ports:
            - port: "{{ .AgentWorkspacePort }}"
              protocol: TCP
    - toEndpoints:
        - matchLabels:
            k8s:io.kubernetes.pod.namespace: kube-system
            k8s-app: kube-dns
      toPorts:
        - ports:
            - port: "53"
              protocol: UDP
            - port: "53"
              protocol: TCP
  egressDeny:
    - toEndpoints:
        - matchExpressions:
            - key: k8s:io.kubernetes.pod.namespace
              operator: Exists
            - key: io.cilium.k8s.policy.cluster
              operator: Exists
            - key: k8s:io.kubernetes.pod.namespace
              operator: NotIn
              values:
                - {{ .AgentNamespace | quote }}
                - "kube-system"
        - matchExpressions:
            - key: k8s:io.kubernetes.pod.namespace
              operator: In
              values:
                - "kube-system"
            - key: io.cilium.k8s.policy.cluster
              operator: Exists
            - key: k8s:k8s-app
              operator: NotIn
              values:
                - "kube-dns"
        - matchExpressions:
            - key: k8s:io.kubernetes.pod.namespace
              operator: In
              values:
                - {{ .AgentNamespace | quote }}
            - key: io.cilium.k8s.policy.cluster
              operator: Exists
            - key: k8s:app.kubernetes.io/name
              operator: NotIn
              values:
                - {{ .AgentWorkspaceName | quote }}
        - matchExpressions:
            - key: k8s:io.kubernetes.pod.namespace
              operator: In
              values:
                - {{ .AgentNamespace | quote }}
            - key: io.cilium.k8s.policy.cluster
              operator: Exists
            - key: k8s:vcluster.loft.sh/managed-by
              operator: Exists
        - matchExpressions:
            - key: k8s:io.kubernetes.pod.namespace
              operator: In
              values:
                - {{ .AgentNamespace | quote }}
            - key: io.cilium.k8s.policy.cluster
              operator: Exists
            - key: k8s:app.kubernetes.io/component
              operator: In
              values:
                - {{ .AgentPodComponent | quote }}
                - {{ .AgentSpawnerComponent | quote }}
    - toEndpoints:
        - matchExpressions:
            - key: k8s:io.kubernetes.pod.namespace
              operator: In
              values:
                - {{ .AgentNamespace | quote }}
            - key: io.cilium.k8s.policy.cluster
              operator: Exists
            - key: k8s:app.kubernetes.io/name
              operator: In
              values:
                - {{ .AgentWorkspaceName | quote }}
` + agentPodOtherPorts + `    - toEntities:
        - kube-apiserver
        - ingress
        - host
        - remote-node
`

// agentPodOtherPorts is every port of a Pod but AgentWorkspacePort/TCP, the
// deny both ends of the dial carry.
const agentPodOtherPorts = `      toPorts:
        - ports:
            - port: "1"
              endPort: {{ .AgentWorkspacePortBelow }}
              protocol: ANY
            - port: "{{ .AgentWorkspacePortAbove }}"
              endPort: 65535
              protocol: ANY
            - port: "{{ .AgentWorkspacePort }}"
              protocol: UDP
            - port: "{{ .AgentWorkspacePort }}"
              protocol: SCTP
`

// agentPodWorkspaceTemplate is the same dial at its other end: the agent
// workspace's Pod admits an agent Pod of its own namespace on
// AgentWorkspacePort only. An agent Pod of another namespace, and a Pod synced
// out of the vCluster that merely wears the label, are denied every port. It
// says nothing about any other caller.
const agentPodWorkspaceTemplate = `apiVersion: cilium.io/v2
kind: CiliumNetworkPolicy
metadata:
  name: agent-pod-workspace
  namespace: {{ .AppNamespace }}
  labels:
    openova.io/organization: {{ .Slug }}
    openova.io/managed-by: catalyst
    catalyst.openova.io/component: agent-pod-fence
spec:
  endpointSelector:
    matchLabels:
      app.kubernetes.io/name: {{ .AgentWorkspaceName }}
    matchExpressions:
      - key: vcluster.loft.sh/managed-by
        operator: DoesNotExist
      - key: app.kubernetes.io/component
        operator: NotIn
        values:
          - {{ .AgentPodComponent | quote }}
          - {{ .AgentSpawnerComponent | quote }}
  enableDefaultDeny:
    ingress: false
    egress: false
  ingress:
    - fromEndpoints:
        - matchLabels:
            app.kubernetes.io/component: {{ .AgentPodComponent }}
      toPorts:
        - ports:
            - port: "{{ .AgentWorkspacePort }}"
              protocol: TCP
  ingressDeny:
    - fromEndpoints:
        - matchExpressions:
            - key: k8s:io.kubernetes.pod.namespace
              operator: Exists
            - key: io.cilium.k8s.policy.cluster
              operator: Exists
            - key: k8s:io.kubernetes.pod.namespace
              operator: NotIn
              values:
                - {{ .AgentNamespace | quote }}
            - key: k8s:app.kubernetes.io/component
              operator: In
              values:
                - {{ .AgentPodComponent | quote }}
        - matchExpressions:
            - key: k8s:io.kubernetes.pod.namespace
              operator: Exists
            - key: io.cilium.k8s.policy.cluster
              operator: Exists
            - key: k8s:vcluster.loft.sh/managed-by
              operator: Exists
            - key: k8s:app.kubernetes.io/component
              operator: In
              values:
                - {{ .AgentPodComponent | quote }}
    - fromEndpoints:
        - matchExpressions:
            - key: k8s:io.kubernetes.pod.namespace
              operator: Exists
            - key: io.cilium.k8s.policy.cluster
              operator: Exists
            - key: k8s:app.kubernetes.io/component
              operator: In
              values:
                - {{ .AgentPodComponent | quote }}
` + agentPodOtherPorts

// agentPodModelProviderTemplate is rendered only while the Organization's
// spec.agentPodModelProvider is true (default off): an agent Pod reaches four
// names of the model provider on 443/TCP, by name, never by address range or
// wildcard. Cilium admits the addresses its DNS proxy saw answered for the
// names, hence the DNS rule, which opens nothing agent-pod-fence does not; so
// another site that shares an address with one of the four answers too. A Pod
// synced out of the vCluster that merely wears the label is not selected.
const agentPodModelProviderTemplate = `apiVersion: cilium.io/v2
kind: CiliumNetworkPolicy
metadata:
  name: agent-pod-model-provider
  namespace: {{ .AppNamespace }}
  labels:
    openova.io/organization: {{ .Slug }}
    openova.io/managed-by: catalyst
    catalyst.openova.io/component: agent-pod-fence
spec:
  endpointSelector:
    matchLabels:
      app.kubernetes.io/component: {{ .AgentPodComponent }}
    matchExpressions:
      - key: vcluster.loft.sh/managed-by
        operator: DoesNotExist
  egress:
    - toFQDNs:
        - matchName: api.anthropic.com
        - matchName: platform.claude.com
        - matchName: claude.ai
        - matchName: claude.com
      toPorts:
        - ports:
            - port: "443"
              protocol: TCP
    - toEndpoints:
        - matchLabels:
            k8s:io.kubernetes.pod.namespace: kube-system
            k8s-app: kube-dns
      toPorts:
        - ports:
            - port: "53"
              protocol: UDP
            - port: "53"
              protocol: TCP
          rules:
            dns:
              - matchPattern: "*"
`

const kustomizationTemplate = `apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
{{- range .KustomizeResources }}
  - {{ . }}
{{- end }}
`

// appsKustomizationTemplate is the kustomize index for the apps/ tree the
// per-Org apps Flux Kustomization reconciles (#4293 MAJOR-2). It lists ONLY the
// default-deny K8s NetworkPolicy baseline — a SYNCABLE object: the apps
// Kustomization carries spec.kubeConfig so this lands in the vcluster apiserver
// and the syncer reflects it to the host `<slug>` ns. The CNP is DELIBERATELY NOT here
// (#4475 §1): a CiliumNetworkPolicy cannot apply into the CRD-less vcluster
// apiserver — it lives in the host-apps/ tree instead. The funnel's app-install
// tree (a DIFFERENT repo) carries the customer's purchased Applications. Keeping
// an explicit index here makes `kustomize build ./vcluster/apps` deterministic.
// It ranges over renderView.AppsResources: networkpolicy.yaml plus
// namespace.yaml (#4991 — the kubeConfig-targeted apps Kustomization applies
// INTO the Org vcluster with targetNamespace=<slug>, but NOTHING else creates
// that namespace INSIDE the vcluster, so Flux failed `namespaces "<slug>" not
// found` and the customer's app never deployed).
const appsKustomizationTemplate = `apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
{{- range .AppsResources }}
  - {{ . }}
{{- end }}
`

// hostAppsKustomizationTemplate is the kustomize index for the host-apps/ tree —
// the per-Org HOST-applied apps Flux Kustomization (catalyst-tenant-<slug>-host-apps,
// per_org_flux.go) reconciles it ALWAYS host-side (never via kubeConfig). It
// carries the reserved-entity CiliumNetworkPolicy, which cannot apply into a
// vanilla vcluster apiserver (no cilium.io/v2 CRD, #4475 §1) and is not a
// syncable workload object, AND (#4991) the per-Org provisioning-tenant RBAC the
// org-services/provisioning SA needs to read the kubeconfig Secret +
// bounce vcluster-0 during DNS recovery. Both apply to the host `<slug>` ns.
// Ranges over renderView.HostAppsResources so the index stays deterministic.
const hostAppsKustomizationTemplate = `apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
{{- range .HostAppsResources }}
  - {{ . }}
{{- end }}
`

// provisioningRBACDoc is the host-apps-tree filename for the per-Org
// provisioning-tenant Role + RoleBinding (#4991).
const provisioningRBACDoc = "provisioning-rbac.yaml"

// appsNamespaceDoc is the apps-tree filename for the vcluster-internal target
// Namespace (#4991, vcluster tier only).
const appsNamespaceDoc = "namespace.yaml"

// provisioningRBACTemplate grants the org-services/provisioning ServiceAccount
// the minimum namespaced permissions it needs inside the Org `<slug>` ns during
// provisioning + teardown (#4991). Root cause it fixes: on a Sovereign the
// funnel's GeneratePerOrgAppsTree DELIBERATELY drops the provisioning-rbac.yaml
// host-scaffolding file (it re-roots only the app workloads into vcluster/apps/),
// and the org-controller emitted NO provisioning Role either — so
// `provisioning` had NO delete-pods rights in `<slug>`, and the funnel's former
// kubeconfig copy 403'd on its Secret writes, which was FATAL (failProvision)
// (#4964 added the verbs to the funnel's own generateProvisioningTenantRBAC,
// but on a Sovereign that file is never committed — the Role must be delivered by
// the boundary owner instead). Emitted into vcluster/host-apps/ so it is ALWAYS
// applied host-side onto `<slug>` (never via kubeConfig) at Org-create — well
// before the funnel's vcluster step runs. Namespaced (Role, not ClusterRole) to
// preserve the deliberate per-Org write scoping (#75).
const provisioningRBACTemplate = `apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: provisioning-tenant
  namespace: {{ .Slug }}
  labels:
    openova.io/organization: {{ .Slug }}
    openova.io/managed-by: catalyst
rules:
  - apiGroups: ["helm.toolkit.fluxcd.io"]
    resources: ["helmreleases"]
    verbs: ["get", "list", "watch", "patch", "delete"]
  - apiGroups: ["kustomize.toolkit.fluxcd.io"]
    resources: ["kustomizations"]
    verbs: ["get", "list", "watch", "patch", "delete"]
  - apiGroups: [""]
    # The one Secret the funnel reads here: it waits, by get, until the
    # vCluster has written its kubeconfig (region_local.go, its only
    # producer). It writes no Secret through the API.
    resources: ["secrets"]
    resourceNames: ["tenant-{{ .Slug }}-kubeconfig"]
    verbs: ["get"]
  - apiGroups: [""]
    # delete: waitForVclusterDNSOrKick bounces vcluster-0 when the syncer's
    # initial DNS reconciliation doesn't publish kube-dns-x-kube-system-x-vcluster.
    resources: ["pods"]
    verbs: ["get", "list", "watch", "delete"]
  - apiGroups: [""]
    resources: ["services"]
    verbs: ["get", "list", "watch"]
  - apiGroups: ["apps"]
    resources: ["deployments"]
    verbs: ["get", "list", "watch"]
  - apiGroups: ["cert-manager.io"]
    resources: ["certificates", "certificaterequests"]
    verbs: ["get", "list", "watch", "patch"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: provisioning-tenant
  namespace: {{ .Slug }}
  labels:
    openova.io/organization: {{ .Slug }}
    openova.io/managed-by: catalyst
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: provisioning-tenant
subjects:
  - kind: ServiceAccount
    name: provisioning
    namespace: org-services
`

// esoStoresDoc is the host-apps-tree filename of the Organization namespace's
// External Secrets reader (SEC-205). It holds the same three objects the library
// chart secrets-lib renders for a platform namespace
// (platform/secrets-lib/chart/templates/_secret-stores.tpl), and one more store:
//
//   - ServiceAccount eso-reader, with no token mount. OpenBao role eso-ns binds
//     it in every namespace (platform/openbao/chart/templates/_config.tpl).
//   - SecretStore openbao: mount secret/, logged in as eso-reader through role
//     eso-ns, whose policy admits only keys under openova/apps/<namespace>/.
//     It dials Inputs.OpenBaoAddr, the address of the listener stage, and
//     trusts the listener CA through caProvider (SEC-330).
//   - ConfigMap openbao-listener-trust: the reflector's mirror of
//     openbao/openbao-listener-ca; its ca.crt is the CA the store reads. The
//     listener's issuer signs for the store's own namespace only, so the
//     Organization holds a copy of the public CA, never a certificate.
//   - SecretStore openbao-backup: mount mounted/ through the same login. The
//     policy lets it read <namespace>/backup/* alone, the keys of the buckets
//     that keep the backups of the Organization's databases; the database
//     operator takes a Secret reference only (docs/adr/0053).
//
// No other value of mounted/ is read through a store: a workload reads it as a
// file under its own service account, and a tier B value is written only by a
// birth Job, never by External Secrets (SEC-140 step 2). An Organization
// namespace never gets the cluster-wide store (ADR-0018 S10). The file is in
// the host-apps tree because all four objects belong in the host `<slug>`
// namespace, where External Secrets runs; inside the vCluster there is none.
const esoStoresDoc = "eso-stores.yaml"

const esoStoresTemplate = `apiVersion: v1
kind: ServiceAccount
metadata:
  name: eso-reader
  namespace: {{ .Slug }}
  labels:
    openova.io/organization: {{ .Slug }}
    openova.io/managed-by: catalyst
    app.kubernetes.io/component: eso-reader
automountServiceAccountToken: false
---
apiVersion: external-secrets.io/v1
kind: SecretStore
metadata:
  name: openbao
  namespace: {{ .Slug }}
  labels:
    openova.io/organization: {{ .Slug }}
    openova.io/managed-by: catalyst
spec:
  provider:
    vault:
      server: "{{ .OpenBaoAddr }}"
      caProvider:
        type: ConfigMap
        name: openbao-listener-trust
        key: ca.crt
      path: secret
      version: v2
      auth:
        kubernetes:
          mountPath: kubernetes
          role: eso-ns
          serviceAccountRef:
            name: eso-reader
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: openbao-listener-trust
  namespace: {{ .Slug }}
  labels:
    openova.io/organization: {{ .Slug }}
    openova.io/managed-by: catalyst
    app.kubernetes.io/component: openbao-listener-trust
  annotations:
    reflector.v1.k8s.emberstack.com/reflects: openbao/openbao-listener-ca
---
apiVersion: external-secrets.io/v1
kind: SecretStore
metadata:
  name: openbao-backup
  namespace: {{ .Slug }}
  labels:
    openova.io/organization: {{ .Slug }}
    openova.io/managed-by: catalyst
spec:
  provider:
    vault:
      server: "{{ .OpenBaoAddr }}"
      caProvider:
        type: ConfigMap
        name: openbao-listener-trust
        key: ca.crt
      path: mounted
      version: v2
      auth:
        kubernetes:
          mountPath: kubernetes
          role: eso-ns
          serviceAccountRef:
            name: eso-reader
`

// appsNamespaceTemplate creates the vcluster-INTERNAL target namespace for the
// vcluster tier (#4991). The apps Flux Kustomization applies via kubeConfig into
// the Org vcluster with targetNamespace=<slug>; Flux does NOT auto-create the
// target namespace, and nothing else did → `namespaces "<slug>" not found`.
// A Namespace object is cluster-scoped so Flux's targetNamespace rewrite leaves
// its name untouched, creating the virtual `<slug>` ns the workloads land in.
const appsNamespaceTemplate = `apiVersion: v1
kind: Namespace
metadata:
  name: {{ .Slug }}
  labels:
    openova.io/organization: {{ .Slug }}
    openova.io/managed-by: catalyst
    catalyst.openova.io/component: per-org-apps-target-ns
`

// The Organization intent path (CTL-122, contract C4). The Flux Kustomization
// catalyst-tenant-<slug>-intent (per_org_flux.go, home region only) applies
// the Org repo's IntentDir onto the `<slug>` namespace, impersonating the
// ServiceAccount IntentAccountPrefix+<slug> of the Flux namespace.
const (
	// IntentDir is the Org repo folder of authored intent; catalyst-api
	// writes its files with the gitwrite scope org-intent.
	IntentDir = "intent"
	// IntentAccountPrefix prefixes the slug in the name of the impersonated
	// account. The intent lock
	// (products/catalyst/chart/templates/intent-lock/policy.yaml) admits
	// every flux-system account with this prefix as a writer.
	IntentAccountPrefix = "org-intent-"
	// IntentRoleName names the Role and RoleBinding of intentRBACTemplate.
	IntentRoleName = "org-intent"
	// IntentRootName names the placeholder ConfigMap of intentKeepTemplate.
	IntentRootName = "org-intent-root"

	// intentRBACDoc is the vcluster-tree file of the Role and RoleBinding:
	// the boundary Kustomization applies it host-side, and the intent
	// Kustomization depends on that Kustomization.
	intentRBACDoc = "intent-rbac.yaml"
	// intentKeepDoc is the placeholder file of IntentDir: Flux fails on a
	// missing path, and Git keeps no empty folder.
	intentKeepDoc = ".keep.yaml"
)

// intentRBACTemplate is all the impersonated account may do: Applications
// in its own namespace, and the one ConfigMap IntentRootName. Kubernetes
// cannot limit create by resourceNames, so create on configmaps is a rule of
// its own and the other ConfigMap verbs carry the name. Every other kind in
// IntentDir is refused at apply.
const intentRBACTemplate = `apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: org-intent
  namespace: {{ .Slug }}
  labels:
    openova.io/organization: {{ .Slug }}
    openova.io/managed-by: catalyst
rules:
  - apiGroups: ["apps.openova.io"]
    resources: ["applications"]
    verbs: ["get", "list", "watch", "create", "update", "patch", "delete"]
  - apiGroups: [""]
    resources: ["configmaps"]
    verbs: ["create"]
  - apiGroups: [""]
    resources: ["configmaps"]
    resourceNames: ["org-intent-root"]
    verbs: ["get", "list", "watch", "update", "patch"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: org-intent
  namespace: {{ .Slug }}
  labels:
    openova.io/organization: {{ .Slug }}
    openova.io/managed-by: catalyst
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: org-intent
subjects:
  - kind: ServiceAccount
    name: org-intent-{{ .Slug }}
    namespace: flux-system
`

// intentKeepTemplate is the placeholder ConfigMap of IntentDir, with no data.
// The intent Kustomization's targetNamespace is `<slug>`, the namespace it
// names.
const intentKeepTemplate = `apiVersion: v1
kind: ConfigMap
metadata:
  name: org-intent-root
  namespace: {{ .Slug }}
  labels:
    app.kubernetes.io/managed-by: flux
    openova.io/organization: {{ .Slug }}
`

// renderView is the data the templates execute against: the flat Inputs plus
// the plan-derived fields (#4292). Embedding Inputs keeps every existing field
// reachable as `.Slug`, `.Tier`, … while the added fields surface the resolved
// quota + the apps-tree namespace the NetworkPolicy targets.
type renderView struct {
	Inputs
	// OpenBaoPorts is the ports the store serves at the listener stage
	// (storetls.ServedPorts), the namespace's egress to it.
	OpenBaoPorts []int
	// Quota is the resolved plan cap (planQuotaIn(.Offer, .PlanSlug)) — what the
	// customer purchased.
	Quota PlanQuota
	// Hard is the customer-scope plan-quota hard cap: the plan term plus the
	// vCluster's synced coredns, per resource (planQuotaHard, #7067).
	Hard quotaHard
	// ControlPlane is the vCluster control-plane shape the HelmRelease
	// template interpolates (vclusterControlPlane) — the same values Hard's
	// overhead was computed from.
	ControlPlane vclusterControlPlaneShape
	// PlanCapText / PlanGuaranteedText / OverheadText / PlatformStackText are
	// the human-readable terms of the split, stamped as annotations on the
	// ResourceQuota: the headline (limits), the guaranteed share (requests),
	// and the two overheads.
	PlanCapText        string
	PlanGuaranteedText string
	OverheadText       string
	PlatformStackText  string
	// OvercommitCPU / OvercommitMemory are the workbook ratios (headline over
	// guaranteed), stamped on the ResourceQuota and the LimitRange.
	OvercommitCPU    int
	OvercommitMemory int
	// Defaults are the LimitRange per-container defaults (limitRangeDefaults):
	// default limit = headline / 8, default request = that over the overcommit
	// ratio for fixed tiers; a small fixed floor for Flexi which has no
	// ceiling. Derived from the HEADLINE in both overage modes.
	Defaults containerShape
	// EffectiveOverageMode is the overage mode the quota was sized with —
	// "capped" or "grow" for a fixed tier, stamped as openova.io/overage-mode
	// on the ResourceQuota and the LimitRange; empty for Burstable plans,
	// which carry no quota and so no mode annotation.
	EffectiveOverageMode string
	// GrowCeilingText is the clamped grow ceiling ("cpu=8 memory=16Gi"),
	// stamped as openova.io/grow-ceiling; empty unless the mode is grow.
	GrowCeilingText string
	// StorageHard is the app-storage quota's requests.storage (quotaDiskFor);
	// GrowDiskText the same figure when it is the grow ceiling, else empty.
	StorageHard  string
	GrowDiskText string
	// PlanStorageHard is requests.storage of the host quota plan-storage and
	// PlanStorageText its terms (planStorageHard); empty where StorageHard is.
	PlanStorageHard string
	PlanStorageText string
	// PlanStorageQuotaName carries PlanStorageQuotaName into the template.
	PlanStorageQuotaName string
	// AppStorageQuotaName carries AppStorageQuotaName into the template.
	AppStorageQuotaName string
	// RetiredPlan is the slug the CR carried when EffectivePlan mapped it
	// (flexi), empty otherwise.
	RetiredPlan string
	// AppNamespace is the in-vcluster namespace the funnel installs the
	// customer's Applications into (= "apps", matching the provisioning
	// funnel's appNS). The default-deny + same-Org NetworkPolicy targets it
	// so the syncer reflects it to the host `<slug>` ns.
	AppNamespace string
	// KustomizeResources is the file list the boundary kustomization.yaml
	// references — namespace.yaml, limitrange.yaml and vcluster.yaml always;
	// resourcequota.yaml skipped for soft-cap Flexi.
	KustomizeResources []string
	// AppsResources is the file list vcluster/apps/kustomization.yaml references
	// (#4991) — networkpolicy.yaml plus namespace.yaml (the kubeConfig-targeted
	// apps Kustomization needs the target ns created INSIDE the vcluster).
	AppsResources []string
	// HostAppsResources is the file list vcluster/host-apps/kustomization.yaml
	// references (#4991) — ciliumnetworkpolicy.yaml, provisioning-rbac.yaml,
	// org-fence.yaml, org-fence-api.yaml and eso-stores.yaml, all applied
	// host-side onto `<slug>`.
	HostAppsResources []string
	// HomeHostAppsResources (CTL-208) is the home region's host-apps index
	// when the Organization carries the per-Organization substrate:
	// HostAppsResources plus bp-keycloak.yaml and certificate.yaml, and
	// bp-kagent.yaml when Inputs.AgentRuntime is set.
	HomeHostAppsResources []string
	// Tenant (CTL-208) is the per-Organization substrate's view; nil unless
	// Inputs.OrgTenant is set (org_tenant.go).
	Tenant *orgTenantView
	// Runtime is the agent runtime's release, nil unless
	// Inputs.AgentRuntime is set (org_agent_runtime.go).
	Runtime *agentRuntimeView
	// ResourceQuotaName / LimitRangeName carry BoundaryResourceQuotaName /
	// BoundaryLimitRangeName into the boundary templates so the rendered object
	// names and the controller's postcondition readback (#5395) cannot drift
	// apart — the constants are the single definition of both.
	ResourceQuotaName string
	LimitRangeName    string

	// #7067 — the platform admission scope (platform_scope.go).
	// PlatformHard is platform-quota's hard cap (platformQuotaHard);
	// VClusterPodText / TransientText / CoreDNSText the human-readable terms
	// stamped on the two quotas. PlatformPriorityClass / PlatformPriorityValue /
	// PlatformQuotaName / PlatformScopePolicy carry the exported names into the
	// templates; Scope the label selectors the Kyverno Policy matches on.
	PlatformHard          quotaHard
	VClusterPodText       string
	TransientText         string
	CoreDNSText           string
	PlatformPriorityClass string
	PlatformPriorityValue int
	PlatformQuotaName     string
	PlatformScopePolicy   string
	Scope                 platformScopeSelectors
	PlatformScopeReadRole string
	// CTL-826: the agent Pods' class, quota and ceiling (agent_ceiling.go).
	AgentPriorityClass string
	AgentPriorityValue int
	AgentQuotaName     string
	AgentCeiling       agentCeiling
	// CreditText states the classless platform credit on plan-quota.
	CreditText string
	// IncludedText states what plan-quota holds for the applications every
	// Organization is given (includedCreditFor).
	IncludedText string

	// AIP-202. AgentPlane is agentPlaneServices, which the host-side policy
	// opens; FenceExemptions the part the fence exempts (fenceExemptions);
	// AgentRuntimeCallers and AgentRuntimeAPIPort the callers rule of the
	// host-side policy.
	AgentPlane          []agentPlaneService
	FenceExemptions     []fenceExemption
	AgentRuntimeCallers []agentRuntimeCaller
	AgentRuntimeAPIPort int

	// NET-171. AuthzListener is Inputs.AuthzListener: the fence leaves the
	// authorization listener's pods to org-fence-authz.
	AuthzListener bool

	// SEC-627, the agent Pod's network. AgentPodModelProvider is
	// Inputs.AgentPodModelProvider. AgentNamespace is the host namespace the
	// agent Pods and the agent workspace run in, named here once for every
	// rule; the two neighbours of the workspace's port bound the ranges a
	// deny covers.
	AgentPodModelProvider   bool
	AgentNamespace          string
	AgentPodComponent       string
	AgentSpawnerComponent   string
	AgentWorkspaceName      string
	AgentWorkspacePort      int
	AgentWorkspacePortBelow int
	AgentWorkspacePortAbove int
}

// limitRangeDefaults derives the per-container defaults the LimitRange seeds
// into a container authored without resources, as one containerShape:
//
//   - default LIMIT   = the plan headline / 8 (so ~8 unspecified small
//     containers fit under the headline before any Application sets explicit
//     resources) — S 125m / 256Mi, M 250m / 512Mi, L 500m / 1Gi, XL 1 / 2Gi;
//   - default REQUEST = that limit over the overcommit ratio (CPU ÷ 6,
//     memory ÷ 3), rounded UP so limit/request never exceeds the ratio —
//     S 21m / 86Mi, M 42m / 171Mi, L 84m / 342Mi, XL 167m / 683Mi.
//
// The request:limit shape of a defaulted container therefore mirrors the
// plan's own guaranteed:headline shape. For Flexi (no ceiling) both are a
// small fixed floor. An unknown slug gets the numbers of the offer's smallest
// package, which planQuotaIn already resolved it to.
func limitRangeDefaults(q PlanQuota) containerShape {
	if q.Burstable {
		return containerShape{RequestsCPU: "100m", RequestsMemory: "128Mi", LimitsCPU: "100m", LimitsMemory: "128Mi"}
	}
	limCPU := mustQuantity(q.CPULimit)
	limMem := mustQuantity(q.MemLimit)
	// Headline / 8, in exact millicores and MiB (every headline is a whole
	// number of CPUs and a power-of-two GiB, so neither division truncates).
	defCPU := resource.NewMilliQuantity(limCPU.MilliValue()/8, resource.DecimalSI)
	defMem := resource.NewQuantity(limMem.Value()/8, resource.BinarySI)
	return containerShape{
		RequestsCPU:    ceilDiv(defCPU.MilliValue(), planOvercommitCPU, "m"),
		RequestsMemory: ceilDiv(defMem.Value()/mi, planOvercommitMemory, "Mi"),
		LimitsCPU:      defCPU.String(),
		LimitsMemory:   defMem.String(),
	}
}

// mi is one MiB in bytes, for memory arithmetic in whole MiB.
const mi = 1024 * 1024

// ceilDiv divides n by d rounding UP and renders it with the unit suffix the
// LimitRange carries ("m" millicores, "Mi" MiB). Rounding up is load-bearing:
// a request rounded down would put the container's limit/request ratio a
// hair ABOVE the overcommit ratio the LimitRange annotations state.
func ceilDiv(n, d int64, unit string) string {
	return fmt.Sprintf("%d%s", (n+d-1)/d, unit)
}

// defaultVClusterImageRegistry is the registry host of a render that names
// none, the one the controller's environment defaults to.
const defaultVClusterImageRegistry = "harbor.openova.io"

// Render returns the rendered (path, bytes) tuples the controller
// writes into the per-Org Gitea repo.
//
// The rendered set is the SAME for every Organization; only the plan-sized
// numbers differ (Workstream B #4292 sizing; one boundary primitive per the
// founder's 2026-09-10 direction — see the note after planQuotaIn):
//   - vcluster.yaml is the dedicated Org vCluster HelmRelease, emitted for
//     EVERY plan slug. It deploys into the host `<slug>` ns, so the plan cap
//     below applies to it exactly as it applies to the Org's own pods.
//   - resourcequota.yaml + limitrange.yaml cap the host ns at the purchased
//     plan PLUS the vCluster control-plane overhead PLUS the per-Organization
//     platform-stack overhead that share the namespace
//     (vclusterControlPlaneOverhead, platformStack; skipped ResourceQuota for
//     soft-cap Flexi; LimitRange always, its per-container defaults plan-only).
//   - apps/networkpolicy.yaml seeds the default-deny + same-Org-allow baseline
//     the syncer reflects to the host (sync.toHost.networkPolicies.enabled).
//   - host-apps/ciliumnetworkpolicy.yaml is the MANDATORY companion that admits
//     the Cilium Gateway `ingress` entity (else the Org's app behind its
//     HTTPRoute 503s) + egress to the `kube-apiserver` entity (else in-vcluster
//     pods can't reach the cluster API) — reserved entities no K8s NetworkPolicy
//     can match. It lives in a SEPARATE host-applied tree (#4475 §1): a
//     CiliumNetworkPolicy cannot be applied into the CRD-less vcluster apiserver.
//   - host-apps/org-fence.yaml + host-apps/org-fence-api.yaml are the
//     Organization fence (NET-170, see orgFenceTemplate), in the same tree.
//   - host-apps/agenity-model-trial-fence.yaml is the fence of the model trial
//     (AIP-620, see modelTrialFenceTemplate), in the same tree.
//   - host-apps/eso-stores.yaml is the namespace's External Secrets reader:
//     ServiceAccount eso-reader and SecretStore openbao (SEC-205, see
//     esoStoresTemplate), in the same tree.
//   - vcluster/intent-rbac.yaml is the Role and RoleBinding of the intent
//     account, and intent/.keep.yaml the placeholder of the intent path
//     (CTL-122, see intentRBACTemplate and intentKeepTemplate).
func Render(in Inputs) (map[string][]byte, error) {
	if in.VClusterHelmRepoName == "" {
		in.VClusterHelmRepoName = "loft"
	}
	if in.VClusterHelmRepoNamespace == "" {
		in.VClusterHelmRepoNamespace = "vcluster-system"
	}
	if in.VClusterImageRegistry = strings.TrimSpace(in.VClusterImageRegistry); in.VClusterImageRegistry == "" {
		in.VClusterImageRegistry = defaultVClusterImageRegistry
	}
	if in.Tier == "" {
		in.Tier = "org"
	}
	if in.OrgKind != "internal" {
		in.OrgKind = "customer"
	}
	if in.ControllerServiceAccount == "" {
		in.ControllerServiceAccount = DefaultControllerServiceAccount
	}
	if in.ControllerNamespace == "" {
		in.ControllerNamespace = DefaultControllerNamespace
	}
	stage, addr, err := storetls.Listener(in.OpenBaoListenerStage, in.OpenBaoAddr)
	if err != nil {
		return nil, err
	}
	in.OpenBaoListenerStage, in.OpenBaoAddr = stage, addr
	openBaoPorts, err := storetls.ServedPorts(stage)
	if err != nil {
		return nil, err
	}
	if len(in.OrgFenceAllowNamespaces) == 0 {
		in.OrgFenceAllowNamespaces = strings.Split(DefaultOrgFenceAllowNamespaces, ",")
	}

	// Flexi retired (2026-10-10): render it as S in grow mode. A grow
	// Organization under a BSS spend-limit stop renders capped.
	slug, mode, retired := EffectivePlan(in.PlanSlug, in.OverageMode)
	in.PlanSlug, in.OverageMode = slug, mode
	quota := planQuotaIn(in.Offer, in.PlanSlug)
	// The plan label is stamped on the ResourceQuota, the LimitRange, the
	// platform quota and the app-storage quota: a slug that is not a label
	// value would be refused by the apiserver after the commit, so nothing is
	// rendered at all — also when the slug is a package the controller chose.
	if err := checkPlanLabels(in.PlanSlug, quota.Slug); err != nil {
		return nil, err
	}
	// A package whose grow block says allowed=false does not grow: it renders
	// capped, and a spend-limit stop has nothing to hold.
	if in.OverageMode == OverageModeGrow && !growAllowed(in.Offer, quota) {
		in.OverageMode = OverageModeCapped
	}
	if in.OverageMode != OverageModeGrow {
		in.OverageStoppedUntil = ""
	}
	if in.OverageStoppedUntil != "" {
		in.OverageMode = OverageModeCapped
	}
	view := renderView{
		AppStorageQuotaName: AppStorageQuotaName,
		Inputs:              in,

		PlanStorageQuotaName: PlanStorageQuotaName,

		OpenBaoPorts:      openBaoPorts,
		Quota:             quota,
		ControlPlane:      vclusterControlPlane,
		OverheadText:      vclusterControlPlaneOverhead.String(),
		OvercommitCPU:     planOvercommitCPU,
		OvercommitMemory:  planOvercommitMemory,
		Defaults:          limitRangeDefaults(quota),
		AppNamespace:      "apps",
		ResourceQuotaName: BoundaryResourceQuotaName,
		LimitRangeName:    BoundaryLimitRangeName,

		PlatformPriorityClass: OrgPlatformPriorityClassName,
		PlatformPriorityValue: orgPlatformPriorityValue,
		PlatformQuotaName:     PlatformResourceQuotaName,
		PlatformScopePolicy:   PlatformScopePolicyName,
		Scope:                 recognisedScope,
		PlatformScopeReadRole: PlatformScopeReadRoleName,
		CoreDNSText:           podOverheadText(corednsOverhead),
		VClusterPodText:       podOverheadText(vclusterPodOverhead),

		AgentPriorityClass: OrgAgentPriorityClassName,
		AgentPriorityValue: orgAgentPriorityValue,
		AgentQuotaName:     AgentResourceQuotaName,

		AgentPlane:          agentPlaneServices,
		FenceExemptions:     fenceExemptions(in.OrgFenceAllowNamespaces),
		AgentRuntimeCallers: agentRuntimeCallers,
		AgentRuntimeAPIPort: agentRuntimeAPIPort,

		AuthzListener: in.AuthzListener,

		AgentPodModelProvider:   in.AgentPodModelProvider,
		AgentNamespace:          in.Slug,
		AgentPodComponent:       platformscope.AgentPod,
		AgentSpawnerComponent:   agentSpawnerComponent,
		AgentWorkspaceName:      AgentWorkspaceName,
		AgentWorkspacePort:      AgentWorkspacePort,
		AgentWorkspacePortBelow: AgentWorkspacePort - 1,
		AgentWorkspacePortAbove: AgentWorkspacePort + 1,
	}
	if retired {
		view.RetiredPlan = RetiredPlanFlexi
	}
	// The hard cap = plan term + control-plane overhead + platform-stack
	// overhead, the plan term being the guaranteed share on requests and the
	// headline on limits. Only for hard-capped plans: Flexi has no plan figure
	// to add to (and renders no quota). The stack term is per plan because a
	// chart-unsized container takes this plan's LimitRange defaults.
	if PlanRendersResourceQuota(in.PlanSlug) {
		ps, th := presentPlatformOverhead(quota, in)
		// Overage mode. capped: the limits plan term is the headline — the
		// table's own strings, so the hard cap is byte-identical to the
		// render before the mode existed. grow: the limits plan term is the
		// grow ceiling (the package's grow block, else the offer's top
		// headline; never below the package headline — see growTops and
		// quotaLimitsFor). Either way the requests plan
		// term stays the guaranteed share (headline ÷ overcommit), and both
		// overheads are added exactly as before; the platform-stack term is
		// still sized from the HEADLINE (its chart-unsized containers take
		// the LimitRange defaults, which stay headline-derived in both
		// modes).
		//
		// Storage: none on THIS quota, which is scoped to pods. The
		// namespace's storage is counted by the unscoped plan-storage
		// (plan_storage.go) and an Application's claims by app-storage inside
		// the vCluster (appStorageQuotaTemplate), both from quotaDiskFor: the
		// package disk in capped, the disk ceiling in grow. Bandwidth renders
		// no cap; growCeiling.bandwidthMbps is BSS's.
		limCPU, limMem, grow := quotaLimitsFor(in.Offer, quota, in.OverageMode, in.GrowCeilingCPU, in.GrowCeilingMemory)
		limitsQuota := quota
		limitsQuota.CPULimit, limitsQuota.MemLimit = limCPU, limMem
		// #7067 — two scopes: the customer's plan-quota carries the plan
		// term + the synced coredns; platform-quota carries vcluster-0 + the
		// stack + the transient headroom (platform_scope.go).
		view.Hard, view.CreditText = planQuotaHardWithCredit(limitsQuota, in)
		view.IncludedText = includedCreditIn(quota, in.PairedRegions).String()
		view.PlatformHard = platformQuotaHardFor(quota, in)
		view.AgentCeiling = agentCeilingOf(quota)
		view.TransientText = overheadText(th)
		view.EffectiveOverageMode = OverageModeCapped
		if grow {
			view.EffectiveOverageMode = OverageModeGrow
			view.GrowCeilingText = fmt.Sprintf("cpu=%s memory=%s", limCPU, limMem)
		}
		view.PlanCapText = fmt.Sprintf("cpu=%s memory=%s", quota.CPULimit, quota.MemLimit)
		view.PlanGuaranteedText = fmt.Sprintf("cpu=%s memory=%s", quota.CPURequest, quota.MemRequest)
		view.PlatformStackText = ps.String()
		disk, growDisk := quotaDiskFor(in.Offer, quota, in.OverageMode, in.GrowCeilingDisk)
		view.StorageHard = disk
		if growDisk {
			view.GrowDiskText = disk
		}
		if disk != "" {
			view.PlanStorageHard, view.PlanStorageText = planStorageHard(disk, in)
		}
	}

	// Assemble the file set. The boundary host namespace, its plan-templated
	// quota/LimitRange and the vCluster HelmRelease always render; the
	// ResourceQuota only for hard-capped plans (Flexi is soft/on-demand).
	files := map[string]string{
		"vcluster/namespace.yaml":       namespaceTemplate,
		"vcluster/" + intentRBACDoc:     intentRBACTemplate,
		"vcluster/limitrange.yaml":      limitRangeTemplate,
		IntentDir + "/" + intentKeepDoc: intentKeepTemplate,
	}
	res := []string{"namespace.yaml", intentRBACDoc, "limitrange.yaml"}
	// PlanRendersResourceQuota is the exported form of this same gate — the
	// controller's postcondition verifier (#5395) calls it to decide whether a
	// quota-less boundary namespace is Flexi-by-design or a delivery gap, so the
	// decision MUST be made here through that one predicate.
	if PlanRendersResourceQuota(in.PlanSlug) {
		files["vcluster/resourcequota.yaml"] = resourceQuotaTemplate
		res = append(res, "resourcequota.yaml")
		// #7067 — the platform scope: its quota, the class it scopes on and
		// the Policy that stamps that class (platform_scope.go). Rendered
		// together with plan-quota: one without the others either admits the
		// stack unbounded or refuses it.
		files["vcluster/"+platformQuotaDoc] = platformQuotaTemplate
		files["vcluster/"+priorityClassDoc] = priorityClassTemplate
		files["vcluster/"+platformScopePolicyDoc] = platformScopePolicyTemplate
		files["vcluster/"+platformScopeRBACDoc] = platformScopeRBACTemplate
		res = append(res, platformQuotaDoc, priorityClassDoc, platformScopePolicyDoc, platformScopeRBACDoc)
		// CTL-826: the ceiling of the agent Pods inside plan-quota.
		files["vcluster/"+agentCeilingDoc] = agentCeilingTemplate
		res = append(res, agentCeilingDoc)
		if in.PairedRegions {
			files["vcluster/"+databasesRBACDoc] = databasesRBACTemplate
			res = append(res, databasesRBACDoc)
		}
	}
	if view.PlanStorageHard != "" {
		files["vcluster/"+planStorageQuotaDoc] = planStorageQuotaTemplate
		res = append(res, planStorageQuotaDoc)
	}
	files["vcluster/vcluster.yaml"] = vclusterTemplate
	res = append(res, "vcluster.yaml")
	// The default-deny + same-Org-allow baseline lives in the apps tree so
	// the syncer (sync.toHost.networkPolicies.enabled) reflects it to the
	// host `<slug>` ns. It is NOT listed in the boundary kustomization `res`
	// — it is a SEPARATE path under apps/ reconciled by its OWN per-Org Flux
	// Kustomization (catalyst-tenant-<slug>-apps, per_org_flux.go), which
	// carries spec.kubeConfig so the NP lands in the vcluster apiserver. #4293
	// MAJOR-2 closed the gap where this NP was committed to a path NO
	// Kustomization referenced (the boundary kustomization omits apps/, and
	// the funnel apps-sync reads a DIFFERENT repo) → intra-Org isolation
	// stayed inert.
	files["vcluster/apps/"+networkPolicyDoc] = networkPolicyTemplate
	// The reserved-entity CNP companion (gateway ingress + apiserver egress) lives
	// in a SEPARATE host-applied tree (#4475 §1). A CiliumNetworkPolicy CANNOT be
	// applied into the CRD-less vcluster apiserver — the kustomize-controller
	// dry-run rejects `cilium.io/v2` ("no matches for kind CiliumNetworkPolicy")
	// and WEDGES the whole kubeConfig-targeted apps Kustomization (taking the K8s
	// NPs and every day-2 Application install down). It is also NOT a syncable
	// workload object. So the org-controller's host-apps Flux Kustomization
	// (catalyst-tenant-<slug>-host-apps, per_org_flux.go) reconciles this tree
	// ALWAYS host-side onto the `<slug>` ns — where Cilium's CRD lives and where
	// the syncer reflects the Org's vcluster pods. Without the CNP the K8s
	// default-deny silently
	// 503s the Org's Application behind the Cilium Gateway and blocks egress to the
	// cluster API (neither reachable via any K8s NP selector).
	files["vcluster/host-apps/"+ciliumNetworkPolicyDoc] = ciliumNetworkPolicyTemplate
	// #4991 — the per-Org provisioning-tenant Role+RoleBinding, delivered by the
	// boundary owner into the ALWAYS-host-applied host-apps tree so the
	// org-services/provisioning SA can read the kubeconfig Secret +
	// bounce vcluster-0 in `<slug>` BEFORE the funnel's vcluster step needs
	// them; without it that step 403s and aborts the whole provision.
	files["vcluster/host-apps/"+provisioningRBACDoc] = provisioningRBACTemplate
	// NET-170 — the Organization fence (see orgFenceTemplate).
	files["vcluster/host-apps/"+orgFenceDoc] = orgFenceTemplate
	files["vcluster/host-apps/"+orgFenceAPIDoc] = orgFenceAPITemplate
	// SEC-627 — the agent Pod's network, both ends (see agentPodFenceTemplate).
	files["vcluster/host-apps/"+agentPodFenceDoc] = agentPodFenceTemplate
	files["vcluster/host-apps/"+agentPodWorkspaceDoc] = agentPodWorkspaceTemplate
	// AIP-620 — the fence of the model trial (see modelTrialFenceTemplate).
	files["vcluster/host-apps/"+modelTrialFenceDoc] = modelTrialFenceTemplate
	// SOV-689 — the way from the databases to their backups (see databaseArchiveTemplate).
	files["vcluster/host-apps/"+databaseArchiveDoc] = databaseArchiveTemplate
	// SEC-205 — the namespace's External Secrets reader (see esoStoresTemplate).
	files["vcluster/host-apps/"+esoStoresDoc] = esoStoresTemplate
	// #4991 — the kubeConfig-targeted apps Kustomization applies INTO the Org
	// vcluster with targetNamespace=<slug>; create that namespace INSIDE the
	// vcluster (nothing else does → `namespaces "<slug>" not found`).
	files["vcluster/apps/"+appsNamespaceDoc] = appsNamespaceTemplate
	appsResources := []string{networkPolicyDoc, appsNamespaceDoc}
	// The customer's application storage cap, applied INSIDE the vCluster
	// (appStorageQuotaTemplate) - only where the plan has a disk headline.
	if view.StorageHard != "" {
		files["vcluster/apps/"+appStorageQuotaDoc] = appStorageQuotaTemplate
		appsResources = append(appsResources, appStorageQuotaDoc)
	}
	// Explicit apps/kustomization.yaml so the per-Org apps Flux Kustomization's
	// `kustomize build ./vcluster/apps` enumerates the K8s NP + the in-vcluster
	// target namespace deterministically.
	view.AppsResources = sortedResources(appsResources)
	files["vcluster/apps/kustomization.yaml"] = appsKustomizationTemplate
	// Explicit host-apps/kustomization.yaml so the per-Org host-apps Flux
	// Kustomization's `kustomize build ./vcluster/host-apps` enumerates the CNP
	// + provisioning RBAC + the fence + the External Secrets reader
	// deterministically.
	hostAppsResources := []string{ciliumNetworkPolicyDoc, provisioningRBACDoc, orgFenceDoc, orgFenceAPIDoc, agentPodFenceDoc, agentPodWorkspaceDoc, modelTrialFenceDoc, databaseArchiveDoc, esoStoresDoc}
	// NET-171 — the fence's exception for the authorization listener of the
	// open-banking product, only in an Organization that declares the product
	// (orgFenceAuthzTemplate).
	if view.AuthzListener {
		files["vcluster/host-apps/"+orgFenceAuthzDoc] = orgFenceAuthzTemplate
		hostAppsResources = append(hostAppsResources, orgFenceAuthzDoc)
	}
	// SEC-627 — the four names of the model provider, only while the
	// Organization has them switched on (agentPodModelProviderTemplate).
	if view.AgentPodModelProvider {
		files["vcluster/host-apps/"+agentPodModelProviderDoc] = agentPodModelProviderTemplate
		hostAppsResources = append(hostAppsResources, agentPodModelProviderDoc)
	}
	view.HostAppsResources = sortedResources(hostAppsResources)
	files["vcluster/host-apps/kustomization.yaml"] = hostAppsKustomizationTemplate
	// ADR-0015 D1 (Refs #7067) — the controller-owned baseline copies the
	// non-home regions reconcile instead of the funnel-shared trees, and the
	// region-local kubeconfig producer (region_local.go).
	addRegionBaselineTrees(files)
	// CTL-208 — the per-Organization Keycloak and Certificate, home region
	// only: added after the baseline copy so no other region gets them.
	if err := addOrgTenant(files, &view, in); err != nil {
		return nil, err
	}
	// The Organization's agent runtime, home region only for the same reason.
	if err := addAgentRuntime(files, &view, in); err != nil {
		return nil, err
	}
	files["vcluster/"+kubeconfigMirrorDoc] = kubeconfigMirrorTemplate
	files["vcluster/"+controllerSecretsRBACDoc] = controllerReadsTemplate
	if view.ConsoleCertificate != "" {
		files["vcluster/"+controllerSecretsRBACDoc] += consoleCertificateRBACTemplate
	}
	res = append(res, kubeconfigMirrorDoc, controllerSecretsRBACDoc)

	// Stable order for the kustomization resource list (map iteration above
	// is randomized — keep the rendered kustomization byte-stable).
	view.KustomizeResources = sortedResources(res)
	files["vcluster/kustomization.yaml"] = kustomizationTemplate

	out := make(map[string][]byte, len(files))
	for path, raw := range files {
		t, err := template.New(path).Funcs(funcs()).Parse(raw)
		if err != nil {
			return nil, fmt.Errorf("template parse %s: %w", path, err)
		}
		var buf bytes.Buffer
		if err := t.Execute(&buf, view); err != nil {
			return nil, fmt.Errorf("template execute %s: %w", path, err)
		}
		out[path] = buf.Bytes()
	}
	return out, nil
}

// sortedResources returns a copy of res in a stable canonical order
// (namespace first, then alphabetical) so the kustomization.yaml is
// byte-stable across reconciles regardless of map iteration order.
func sortedResources(res []string) []string {
	out := make([]string, len(res))
	copy(out, res)
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && resourceLess(out[j], out[j-1]); j-- {
			out[j-1], out[j] = out[j], out[j-1]
		}
	}
	return out
}

// resourceLess keeps namespace.yaml first (it must apply before the
// namespaced quota/LimitRange/vcluster), then alphabetical.
func resourceLess(a, b string) bool {
	if a == "namespace.yaml" {
		return b != "namespace.yaml"
	}
	if b == "namespace.yaml" {
		return false
	}
	return a < b
}

func funcs() template.FuncMap {
	return template.FuncMap{
		"quote": func(s string) string { return fmt.Sprintf("%q", s) },
		// join renders a string list as a YAML flow sequence body.
		"join": func(ss []string) string { return strings.Join(ss, ", ") },
		// celList renders a string list as the body of a CEL list literal.
		"celList": func(ss []string) string { return "'" + strings.Join(ss, "', '") + "'" },
		// labelValue renders a label value that always decodes as a string.
		"labelValue": labelValue,
	}
}

// labelValue renders a label value as a YAML scalar that always decodes as a
// string. The plan slug comes from the offer and the CRD admits any
// `^[a-z0-9]([a-z0-9-]{0,29}[a-z0-9])?$`, so "100", "true" or "null" are legal
// slugs that a bare YAML scalar would read as a number, a bool or nothing — and
// the apiserver refuses a label that is not a string. A slug that starts with a
// letter, holds only [A-Za-z0-9._-] and is not a YAML 1.1 bool or null word
// stays bare, so every package slug of the default offer renders byte-identical.
// labelValue only quotes: checkPlanLabels is what refuses a value that is not a
// label value at all, before any template runs.
func labelValue(s string) string {
	if s == "" || isBareYAMLString(s) {
		return s
	}
	return strconv.Quote(s)
}

func isBareYAMLString(s string) bool {
	switch strings.ToLower(s) {
	case "y", "n", "yes", "no", "on", "off", "true", "false", "null":
		return false
	}
	if c := s[0]; (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '.' && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

// InvalidPlanLabelError is what Render returns, writing nothing, when a plan
// slug it would stamp as the openova.io/plan label is not a Kubernetes label
// value. The Organization's own slug is held to a label value by the CRD's
// pattern, but the offer's plan-sku rule still admits a trailing dash, so a
// package the controller chose itself — the offer's smallest for an
// Organization with an unknown or no plan, its top package for an internal one
// with none — can carry a slug such as "pro-". The controller turns this error
// into PlanKnown False, reason InvalidPlanSlug, and writes nothing to Git.
type InvalidPlanLabelError struct {
	Slug    string   // the slug that is not a label value
	Reasons []string // validation.IsValidLabelValue's own words
}

func (e *InvalidPlanLabelError) Error() string {
	return fmt.Sprintf("plan %q is not a valid label value: %s", e.Slug, strings.Join(e.Reasons, "; "))
}

// checkPlanLabels refuses the first slug that validation.IsValidLabelValue
// refuses. Render passes it every slug the boundary names: the label value
// (the effective plan) and the package the quota is sized as.
func checkPlanLabels(slugs ...string) error {
	for _, s := range slugs {
		if reasons := validation.IsValidLabelValue(s); len(reasons) > 0 {
			return &InvalidPlanLabelError{Slug: s, Reasons: reasons}
		}
	}
	return nil
}

// OwnersFromOrg extracts spec.owners[] for re-use by useraccess writers.
func OwnersFromOrg(o *orgapi.Organization) []orgapi.OrganizationOwner {
	if o == nil {
		return nil
	}
	out := make([]orgapi.OrganizationOwner, len(o.Spec.Owners))
	copy(out, o.Spec.Owners)
	return out
}

// PlanForOrganization is PlanForOrganizationIn under the default offer.
func PlanForOrganization(kind, planSlug string) string {
	return PlanForOrganizationIn(nil, kind, planSlug)
}

// PlanForOrganizationIn resolves the plan a boundary is sized at from the
// Organization's kind and purchased plan, read from the committed offer d
// (nil: the default offer). A customer Organization is sized at what it
// bought (an empty or unknown slug is sized as the offer's smallest package
// in planQuotaIn, so a customer is never uncapped). An INTERNAL Organization
// (the Sovereign's own, a department) buys nothing — it is not a customer and
// is not billed (chargeback two-layer model) — so with no plan it is sized at
// the offer's top package (topPackage) instead of the smallest one. Live on
// hw307 (2026-11-11): the Sovereign's own Organization fell to plan S (167m
// guaranteed), so one WordPress Pod starved its own database's initdb Job.
func PlanForOrganizationIn(d *offer.Document, kind, planSlug string) string {
	if strings.TrimSpace(planSlug) == "" && strings.EqualFold(strings.TrimSpace(kind), "internal") {
		return topPackage(offerOr(d)).Slug
	}
	return planSlug
}
