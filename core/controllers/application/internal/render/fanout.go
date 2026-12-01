// G117.6 — per-cluster HelmRelease fan-out.
//
// FanoutHRs turns one resolved (Application × Topology variant) pair
// into N HelmReleases — one per cluster in the variant's
// PlacementSpec.Clusters[]. Each HR carries:
//
//   - LabelRole = active | passive | singleton (per the variant's
//     PlacementSpec.Roles map; when the map is empty, defaults to
//     singleton for a 1-cluster variant and otherwise to the role the
//     DECLARED TOPOLOGY implies for that cluster — see roleFor)
//   - LabelRegion = the canonical region id (ADR-0015 D3) of the region
//     whose own Flux applies this HR
//   - LabelTopology = the resolved BCP topology choice
//   - LabelApp = the parent Application name (back-pointer for delete
//     + observability rollup)
//   - LabelCluster = the canonical cluster ID
//   - spec.kubeConfig.secretRef following the G92.1 pivot pattern
//     (PR #2674) so Flux helm-controller pivots into the per-cluster
//     vCluster apiserver
//   - spec.test {enable: true, ignoreFailures: true} so Flux runs the
//     chart's function test on every HR (SVC-140, ADR-0020)
//
// The output is the per-cluster `*unstructured.Unstructured` slice. ADR-0015
// D1: the reconciler never applies these itself — RegionFiles groups them by
// LabelRegion and the reconciler COMMITS one file per region to the Org repo
// (`regions/<region-id>/apps/<app>.yaml`), which that region's own Flux
// applies. Each HR carries the ADR-0015 D2 values contract
// `openova.topology: {mode, self, primary, peers}`.
//
// Refs #2745 (G117.6) + #2737 (G117 EPIC).

package render

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"

	"github.com/openova-io/openova/core/controllers/internal/clusterregistry"
	"github.com/openova-io/openova/core/controllers/pkg/endpoints"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	bpv1alpha1 "github.com/openova-io/openova/core/controllers/pkg/apis/blueprint/v1alpha1"
)

// HRName63 is the K8s DNS-1123 label cap that HelmRelease.metadata.name
// must respect. We compose `<app>-<cluster>` and truncate + hash-suffix
// when the combined length exceeds the cap.
const HRName63 = 63

// FanoutInputs carries everything FanoutHRs needs to produce per-cluster
// HelmReleases. Kept as a struct (rather than positional args) so the
// signature can grow without touching every caller — Wave-2 will likely
// add per-instance / per-Org realm knobs (G117.2 / G117.4 scope).
type FanoutInputs struct {
	// AppName — Application CR metadata.name. The per-cluster HR
	// name is composed as `<AppName>-<clusterShort>`; truncation
	// rules apply per HRName63.
	AppName string

	// Existing — NET-227. The names of the releases this Application
	// already has, per region id (the reconciler reads them from
	// status.perCluster[], where the reconcile that rendered them recorded
	// them). A release keeps the name it has (releaseNames); nil = every
	// leg is a first install and is named HRNameFor(AppName, cluster).
	Existing map[string][]string

	// AppNamespace — Application CR metadata.namespace. The
	// rendered HR's metadata.namespace defaults to this when
	// PlacementSpec doesn't override it via a cluster-specific
	// mapping. (Per the existing controller's vCluster-pivot logic
	// the host-side HR may live in a different namespace; that's
	// stamped by the caller via WriteNamespace.)
	AppNamespace string

	// Endpoints — the Application's resolved public endpoints, rendered
	// into every leg's `openova.endpoints` (ADR-0015 D2/D7).
	Endpoints []endpoints.Endpoint

	// Identity — the Organization's sign-in realm (ADR-0015 D2), rendered
	// into every leg's `openova.identity`. Nil when the platform does not know it.
	Identity *Identity

	// WriteNamespace — when non-empty, overrides AppNamespace on
	// the rendered HR's metadata.namespace. The G92.1 vCluster
	// pivot path (PR #2674) uses this to land each HR in the
	// vCluster's host-side namespace so Flux v2 helm-controller
	// resolves spec.kubeConfig.secretRef from the same namespace.
	WriteNamespace string

	// Topology — the resolved BCP topology key (returned by
	// ResolveTopology). Stamped on LabelTopology.
	Topology bpv1alpha1.BcpTopology

	// Variant — the resolved per-topology variant
	// (PlacementSpec + Replication + Switchover). Required —
	// FanoutHRs returns an error when nil or when its Placement is
	// nil / has zero clusters.
	Variant *bpv1alpha1.TopologyVariant

	// KubeConfigSecretFor — function returning the per-cluster
	// kubeConfig Secret name (Flux v2's
	// `spec.kubeConfig.secretRef.name`) of the TIER vCluster the leg
	// pivots into. The Secret is resolved in the region that applies the
	// HR (ADR-0015 D1) — never another region's cluster. When nil, or
	// when it resolves "", the renderer emits no `spec.kubeConfig` block
	// and the HR installs onto that region's host cluster. G92.1 seam.
	KubeConfigSecretFor func(cluster string) (secretName, secretNamespace string)

	// RegionFor — ADR-0015 D3. Maps a placement cluster ID to the
	// canonical region id (pkg/regions) whose own Flux applies that leg.
	// Required: FanoutHRs errors when nil or when it returns "" for any
	// cluster — a leg whose region is unknown is never rendered.
	RegionFor func(cluster string) string

	// KubeConfigSecretKey — the data key inside the kubeConfig
	// Secret (Flux v2 `spec.kubeConfig.secretRef.key`). The loft-sh
	// vcluster exportKubeConfig convention is "config" (matches the
	// hand-proven bootstrap-kit slots 22/23/24/35/19a and the
	// per-region render path, core/controllers/pkg/render
	// manifests.go). Empty = field omitted (Flux default key
	// lookup). #3373.
	KubeConfigSecretKey string

	// Chart + ChartVersion + SourceRefName + SourceRefKind +
	// SourceRefNamespace + Values — passed through verbatim to
	// every rendered HR's spec.chart + spec.values. The caller
	// (reconciler) flattens these from the Blueprint manifest +
	// Application parameters; this package is a pure renderer.
	Chart              string
	ChartVersion       string
	SourceRefName      string
	SourceRefKind      string
	SourceRefNamespace string
	Values             map[string]interface{}

	// IntervalSeconds — HR.spec.interval. 0 means leave unset
	// (helm-controller default ~10m applies).
	IntervalSeconds int

	// TimeoutSeconds — HR.spec.timeout, the deadline for a single Helm
	// install/upgrade operation. 0 means leave unset, which lands on
	// helm-controller's default of 5 MINUTES.
	//
	// #3988 (UAT row 222): 5 minutes is not enough for a per-Org
	// Application on a cold Sovereign. Measured on hw296 2026-08-14, ns
	// walkthree: `uat-agent-wp-rtz-a` (bp-wordpress-tenant@0.4.23)
	// lastDeployed 00:24:21Z, InstallFailed 00:29:21Z — exactly 300s —
	// with `context deadline exceeded`. The Org's pre-existing
	// `bp-wordpress-tenant`, installed by the platform's own per-Org stack
	// 173 minutes earlier with no agent involved, carried the identical
	// error, so this is the delivery path and not anything the caller did.
	//
	// Every OTHER HelmRelease writer in this repo already pins a real
	// timeout — core/controllers/organization/internal/gitops/manifests.go
	// (10m), core/services/provisioning/gitops/helmrelease_apps.go (15m),
	// products/catalyst/bootstrap/api/internal/handler/organization_gitops.go
	// (15m). Only the topology fan-out — the path a User's own
	// `create_application` lands on — inherited the 5m default.
	TimeoutSeconds int

	// InstallRetries / UpgradeRetries — HR.spec.{install,upgrade}.
	// remediation.retries. nil means OMIT the block, which lands on
	// helm-controller's default of 0.
	//
	// #3988: retries=0 is not "retry never", it is "STALL FOREVER". On the
	// first failed install Flux sets `Stalled=True reason=RetriesExceeded
	// "Failed to install after 1 attempt(s)"` and stops reconciling the
	// release entirely — a transient (cold image pull, a dependency not yet
	// Ready, an in-flight webhook) becomes permanent and the Application can
	// never self-heal. Observed verbatim on every failing HR in ns
	// walkthree on hw296. The same wound is already documented in-tree at
	// core/controllers/organization/internal/gitops/manifests.go:252.
	//
	// This is a SEPARATE defect from TimeoutSeconds and neither fix
	// subsumes the other: a longer timeout still stalls permanently on the
	// first failure, and retries alone would just re-hit the same 5m
	// deadline. Both are required.
	//
	// The legacy per-region generator (core/controllers/pkg/render/
	// manifests.go:415) already stamps `retries: 3` on install AND upgrade.
	// The fan-out path suppresses that generator (`fanoutOwnsInstall`) and
	// never carried the field over, so the two renderers for the same
	// concept silently disagreed. Defaulting to 3 makes them agree.
	InstallRetries *int
	UpgradeRetries *int

	// DisableWait — stamps `install.disableWait` + `upgrade.disableWait`.
	// Sourced from the Blueprint's `spec.manifests.helmRelease.disableWait`
	// (#4246), for charts whose workload Pod gates on a value written by one
	// of the chart's own post-install Helm hooks — with Flux's default
	// --wait those deadlock the install.
	//
	// #3988: the legacy per-region generator honours this
	// (core/controllers/pkg/render/manifests.go:412) but FanoutInputs had no
	// field for it, so on the fan-out path a Blueprint declaring
	// disableWait: true had it silently dropped. bp-agenity declares it
	// (live Blueprint CR on hw296: spec.manifests.helmRelease.disableWait =
	// true) — exactly the class of chart that then times out.
	DisableWait bool

	// OwnerLabels — extra labels merged onto every HR. The
	// reconciler typically passes org / env-type / app-uid here
	// for traceability + cascade-delete (matches
	// application_controller.go's commonLabels block).
	OwnerLabels map[string]string

	// DependsOnFor — #3370 backing-service wiring. When non-nil, the
	// renderer stamps Flux `spec.dependsOn` on each per-cluster HR
	// with the entries this function returns for that cluster. The
	// caller (reconciler) resolves the Application-level
	// `spec.dependsOn[]` refs to concrete HelmRelease names — a
	// bootstrap-owned backing instance resolves to its slot HR
	// (spec.helmRelease); a controller-managed one resolves to its
	// per-cluster `HRNameFor(<backing>, cluster)` HR. nil / empty =
	// no dependsOn block (legacy shape, byte-identical).
	DependsOnFor func(cluster string) []HRDependsOn
}

// HRDependsOn is one Flux HelmRelease spec.dependsOn entry (#3370).
type HRDependsOn struct {
	Name      string
	Namespace string
}

// FanoutHRs returns one `*unstructured.Unstructured` HelmRelease per
// cluster in the variant's PlacementSpec.Clusters[]. Order is stable:
// the input slice order. Role-stamping follows variant.Placement.Roles
// when set; falls back to RoleSingleton (single-cluster) or, for a
// multi-cluster variant with no Roles map, to the topology-derived role
// (roleFor).
//
// Errors:
//   - in.Variant == nil
//   - in.Variant.Placement == nil
//   - len(in.Variant.Placement.Clusters) == 0
//   - in.AppName == ""
//
// All other shapes (missing Roles map, missing KubeConfigSecretFor)
// are tolerated — the renderer picks safe defaults.
func FanoutHRs(in FanoutInputs) ([]*unstructured.Unstructured, error) {
	if in.AppName == "" {
		return nil, fmt.Errorf("fanout: AppName required")
	}
	if in.Variant == nil {
		return nil, fmt.Errorf("fanout: Variant required")
	}
	if in.Variant.Placement == nil {
		return nil, fmt.Errorf("fanout: Variant.Placement required")
	}
	clusters := in.Variant.Placement.Clusters
	if len(clusters) == 0 {
		return nil, fmt.Errorf("fanout: Variant.Placement.Clusters must be non-empty")
	}
	if in.RegionFor == nil {
		return nil, fmt.Errorf("fanout: RegionFor required (ADR-0015 D3 region registry)")
	}

	// Resolve every leg's region first: the D2 contract of each file names
	// the primary region and the peer regions, so it needs the whole set.
	legRegion := make(map[string]string, len(clusters))
	placementRegions := make([]string, 0, len(clusters))
	primary := ""
	for _, cluster := range clusters {
		region := in.RegionFor(cluster)
		if region == "" {
			return nil, fmt.Errorf("fanout: cluster %q does not map to a region of this Sovereign", cluster)
		}
		legRegion[cluster] = region
		if !containsString(placementRegions, region) {
			placementRegions = append(placementRegions, region)
		}
		if primary == "" {
			switch roleFor(cluster, in.Variant.Placement, in.Topology) {
			case RoleActive, RoleSingleton:
				primary = region
			}
		}
	}
	if primary == "" {
		primary = placementRegions[0]
	}

	names := releaseNames(in.AppName, clusters, legRegion, in.Existing)
	out := make([]*unstructured.Unstructured, 0, len(clusters))
	for _, cluster := range clusters {
		self := legRegion[cluster]
		contract := TopologyContract{
			Mode:         string(in.Topology),
			Self:         self,
			Primary:      primary,
			Peers:        peersOf(self, placementRegions),
			AppName:      in.AppName,
			AppNamespace: in.AppNamespace,
			Endpoints:    in.Endpoints,
			Identity:     in.Identity,
		}
		hr := renderOneHR(in, cluster, names[cluster], contract)
		out = append(out, hr)
	}
	return out, nil
}

// releaseNames names the release of every cluster of a fan-out (NET-227): a
// release keeps the name it HAS. When the Application already has a release
// in the region of a cluster (existing, the names it recorded per region),
// that name is kept; only a first install in a region is named
// HRNameFor(app, cluster), which is `<app>-rtz-<letter>` for a region letter.
//
// A recorded name is kept only when it is a name the fan-out gave a release
// of THIS Application in the letter of THIS cluster: HRNameFor(app, t) for t
// one of `rtz-<L>`, `mgmt-<L>` and `dmz-<L>` (clusterregistry.ReleaseTokens),
// the short form or the truncate-and-hash form alike. No other recorded name
// is adopted. When the region holds several such names (the old data named
// one region under three tiers), the cluster's own name wins if it is among
// them, then the `rtz-`, `mgmt-` and `dmz-` names in that order; the others
// are not rendered, so they leave the region file. A name is never given to
// two clusters, nor to a cluster whose own name is another cluster's.
func releaseNames(app string, clusters []string, legRegion map[string]string, existing map[string][]string) map[string]string {
	own := make(map[string]string, len(clusters))
	ownNames := make(map[string]int, len(clusters))
	for _, c := range clusters {
		own[c] = HRNameFor(app, c)
		ownNames[own[c]]++
	}
	recorded := func(c, name string) bool {
		return containsString(existing[legRegion[c]], name)
	}
	names := make(map[string]string, len(clusters))
	taken := map[string]bool{}
	for _, c := range clusters {
		if recorded(c, own[c]) {
			names[c] = own[c]
			taken[own[c]] = true
		}
	}
	for _, c := range clusters {
		if _, done := names[c]; done {
			continue
		}
		names[c] = own[c]
		tokens, ok := clusterregistry.ReleaseTokens(c)
		if !ok {
			continue
		}
		for _, t := range tokens {
			if n := HRNameFor(app, t); recorded(c, n) && !taken[n] && ownNames[n] == 0 {
				names[c] = n
				taken[n] = true
				break
			}
		}
	}
	return names
}

func containsString(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

func peersOf(self string, placement []string) []string {
	out := make([]string, 0, len(placement))
	for _, p := range placement {
		if p != self {
			out = append(out, p)
		}
	}
	return out
}

// renderOneHR produces a single HelmRelease (helm.toolkit.fluxcd.io/v2)
// for one (Application × cluster) pair, named name (releaseNames). Pure
// function.
func renderOneHR(in FanoutInputs, cluster, name string, contract TopologyContract) *unstructured.Unstructured {
	hr := &unstructured.Unstructured{}
	hr.SetAPIVersion("helm.toolkit.fluxcd.io/v2")
	hr.SetKind("HelmRelease")
	hr.SetName(name)
	if in.WriteNamespace != "" {
		hr.SetNamespace(in.WriteNamespace)
	} else {
		hr.SetNamespace(in.AppNamespace)
	}

	// #3375 DoD-2 — UNIFY the placement model. Before this, the fan-out
	// path rendered the passive HR BYTE-IDENTICAL to the active one
	// (differing only by the LabelRole label) while a SEPARATE,
	// parallel render path (placement.Resolve → render.mergeValues)
	// computed the `replicas:0` standby scale-down. Two divergent
	// manifest sets ran every reconcile (issue §3(b)). The standby
	// scale-down now lives HERE — the SOLE topology fan-out. The marker
	// `_openova_standby: true` is the canonical Openova standby signal
	// (docs/EPICS-1-6-unified-design.md §5) for operators that need a
	// boolean rather than an integer count (CNPG `replica.enabled`).
	//
	// #6268 — the scale-down is no longer UNCONDITIONAL. `replicas: 0`
	// is the COLD-standby semantic (rebuild-on-failover, active-passive);
	// applying it to a HOT standby contradicts the posture the operator
	// chose, because a hot standby is defined by streaming and a replica
	// with zero replicas cannot stream. ADR-0015 D1: every leg is applied
	// by its OWN region's Flux, so a standby always lands in its own
	// region and the posture alone decides hot vs cold.
	role := roleFor(cluster, in.Variant.Placement, in.Topology)

	// G92.1 #2674 kubeConfig pivot — Flux v2 helm-controller installs
	// INTO the tier vCluster whose kubeconfig is in the referenced Secret,
	// resolved in the region applying this HR. Empty ⇒ host install.
	secretName, secretNamespace := "", ""
	if in.KubeConfigSecretFor != nil {
		secretName, secretNamespace = in.KubeConfigSecretFor(cluster)
	}
	pivot := secretName != ""

	values := in.Values
	if role == RolePassive {
		values = withStandbyOverlay(values, standbyIsHot(in.Topology))
	}
	// ADR-0015 D2 — the one topology values contract, stated per region.
	values = WithTopologyContract(values, contract)

	// Labels — start from OwnerLabels, then overlay the
	// G117.6-mandated four (role, topology, app, cluster) so a
	// caller that accidentally seeds one of these in OwnerLabels
	// can't subvert the canonical contract.
	labels := map[string]string{}
	for k, v := range in.OwnerLabels {
		labels[k] = v
	}
	labels[LabelApp] = in.AppName
	labels[LabelTopology] = string(in.Topology)
	labels[LabelCluster] = cluster
	labels[LabelRole] = role
	labels[LabelRegion] = contract.Self
	hr.SetLabels(labels)

	// Spec.
	spec := map[string]interface{}{}

	// chart block.
	chartSpec := map[string]interface{}{
		"chart": in.Chart,
	}
	if in.ChartVersion != "" {
		chartSpec["version"] = in.ChartVersion
	}
	if in.SourceRefName != "" {
		ref := map[string]interface{}{
			"name": in.SourceRefName,
		}
		if in.SourceRefKind != "" {
			ref["kind"] = in.SourceRefKind
		}
		if in.SourceRefNamespace != "" {
			ref["namespace"] = in.SourceRefNamespace
		}
		chartSpec["sourceRef"] = ref
	}
	spec["chart"] = map[string]interface{}{
		"spec": chartSpec,
	}

	// Interval.
	if in.IntervalSeconds > 0 {
		spec["interval"] = fmt.Sprintf("%ds", in.IntervalSeconds)
	}

	// #3988 (UAT row 222) — install/upgrade deadline + remediation.
	// Without these the rendered HR inherits helm-controller's 5m timeout
	// AND retries=0, so the FIRST `context deadline exceeded` puts the
	// release in Stalled/RetriesExceeded permanently. See the field docs on
	// FanoutInputs for the live measurement that separates the two causes.
	if in.TimeoutSeconds > 0 {
		spec["timeout"] = fmt.Sprintf("%ds", in.TimeoutSeconds)
	}
	// `unstructured` only accepts int64 for integers — an `int` here panics
	// the DeepCopy the dynamic client performs on upsert.
	if install := remediationBlock(in.DisableWait, in.InstallRetries); len(install) > 0 {
		spec["install"] = install
	}
	if upgrade := remediationBlock(in.DisableWait, in.UpgradeRetries); len(upgrade) > 0 {
		spec["upgrade"] = upgrade
	}

	// SVC-140 (ADR-0020) — the test stanza of the kit slots
	// (clusters/_template/bootstrap-kit) on
	// every HelmRelease rendered for an Application, whatever its role or
	// input: Flux runs the chart's helm test hooks after each install and
	// upgrade, and ignoreFailures keeps a failed test from changing the
	// release's Ready condition or triggering remediation. The result is
	// read from status.history[0].testHooks.
	spec["test"] = map[string]interface{}{
		"enable":         true,
		"ignoreFailures": true,
	}

	// Values — `values` is `in.Values` for active/singleton, or the
	// standby-overlaid copy for a passive cluster (#3375 DoD-2).
	if len(values) > 0 {
		spec["values"] = values
	}

	// #3370 — Flux dependsOn wiring to the backing instance(s). The
	// edge points at the BACKING APPLICATION's HelmRelease (resolved
	// per-cluster by the caller), never at an operator chart — a
	// consumer depends on `shared-pg`, not on bp-cnpg.
	if in.DependsOnFor != nil {
		if deps := in.DependsOnFor(cluster); len(deps) > 0 {
			arr := make([]interface{}, 0, len(deps))
			for _, d := range deps {
				if d.Name == "" {
					continue
				}
				m := map[string]interface{}{"name": d.Name}
				if d.Namespace != "" {
					m["namespace"] = d.Namespace
				}
				arr = append(arr, m)
			}
			if len(arr) > 0 {
				spec["dependsOn"] = arr
			}
		}
	}

	// Emit the kubeConfig block for a leg that pivots into a tier vCluster.
	if pivot {
		secretRef := map[string]interface{}{
			"name": secretName,
		}
		// #3373: stamp the Secret data key when the caller
		// declares it (vcluster exportKubeConfig convention is
		// "config"; without the key Flux looks up its default
		// key and the pivot silently fails against vc-* Secrets).
		if in.KubeConfigSecretKey != "" {
			secretRef["key"] = in.KubeConfigSecretKey
		}
		kc := map[string]interface{}{
			"secretRef": secretRef,
		}
		// Flux v2 SecretReference contract: namespace is implied
		// from the HR's own namespace. We DO NOT stamp the
		// namespace into the secretRef block (Flux rejects the
		// nested field). The caller is responsible for setting
		// WriteNamespace = secretNamespace.
		_ = secretNamespace
		spec["kubeConfig"] = kc
	}

	hr.Object["spec"] = spec

	// Bare creationTimestamp suppression — unstructured.SetLabels
	// already touches metadata; we leave the rest of the metadata as
	// the dynamic client + the API server fill in.
	_ = metav1.ObjectMeta{}

	return hr
}

// remediationBlock builds one `spec.install` / `spec.upgrade` map. Returns
// an EMPTY map when neither knob is set, so the caller can omit the field
// entirely and a caller that passes nothing gets no install/upgrade block,
// as before #3988.
func remediationBlock(disableWait bool, retries *int) map[string]interface{} {
	block := map[string]interface{}{}
	if disableWait {
		block["disableWait"] = true
	}
	if retries != nil {
		// int64: `unstructured` rejects a bare int at DeepCopy time.
		block["remediation"] = map[string]interface{}{
			"retries": int64(*retries),
		}
	}
	return block
}

// HRNameFor composes the per-cluster HR name. K8s DNS-1123 caps names
// at 63 chars; we truncate the combined `<app>-<token>` to 57 chars
// and append a 5-char hash suffix when the combined would overflow,
// matching the brief's "`<app-name>-<cluster-short>` (≤ 63 chars;
// truncate + 5-char suffix hash on overflow)" spec.
//
// The token is clusterregistry.ReleaseToken(cluster): a bare region (`A`,
// the identifier form since NET-227) gets the prefix `rtz-` back, the name
// every release derived from a controller-written identifier has carried
// (`<app>-rtz-a`), and the old prefixed form of a stored object (`rtz-A`,
// `mgmt-A`) or any other cluster name is used as given. This is the name of
// a FIRST install: a release that already exists keeps the name it has
// (releaseNames), so stripping the prefix from the Blueprint data renames no
// release (a renamed release would uninstall the Application and install it
// afresh).
//
// The hash is sha256(app+"\x00"+token) hex-encoded first 5 chars —
// cheap, stable across reconciles, and collision-resistant within a
// single Sovereign.
func HRNameFor(app, cluster string) string {
	token := clusterregistry.ReleaseToken(cluster)
	// HelmRelease names are k8s object names → must be RFC-1123 DNS
	// labels: lowercase only. The token can carry an uppercase region
	// marker ("rtz-A"), which would render an invalid name like
	// `agenity-rtz-A`. Lowercase the composed name (#4079). Labels
	// keep their original case (label values permit uppercase); only
	// the object NAME is constrained.
	combined := strings.ToLower(fmt.Sprintf("%s-%s", app, token))
	if len(combined) <= HRName63 {
		return combined
	}
	h := sha256.Sum256([]byte(app + "\x00" + token))
	suffix := hex.EncodeToString(h[:])[:5]
	// Reserve 6 chars for "-" + 5-hash; truncate combined to 57.
	maxBody := HRName63 - 6
	if maxBody < 1 {
		// Pathological — should never happen at HRName63=63.
		maxBody = 1
	}
	truncated := combined[:maxBody]
	truncated = strings.TrimRight(truncated, "-")
	return fmt.Sprintf("%s-%s", truncated, suffix)
}

// StandbyMarker is the canonical top-level Openova standby signal
// (docs/EPICS-1-6-unified-design.md §5). Charts whose standby semantic is
// a boolean rather than a `replicas` integer (CNPG `replica.enabled`,
// Cassandra, …) read this marker. Stable contract — mirrored from
// core/controllers/pkg/render.mergeValues so the SOLE topology fan-out
// emits the SAME standby shape the now-removed parallel path did.
const StandbyMarker = "_openova_standby"

// withStandbyOverlay returns a COPY of `user` with the standby overlay
// applied. #3375 DoD-2 — this is the placement.go `Standby` semantic,
// relocated into the topology fan-out so the fanned-out passive HR is
// not byte-identical to the active HR. The input map is NEVER mutated
// (it is the Blueprint-derived shared `in.Values`); a shallow copy is
// sufficient because we only set top-level keys.
//
// Both standby kinds carry `_openova_standby: true` — the marker says
// "this leg is the standby", which is true of a hot standby and a cold
// one alike, and charts whose standby semantic is a boolean rather than
// an integer count (CNPG `replica.enabled`) key off exactly that.
//
// They differ in ONE key. A COLD standby is additionally pinned to
// `replicas: 0`: it runs no process and is rebuilt from the bucket on
// failover, so a chart keying off `.Values.replicas` must not start it.
// A HOT standby is left at the declared replica count, because a hot
// standby is DEFINED by streaming from the primary and a workload scaled
// to zero cannot stream. Zeroing it produced an active-hot-standby
// Application whose standby was, in fact, cold — the posture the
// operator picked in the Catalog and the posture the platform ran
// disagreed, silently, with `status.phase: Ready` over the top (#6268).
func withStandbyOverlay(user map[string]interface{}, hot bool) map[string]interface{} {
	out := make(map[string]interface{}, len(user)+2)
	for k, v := range user {
		out[k] = v
	}
	if !hot {
		// int64 (NOT a bare Go int): the rendered HR is an
		// unstructured.Unstructured that gets DeepCopy'd on the
		// dynamic-client write path. k8s.io/apimachinery's
		// DeepCopyJSONValue only accepts JSON-compatible scalars
		// (int64/float64/string/bool) and panics on a bare `int`
		// ("cannot deep copy int"). The text/template per-region path
		// can use a plain int because it serialises to YAML, but this
		// path must stay JSON-deep-copyable.
		out["replicas"] = int64(0)
	}
	out[StandbyMarker] = true
	return out
}

// standbyIsHot reports whether a passive leg boots HOT (a live, streaming
// replica) rather than COLD (`replicas: 0`, rebuilt on failover).
// `active-hot-standby` is the only posture whose standby streams. Since
// ADR-0015 D1 a standby leg is always applied by its own region's Flux, so
// the former "undelivered ⇒ stay cold" guard (a standby that silently
// installed beside its primary) has no case left to guard.
func standbyIsHot(topology bpv1alpha1.BcpTopology) bool {
	return topology == bpv1alpha1.BcpActiveHotStandby
}

// roleFor picks the per-cluster role from the variant's Roles map,
// falling back to RoleSingleton (single-cluster variant) or, for a
// multi-cluster variant with no usable Roles entry, to the role the
// DECLARED TOPOLOGY implies for that cluster.
//
// The declared roles always win. The fallbacks are NOT a substitute for
// a well-formed Blueprint — the admission webhook enforces that an
// active-hot-standby variant declares roles for every cluster in
// Placement.Clusters — they exist so a singleton variant (which needs no
// roles map) doesn't crash the controller and a legacy / multi-cluster
// Blueprint missing roles still renders a coherent placement.
//
// #6268 — that last clause is the change. The previous fallback returned
// RolePassive for EVERY cluster of a multi-cluster variant with no roles
// map, on the reasoning that "everything passive" is conservative and
// would look obviously wrong in the console. It is not conservative and
// it does not look wrong: passive is the role that triggers the standby
// overlay, so an active-hot-standby Application whose Blueprint omitted
// the map rendered TWO standbys and NO primary — an app with nothing
// serving, reported with a per-cluster status that reads as a normal
// multi-region rollout. A fallback that can produce a placement with no
// active member is not a safe default; it is a different failure.
//
// The topology already states the answer, so the fallback reads it
// instead of guessing:
//
//	active-active           → every cluster active (no standby exists)
//	active-hot-standby      → first declared cluster active, rest passive
//	active-passive          → first declared cluster active, rest passive
//	singleton / unset       → passive (unchanged; a multi-cluster
//	                          singleton is malformed and the caller's
//	                          topology resolution is the thing to fix)
//
// "First declared cluster is the primary" is the same convention the
// Blueprint catalog already authors to (bp-postgres declares
// `clusters: [A, B]` with `roles: {A: active, B: passive}`), so the
// derived answer agrees with the declared one
// wherever both exist.
func roleFor(cluster string, p *bpv1alpha1.PlacementSpec, topology bpv1alpha1.BcpTopology) string {
	if p == nil {
		return RoleSingleton
	}
	if p.Roles != nil {
		if role, ok := p.Roles[cluster]; ok && role != "" {
			return role
		}
	}
	// No explicit role for this cluster.
	if len(p.Clusters) == 1 {
		return RoleSingleton
	}
	switch topology {
	case bpv1alpha1.BcpActiveActive:
		return RoleActive
	case bpv1alpha1.BcpActiveHotStandby, bpv1alpha1.BcpActivePassive:
		if len(p.Clusters) > 0 && p.Clusters[0] == cluster {
			return RoleActive
		}
		return RolePassive
	}
	return RolePassive
}

// SortHRsForReconcile orders a fan-out slice so active HRs come
// first, then passive, then singleton. The reconciler applies HRs in
// this order so the active replica becomes Ready before the passive
// boots (avoids the cnpg-pair race where the passive replica boots
// before the active primary has WAL streaming up — brief §4 "Honor
// reconcile order").
//
// Stable within each role bucket: preserves input order for callers
// that want deterministic per-cluster ordering (e.g. for byte-equal
// reconcile idempotency).
func SortHRsForReconcile(hrs []*unstructured.Unstructured) {
	sort.SliceStable(hrs, func(i, j int) bool {
		return roleSortRank(hrs[i]) < roleSortRank(hrs[j])
	})
}

// roleSortRank — active=0, passive=1, singleton=2, unknown=3. Lower
// reconciles first.
func roleSortRank(hr *unstructured.Unstructured) int {
	if hr == nil {
		return 3
	}
	labels := hr.GetLabels()
	switch labels[LabelRole] {
	case RoleActive:
		return 0
	case RolePassive:
		return 1
	case RoleSingleton:
		return 2
	default:
		return 3
	}
}

// PerClusterStatus is the typed shape FanoutHRs callers populate when
// they want to seed `Application.status.perCluster[]` per the brief.
// We intentionally don't bind this to a typed Application status
// struct here because the application-controller's status writer is
// already on the unstructured path; the typed view is most useful in
// tests + when catalyst-api reads the status back to serve
// GET /apps/{id}.
type PerClusterStatus struct {
	Cluster string `json:"cluster"`
	Role    string `json:"role"`
	HR      string `json:"hr"`
	Status  string `json:"status,omitempty"`

	// Region is the canonical region id whose own Flux applies this leg
	// (LabelRegion, ADR-0015 D3).
	Region string `json:"region,omitempty"`
}

// PerClusterStatusesFor returns a templated `perCluster` slice from a
// fan-out result, with empty `Status` fields the reconciler later
// fills in by observing each per-cluster HR's `status.conditions[
// type=Ready]`. Pure helper to keep the reconciler thin.
func PerClusterStatusesFor(hrs []*unstructured.Unstructured) []PerClusterStatus {
	out := make([]PerClusterStatus, 0, len(hrs))
	for _, hr := range hrs {
		labels := hr.GetLabels()
		out = append(out, PerClusterStatus{
			Cluster: labels[LabelCluster],
			Role:    labels[LabelRole],
			HR:      hr.GetName(),
			Region:  labels[LabelRegion],
		})
	}
	return out
}
