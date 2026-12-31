package openova

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"

	"github.com/openova-io/openova/products/chargeback/internal/adapter/openova/platformscope"
	"github.com/openova-io/openova/products/chargeback/internal/metrics"
	"github.com/openova-io/openova/products/chargeback/internal/store"
	"github.com/openova-io/openova/products/chargeback/internal/window"
)

// Platform SKUs (allocation-based, hourly — the request is the entitlement
// the plan quota enforces, so the request is what is billed). The names are
// the store's: the "Organization PAYG" rate card prices exactly these SKUs
// and units, and two spellings of them would be a flexi bill of zero.
const (
	SKUVCPU  = store.SKUVCPU
	UnitVCPU = store.UnitVCPU
	SKUMem   = store.SKUMem
	UnitMem  = store.UnitMem
	SKUPVC   = store.SKUPVC
	UnitPVC  = store.UnitPVC

	// orgLabel joins a host namespace to its Organization — the same key
	// the sovereign-admin dashboard's buildPodRows uses
	// (products/catalyst/bootstrap/api/internal/handler/dashboard.go).
	orgLabel       = "openova.io/organization"
	orgLabelLegacy = "catalyst.openova.io/organization"

	platformBackfill = 31 * 24 * time.Hour
	// maxPlatformTransitions bounds the size-change list one tracked pod or
	// PVC may accumulate, the way the cloud collector bounds its own
	// (huawei.maxTransitions). A pod flapping between two sizes must never
	// grow the collector's memory without limit; the oldest changes are the
	// ones already emitted, so they are the ones dropped.
	maxPlatformTransitions = 200
	// overheadTier marks a usage record as the Sovereign's own platform
	// footprint rather than tenant consumption (ADR-0014 D3 case 3, #6850).
	overheadTier = "platform-overhead"
	usageBatch   = 500
)

// ─── The vCluster control plane is not the customer's usage ─────────────────
//
// Every Organization's vCluster control plane runs in the Organization's own
// host namespace (#6902): the `vcluster-0` StatefulSet pod — labelled
// `app=vcluster` by the loft-sh chart, the same exact-value signal the
// sovereign-admin dashboard (dashboard.go vclustersFromRuntime) and the
// topology loader key on — its `data-vcluster-0` backing-store PVC (the
// StatefulSet controller stamps the selector labels `app`/`release` onto it),
// and the vCluster's own coredns, which the syncer mirrors down from the
// virtual `kube-system` carrying `vcluster.loft.sh/managed-by` plus
// `vcluster.loft.sh/namespace: kube-system`. The org-controller sizes the
// namespace ResourceQuota as plan + this control plane precisely so it never
// eats into what the customer bought (core/controllers/organization/internal/
// gitops/manifests.go, vclusterControlPlaneOverhead); the same split applies
// here. The control plane is overhead the Sovereign pays, not usage the
// customer bought, so it must not become `k8s.*` meter rows on the customer's
// source. Customer workloads synced from the vCluster carry the managed-by
// label too, but sit in the customer's own virtual namespace — never
// kube-system — and are metered as before.
//
// The Sovereign's own Organization (the platform-overhead line) is the one
// place these pods ARE counted: that line exists to reconcile back to the
// cloud total (#6850), and vCluster control planes are part of what the
// Sovereign pays for.
const (
	vclusterAppLabel            = "app"
	vclusterAppLabelValue       = "vcluster"
	vclusterManagedByLabel      = "vcluster.loft.sh/managed-by"
	vclusterNamespaceLabel      = "vcluster.loft.sh/namespace"
	vclusterObjectNamespaceAnno = "vcluster.loft.sh/object-namespace"
	vclusterSystemNamespace     = "kube-system"
)

// isVClusterControlPlane reports whether a pod or PVC in an Organization
// namespace belongs to the Organization's vCluster control plane rather than
// to a workload the customer runs.
func isVClusterControlPlane(labels, annotations map[string]string) bool {
	if _, synced := labels[vclusterManagedByLabel]; !synced {
		// The control plane itself (and its PVC): exact value, never a prefix
		// — `app=vcluster-operator` is a different workload (#5932).
		return labels[vclusterAppLabel] == vclusterAppLabelValue
	}
	// Mirrored down by the syncer: the vCluster's own system workloads live
	// in the virtual kube-system; everything else is the customer's.
	return labels[vclusterNamespaceLabel] == vclusterSystemNamespace ||
		annotations[vclusterObjectNamespaceAnno] == vclusterSystemNamespace
}

// ─── The per-Organization platform stack is not the customer's usage ────────
//
// Every Organization is delivered with the same platform HelmReleases in its
// host namespace, none of them chosen from the catalog: bp-keycloak (the
// Organization's own Keycloak plus its bundled PostgreSQL), bp-newapi (the LLM
// gateway plus its CNPG PostgreSQL), bp-openclaw (the workspace controller) and
// bp-agenity (the agentic dashboard plus the oidc-gate in front of it). The
// org-controller sizes the namespace ResourceQuota as plan + control plane +
// this stack (core/controllers/organization/internal/gitops/manifests.go
// platformStack) so the stack never eats into what the customer bought; the
// same split applies here. The stack is overhead the Sovereign delivers, not
// usage the customer bought, so it must not become k8s.* meter rows on the
// customer's source. Measured on an installed Sovereign (plan S, 2026-09-10):
// keycloak 1 CPU / 2Gi, its postgresql 500m / 512Mi, agenity 1005m / 2064Mi
// and the oidc-gate 50m / 64Mi were all rows on the customer's source.
//
// Identification is by the labels the charts stamp on their pods (and on the
// PVCs whose claim templates carry them):
//   - app.kubernetes.io/instance = the HelmRelease name — bp-keycloak (its
//     bitnami keycloak AND postgresql pods share the release name), bp-newapi,
//     bp-openclaw, bp-agenity — exact value, never a prefix;
//   - app.kubernetes.io/name = the chart's fixed name — bp-newapi, bp-openclaw,
//     bp-agenity — which also catches the funnel door's releases (releaseName
//     newapi / openclaw / agenity, installed into the vCluster and synced to
//     the host), and bp-oidc-gate, the label the bp-agenity chart's own
//     oidc-gate Deployment stamps (its pod template carries no instance label);
//   - cnpg.io/cluster ending in -newapi-pg — the CNPG operator labels the
//     bp-newapi database pods and PVCs with the Cluster name the chart fixes
//     as <fullname>-newapi-pg and propagates no Helm label to them;
//   - the agent runtime, bp-kagent, whose release name carries the
//     Organization's slug: catalyst.openova.io/blueprint = bp-kagent on its
//     controller and on its database's pods, and cnpg.io/cluster =
//     bp-kagent-postgres on the database's PVCs.
//
// bp-wordpress-tenant and bp-stalwart-tenant are the customer's purchase and
// stay metered (but for the database standbys the platform adds, addedStandby),
// as does anything else a customer installs from the catalog —
// including a customer workload synced from the vCluster under a
// -x-<org>-x-vcluster suffix. So does an agent Pod: the agent workspace starts
// it under its own labels, but its component label (platformscope, the
// definition the org-controller scopes the plan's quota by) says that it works
// for the customer. As with the control plane, the platform-overhead
// line is where these DO count: the Sovereign's own namespaces keep their
// keycloak / newapi / agenity pods, so that line still reconciles to the cloud
// total (#6850).
const (
	instanceLabel     = "app.kubernetes.io/instance"
	nameLabel         = "app.kubernetes.io/name"
	cnpgClusterLabel  = "cnpg.io/cluster"
	newapiCNPGSuffix  = "-newapi-pg"
	blueprintLabel    = "catalyst.openova.io/blueprint"
	kagentBlueprint   = "bp-kagent"
	kagentCNPGCluster = "bp-kagent-postgres"
	oidcGateChartName = "bp-oidc-gate"
)

var (
	// platformStackReleases are the HelmRelease names the BSS door renders for
	// every Organization (organization_gitops.go orgTenantTemplates, minus the
	// customer's purchase).
	platformStackReleases = map[string]bool{"bp-keycloak": true, "bp-newapi": true, "bp-openclaw": true, "bp-agenity": true}
	// platformStackCharts are the chart-fixed app.kubernetes.io/name values of
	// the OpenOva-authored charts in that stack, independent of release name.
	platformStackCharts = map[string]bool{"bp-newapi": true, "bp-openclaw": true, "bp-agenity": true, oidcGateChartName: true}
)

// isPlatformStack reports whether a pod or PVC in an Organization namespace
// belongs to the per-Organization platform stack rather than to a workload the
// customer runs.
func isPlatformStack(labels map[string]string) bool {
	if platformStackReleases[labels[instanceLabel]] || platformStackCharts[labels[nameLabel]] {
		return true
	}
	if labels[blueprintLabel] == kagentBlueprint || labels[cnpgClusterLabel] == kagentCNPGCluster {
		// The labels alone would let a customer's own workload claim them.
		_, synced := labels[vclusterManagedByLabel]
		return !synced
	}
	if c := labels[cnpgClusterLabel]; c != "" && strings.HasSuffix(c, newapiCNPGSuffix) {
		return true
	}
	return false
}

// overheadExcluded decides, for a resource in a namespace attributed to org,
// whether it is the Organization's vCluster control plane or its platform
// stack — overhead that must stay off the customer's meters. A component that
// is the customer's usage inside a platform release never is. Only customer
// Organizations exclude it; the platform-overhead line counts it. Callers hold
// c.mu.
func (c *PlatformCollector) overheadExcluded(org string, labels, annotations map[string]string) bool {
	if org == c.overheadOrg {
		return false
	}
	if slices.Contains(platformscope.CustomerComponents(), labels[platformscope.ComponentLabel]) {
		return false
	}
	return isVClusterControlPlane(labels, annotations) || isPlatformStack(labels)
}

// ─── The local standbys of a paired website database are not usage either ───
//
// A website over two regions gets local standbys next to the one database
// instance per region the customer ordered: they keep writes possible when a
// machine is lost (ADR-0054 decision 5). They are the platform's protection.
// The org-controller credits them in the plan's quota (plan_quota_included.go
// pairedStandbys), and the meters draw the same line.
//
// The bp-wordpress-tenant chart marks such a Cluster with platformStandbysLabel
// in spec.inheritedMetadata.labels, which CNPG stamps on every instance pod and
// PVC. One instance per region stays the customer's: the one CNPG gives the role
// primary. A switchover moves the role, so a standby is tracked at size zero
// rather than left out: noteSize then ends the old primary's metering and starts
// the new one's when the role moves.
const (
	platformStandbysLabel = "openova.io/platform-standbys"
	cnpgInstanceRoleLabel = "cnpg.io/instanceRole"
	cnpgPrimaryRole       = "primary"
	// CNPG stamps no inherited label on the pod of a Job. The Job "join"
	// clones a new local standby.
	cnpgJobRoleLabel = "cnpg.io/jobRole"
	cnpgJoinJob      = "join"
)

// addedStandby reports whether a pod or PVC is a local standby the platform
// added to a paired database. settled is false while CNPG has not given the
// instance its role yet: the caller waits for the event that carries it, and
// the resource is then metered from its creation. Callers hold c.mu.
//
// Every label read here is one a customer can write on his own objects in the
// vCluster, and the syncer carries it to the host. What he cannot do is take
// off vclusterManagedByLabel, which the syncer stamps on all it carries. The
// website database is made on the host by the CNPG operator and never has that
// label. So a synced object is the customer's whatever else it says, and it is
// turned away before anything is read from it: it neither claims to be a
// standby or a clone Job, nor changes what is known about a host cluster.
func (c *PlatformCollector) addedStandby(org, namespace string, labels map[string]string) (standby, settled bool) {
	if _, synced := labels[vclusterManagedByLabel]; synced {
		return false, true
	}
	cluster := labels[cnpgClusterLabel]
	if cluster == "" || org == c.overheadOrg {
		return false, true
	}
	key := namespace + "/" + cluster
	if job := labels[cnpgJobRoleLabel]; job != "" {
		return job == cnpgJoinJob && c.standbyClusters[key], true
	}
	if labels[platformStandbysLabel] != "true" {
		delete(c.standbyClusters, key)
		return false, true
	}
	c.standbyClusters[key] = true
	role := labels[cnpgInstanceRoleLabel]
	return role != cnpgPrimaryRole, role != ""
}

// PlatformCollector watches pods and PVCs across Organization-labelled
// namespaces and emits usage_records per Organization (ADR-0014 D3 case 1):
// event-driven through informers, with an hourly reconciliation pass (D3a).
// Windows are sliced by the same internal/window math the cloud collector
// uses, so a re-run over the same hour updates the same rows.
type PlatformCollector struct {
	Client kubernetes.Interface
	// Dyn reads the VirtualMachine composite resources of bp-virtual-machine
	// Applications (collector_vm.go); nil meters pods and PVCs only.
	Dyn       dynamic.Interface
	Repo      Repository
	Metrics   *metrics.Registry
	Reconcile time.Duration // reconciliation pass interval; 0 = 1h (D3a)
	Debounce  time.Duration // event → emit delay; 0 = 30s
	Now       func() time.Time
	// syncWait bounds the first wait for the VirtualMachine cache; 0 =
	// vmSyncWait. Tests shorten it.
	syncWait time.Duration

	// vmMu owns a virtual machine's record (collector_vm.go): the
	// VirtualMachine handler holds it for each event, and the namespace
	// handler for the owner change and the replay that follows it, so no two
	// writers interleave. Taken before mu, never under it.
	vmMu sync.Mutex

	mu    sync.Mutex
	nsOrg map[string]string           // namespace → Organization slug
	res   map[string]*trackedResource // resource key → lifecycle + factors
	dirty map[string]bool             // Organization slugs touched by events
	// standbyClusters holds the <namespace>/<cluster> of each CNPG Cluster
	// seen with platformStandbysLabel, for the pods of its Jobs (addedStandby).
	standbyClusters map[string]bool

	// overheadOrg is the slug of the Sovereign's OWN Organization
	// (spec.kind = internal). Namespaces with no Organization label are the
	// Sovereign's own platform footprint — its control plane, gitea, harbor,
	// keycloak, openbao, shared-pg. ADR-0014 D3 case 3 puts that on a
	// platform-overhead line, NOT on a tenant Org row, so the split can
	// reconcile back to the collected cloud total (#6850). Since the
	// two-layer model (DESIGN.md §2) that line is the INTERNAL platform
	// source — no customer — which only Allocation reads.
	//
	// Empty until OrgSync observes the internal Organization; until then
	// unlabelled namespaces are ignored exactly as before, so nothing is
	// mis-attributed while the identity is unknown.
	overheadOrg string
	// ovNs is the set of namespaces attributed to the overhead line, so an
	// emitted record can be labelled `tier: platform-overhead` and the
	// allocation view can separate overhead from tenant Org rows.
	ovNs map[string]bool
	// nsLabel is the Organization label each namespace carried when last
	// observed ("" = none); a namespace absent from it was never observed.
	// ownerSince is the instant the namespace's owner last changed while this
	// collector watched it, zero when it has not changed since the namespace
	// was first observed. A virtual machine opens for its namespace's owner
	// no earlier than ownerSince (observeNamespace, observeVM).
	nsLabel    map[string]string
	ownerSince map[string]time.Time
}

// SetOverheadOrg names the Organization that carries the platform-overhead
// line. OrgSync calls this when it observes the Sovereign's own Organization.
// overheadNs / overheadNsClear track which namespaces feed the overhead line.
// Callers hold c.mu.
func (c *PlatformCollector) overheadNs(ns string) {
	if c.ovNs == nil {
		c.ovNs = map[string]bool{}
	}
	c.ovNs[ns] = true
}

func (c *PlatformCollector) overheadNsClear(ns string) {
	delete(c.ovNs, ns)
}

// isOverheadNs reports whether a namespace feeds the overhead line.
// Callers hold c.mu.
func (c *PlatformCollector) isOverheadNs(ns string) bool {
	return c.ovNs[ns]
}

func (c *PlatformCollector) SetOverheadOrg(slug string) {
	c.init()
	c.mu.Lock()
	changed := c.overheadOrg != slug
	c.overheadOrg = slug
	c.mu.Unlock()
	if changed && slug != "" {
		// Namespaces observed before the identity was known were dropped;
		// re-observe on the next reconciliation pass rather than losing them.
		c.mu.Lock()
		c.dirty[slug] = true
		c.mu.Unlock()
	}
}

// trackedResource is the collector's in-memory record of one pod, PVC or
// virtual machine.
// Informer events set the boundaries; emission derives hour slices from
// them. Requests are captured at observation time.
type trackedResource struct {
	Org       string
	Namespace string
	Name      string
	Kind      string // "pod" | "pvc" | "vm"
	VCPU      float64
	MemGiB    float64
	// LimitVCPU / LimitMemGiB are the pod's CPU and memory LIMITS (a
	// container without a limit counts its request), the quantity a
	// package's headline is defined in (DESIGN.md §22.11). Emitted as the
	// limit meters for an Organization on a sized package only.
	LimitVCPU   float64
	LimitMemGiB float64
	PVCGB       float64
	// Flavor / DiskGB / Running are a virtual machine's size: its flavor,
	// its root and data disks in decimal GB, and whether the cloud reports
	// it Running (collector_vm.go).
	Flavor  string
	DiskGB  float64
	Running bool
	Created time.Time
	Deleted time.Time // zero = alive
	// Transitions are the moments the resource's BILLABLE SIZE changed, in
	// the same shape the cloud collector records an ECS resize
	// (window.Transition, carrying the size in Flavor). Without them a pod
	// resized in place — which is what a Vertical Pod Autoscaler does on a
	// cluster with in-place vertical scaling, no restart, no new UID — had
	// its whole hour billed at whichever size happened to be observed when
	// the hour was emitted. With them the hour splits at the change and
	// bills each part at the size that was actually in force. The first
	// entry carries the size the resource was first observed at.
	Transitions []window.Transition
	// Tags is the platform equivalent of cloud resource tags: the standard
	// app.kubernetes.io/* labels and OpenOva's application label, folded to
	// the keys the explorer offers as `tag:app`, `tag:instance`,
	// `tag:component`, `tag:application` — which is cost per Application.
	Tags map[string]string
}

// platformTagLabels maps a pod/PVC label to the tag key it is exposed under.
var platformTagLabels = [...]struct{ label, tag string }{
	{"app.kubernetes.io/name", "app"},
	{"app.kubernetes.io/instance", "instance"},
	{"app.kubernetes.io/component", "component"},
	{"openova.io/application", "application"},
}

// platformTags derives the tag map from an object's labels: only the keys
// present, nil when none are.
func platformTags(labels map[string]string) map[string]string {
	var out map[string]string
	for _, m := range platformTagLabels {
		if v := labels[m.label]; v != "" {
			if out == nil {
				out = map[string]string{}
			}
			out[m.tag] = v
		}
	}
	return out
}

func (c *PlatformCollector) now() time.Time {
	if c.Now != nil {
		return c.Now().UTC()
	}
	return time.Now().UTC()
}

func (c *PlatformCollector) metricsReg() *metrics.Registry {
	if c.Metrics != nil {
		return c.Metrics
	}
	return metrics.Default
}

func (c *PlatformCollector) reconcile() time.Duration {
	if c.Reconcile > 0 {
		return c.Reconcile
	}
	return time.Hour
}

func (c *PlatformCollector) debounce() time.Duration {
	if c.Debounce > 0 {
		return c.Debounce
	}
	return 30 * time.Second
}

func (c *PlatformCollector) init() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.nsOrg == nil {
		c.nsOrg = map[string]string{}
	}
	if c.res == nil {
		c.res = map[string]*trackedResource{}
	}
	if c.dirty == nil {
		c.dirty = map[string]bool{}
	}
	if c.standbyClusters == nil {
		c.standbyClusters = map[string]bool{}
	}
	if c.nsLabel == nil {
		c.nsLabel = map[string]string{}
	}
	if c.ownerSince == nil {
		c.ownerSince = map[string]time.Time{}
	}
}

func orgOfNamespace(ns *corev1.Namespace) string {
	if v := ns.Labels[orgLabel]; v != "" {
		return v
	}
	return ns.Labels[orgLabelLegacy]
}

// ObserveNamespace records (or clears) a namespace's Organization mapping and,
// when the namespace's owner changes, moves its virtual machines with it
// (observeNamespace).
func (c *PlatformCollector) ObserveNamespace(ns *corev1.Namespace) {
	c.vmMu.Lock()
	defer c.vmMu.Unlock()
	c.observeNamespace(ns)
}

// observeNamespace is ObserveNamespace for a caller that holds vmMu; it
// reports whether the namespace now maps to an Organization it did not map to
// before — learned or changed.
//
// Billing follows the namespace's owner at each moment (the architect's
// decision of 13 December). When the owner changes — the label removed, set
// to another Organization, or the namespace falling to or leaving the
// overhead line — every tracked virtual machine of the namespace is closed
// for the old owner at this instant, as a deletion closes it (closeOwner),
// and bills no one while the namespace has no owner. The machine opens for
// the new owner from this instant, never from its creation: ownerSince
// records the instant and observeVM starts the new record there. A namespace
// observed for the first time opens its machines from their creation (the
// first round's rule, bounded by the backfill), and so does learning the
// overhead identity for an unlabelled namespace whose label did not change.
func (c *PlatformCollector) observeNamespace(ns *corev1.Namespace) (learned bool) {
	c.init()
	label := orgOfNamespace(ns)
	at := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	prev, had := c.nsOrg[ns.Name]
	labelPrev, seen := c.nsLabel[ns.Name]
	c.nsLabel[ns.Name] = label
	next := label
	switch {
	case label != "":
		c.nsOrg[ns.Name] = label
		c.overheadNsClear(ns.Name)
		c.dirty[label] = true
	case c.overheadOrg != "":
		// No Organization label: this is the Sovereign's own platform
		// footprint. Attribute it to the overhead line (#6850) rather than
		// dropping it — dropping is what made the ledger read empty on a
		// namespace-isolated Sovereign, whose Applications all run in
		// platform namespaces that carry no Organization label.
		next = c.overheadOrg
		c.nsOrg[ns.Name] = next
		c.overheadNs(ns.Name)
		c.dirty[next] = true
	default:
		delete(c.nsOrg, ns.Name)
	}
	changed := prev != next // prev is "" when the namespace had no owner
	if changed && (had || (seen && labelPrev != label)) {
		c.ownerSince[ns.Name] = at
	}
	if changed && had {
		c.closeOwner(ns.Name, at)
	}
	return changed && next != ""
}

// closeOwner closes every virtual machine record of namespace ns at the
// instant at, as a deletion closes it, and keeps the closed record under an
// archive key ("<key>@<n>", resourceIDOf) so its hours up to at are still
// emitted for the owner it billed until pruned; the replay that follows the
// owner change opens the machine for the new owner from at. Callers hold
// vmMu and mu.
func (c *PlatformCollector) closeOwner(ns string, at time.Time) {
	var keys []string
	for key, tr := range c.res {
		if tr.Kind == "vm" && tr.Namespace == ns && !strings.Contains(key, "@") {
			keys = append(keys, key)
		}
	}
	for _, key := range keys {
		tr := c.res[key]
		if tr.Deleted.IsZero() || tr.Deleted.After(at) {
			tr.Deleted = at
		}
		n := 0
		for c.res[key+"@"+strconv.Itoa(n)] != nil {
			n++
		}
		delete(c.res, key)
		c.res[key+"@"+strconv.Itoa(n)] = tr
		c.dirty[tr.Org] = true
	}
}

func resourceKey(kind, namespace, name, uid string) string {
	if uid != "" {
		return kind + "/" + uid
	}
	return kind + "/" + namespace + "/" + name
}

// ObservePod tracks a pod in an Organization namespace. A pod that ran to
// completion (Succeeded/Failed) stops billing at the moment it is observed
// finished — its requests are no longer scheduled entitlement. The
// Organization's vCluster control plane and its platform stack are not tracked
// at all (see isVClusterControlPlane, isPlatformStack): they are overhead, not
// the customer's usage.
func (c *PlatformCollector) ObservePod(pod *corev1.Pod) {
	c.init()
	c.mu.Lock()
	org, ok := c.nsOrg[pod.Namespace]
	skip := ok && c.overheadExcluded(org, pod.Labels, pod.Annotations)
	c.mu.Unlock()
	if !ok || skip {
		return
	}
	var cores, gib, limCores, limGib float64
	for _, ct := range pod.Spec.Containers {
		var reqC, reqM float64
		if q, ok := ct.Resources.Requests[corev1.ResourceCPU]; ok {
			reqC = float64(q.MilliValue()) / 1000
			cores += reqC
		}
		if q, ok := ct.Resources.Requests[corev1.ResourceMemory]; ok {
			reqM = float64(q.Value()) / (1 << 30)
			gib += reqM
		}
		// The limit is what the package headline caps; a container with no
		// limit is counted at its request (in a quota'd namespace the
		// LimitRange gives every container a limit, so this is the edge).
		if q, ok := ct.Resources.Limits[corev1.ResourceCPU]; ok {
			limCores += float64(q.MilliValue()) / 1000
		} else {
			limCores += reqC
		}
		if q, ok := ct.Resources.Limits[corev1.ResourceMemory]; ok {
			limGib += float64(q.Value()) / (1 << 30)
		} else {
			limGib += reqM
		}
	}
	key := resourceKey("pod", pod.Namespace, pod.Name, string(pod.UID))
	c.mu.Lock()
	defer c.mu.Unlock()
	standby, settled := c.addedStandby(org, pod.Namespace, pod.Labels)
	if !settled {
		return
	}
	if standby {
		cores, gib, limCores, limGib = 0, 0, 0, 0
	}
	tr, ok := c.res[key]
	if !ok {
		tr = &trackedResource{Org: org, Namespace: pod.Namespace, Name: pod.Name, Kind: "pod", Created: pod.CreationTimestamp.Time.UTC()}
		if tr.Created.IsZero() {
			tr.Created = c.now()
		}
		c.res[key] = tr
	}
	tr.VCPU, tr.MemGiB = cores, gib
	tr.LimitVCPU, tr.LimitMemGiB = limCores, limGib
	c.noteSize(tr, c.now())
	tr.Tags = platformTags(pod.Labels)
	if pod.DeletionTimestamp != nil {
		tr.Deleted = pod.DeletionTimestamp.Time.UTC()
	} else if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
		if tr.Deleted.IsZero() {
			tr.Deleted = c.now()
		}
	} else {
		tr.Deleted = time.Time{}
	}
	c.dirty[org] = true
}

// ObservePodDeleted closes a pod's billing window.
func (c *PlatformCollector) ObservePodDeleted(pod *corev1.Pod) {
	c.closeResource(resourceKey("pod", pod.Namespace, pod.Name, string(pod.UID)), pod.DeletionTimestamp)
}

// ObservePVC tracks a PersistentVolumeClaim in an Organization namespace. The
// vCluster control plane's own backing-store claim (`data-vcluster-0`, which
// carries the StatefulSet's `app=vcluster` selector label) and the platform
// stack's labelled claims (keycloak's postgresql data, newapi's CNPG volume)
// are not tracked.
func (c *PlatformCollector) ObservePVC(pvc *corev1.PersistentVolumeClaim) {
	c.init()
	c.mu.Lock()
	org, ok := c.nsOrg[pvc.Namespace]
	skip := ok && c.overheadExcluded(org, pvc.Labels, pvc.Annotations)
	c.mu.Unlock()
	if !ok || skip {
		return
	}
	var gb float64
	if q, ok := pvc.Status.Capacity[corev1.ResourceStorage]; ok {
		gb = float64(q.Value()) / 1e9
	} else if q, ok := pvc.Spec.Resources.Requests[corev1.ResourceStorage]; ok {
		gb = float64(q.Value()) / 1e9
	}
	key := resourceKey("pvc", pvc.Namespace, pvc.Name, string(pvc.UID))
	c.mu.Lock()
	defer c.mu.Unlock()
	standby, settled := c.addedStandby(org, pvc.Namespace, pvc.Labels)
	if !settled {
		return
	}
	if standby {
		gb = 0
	}
	tr, ok := c.res[key]
	if !ok {
		tr = &trackedResource{Org: org, Namespace: pvc.Namespace, Name: pvc.Name, Kind: "pvc", Created: pvc.CreationTimestamp.Time.UTC()}
		if tr.Created.IsZero() {
			tr.Created = c.now()
		}
		c.res[key] = tr
	}
	tr.PVCGB = gb
	c.noteSize(tr, c.now())
	tr.Tags = platformTags(pvc.Labels)
	if pvc.DeletionTimestamp != nil {
		tr.Deleted = pvc.DeletionTimestamp.Time.UTC()
	} else {
		tr.Deleted = time.Time{}
	}
	c.dirty[org] = true
}

// ObservePVCDeleted closes a PVC's billing window.
func (c *PlatformCollector) ObservePVCDeleted(pvc *corev1.PersistentVolumeClaim) {
	c.closeResource(resourceKey("pvc", pvc.Namespace, pvc.Name, string(pvc.UID)), pvc.DeletionTimestamp)
}

func (c *PlatformCollector) closeResource(key string, ts *metav1.Time) {
	c.init()
	c.mu.Lock()
	defer c.mu.Unlock()
	tr, ok := c.res[key]
	if !ok {
		return
	}
	if tr.Deleted.IsZero() {
		if ts != nil && !ts.Time.IsZero() {
			tr.Deleted = ts.Time.UTC()
		} else {
			tr.Deleted = c.now()
		}
	}
	c.dirty[tr.Org] = true
}

// Run wires the informers and drives the two cadences: an immediate emit
// after cache sync, the debounced event-driven emits, and the hourly
// reconciliation pass. Blocks until ctx is done.
func (c *PlatformCollector) Run(ctx context.Context) {
	c.init()
	factory := informers.NewSharedInformerFactory(c.Client, c.reconcile())
	nsInf := factory.Core().V1().Namespaces().Informer()
	podInf := factory.Core().V1().Pods().Informer()
	pvcInf := factory.Core().V1().PersistentVolumeClaims().Informer()
	vmFactory, vmInf, vmSynced := c.vmInformer()

	_, _ = nsInf.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(obj any) { c.namespaceEvent(obj, podInf, pvcInf, vmInf) },
		UpdateFunc: func(_, obj any) { c.namespaceEvent(obj, podInf, pvcInf, vmInf) },
	})
	_, _ = podInf.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(obj any) { c.podEvent(obj) },
		UpdateFunc: func(_, obj any) { c.podEvent(obj) },
		DeleteFunc: func(obj any) {
			if d, ok := obj.(cache.DeletedFinalStateUnknown); ok {
				obj = d.Obj
			}
			if pod, ok := obj.(*corev1.Pod); ok {
				c.ObservePodDeleted(pod)
			}
		},
	})
	_, _ = pvcInf.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(obj any) { c.pvcEvent(obj) },
		UpdateFunc: func(_, obj any) { c.pvcEvent(obj) },
		DeleteFunc: func(obj any) {
			if d, ok := obj.(cache.DeletedFinalStateUnknown); ok {
				obj = d.Obj
			}
			if pvc, ok := obj.(*corev1.PersistentVolumeClaim); ok {
				c.ObservePVCDeleted(pvc)
			}
		},
	})

	factory.Start(ctx.Done())
	if vmFactory != nil {
		vmFactory.Start(ctx.Done())
	}
	if !cache.WaitForCacheSync(ctx.Done(), nsInf.HasSynced, podInf.HasSynced, pvcInf.HasSynced) {
		return
	}
	c.waitVMSync(ctx, vmSynced)
	if ctx.Err() != nil {
		return
	}
	slog.Info("openova adapter: platform collector started", "reconcile", c.reconcile(), "debounce", c.debounce())

	c.EmitAll(ctx)
	tick := time.NewTicker(c.reconcile())
	defer tick.Stop()
	deb := time.NewTicker(c.debounce())
	defer deb.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			c.EmitAll(ctx)
		case <-deb.C:
			c.EmitDirty(ctx)
		}
	}
}

// namespaceEvent applies a namespace add or update: the Organization mapping
// with the owner change of the namespace's virtual machines, the replay of
// its virtual machines — only when the namespace has just been mapped to an
// Organization or moved to another — and the replay of its pods and PVCs.
// The mapping, the owner change and the machine replay run under one hold of
// vmMu, so no VirtualMachine event lands between the close for the old owner
// and the open for the new one. This is the one place a namespace's event
// changes tracked machines.
func (c *PlatformCollector) namespaceEvent(obj any, podInf, pvcInf, vmInf cache.SharedIndexInformer) {
	ns, ok := obj.(*corev1.Namespace)
	if !ok {
		return
	}
	c.vmMu.Lock()
	if c.observeNamespace(ns) {
		c.replayVMs(vmInf, ns.Name)
	}
	c.vmMu.Unlock()
	c.rescanNamespace(podInf, pvcInf, ns.Name)
}

func (c *PlatformCollector) podEvent(obj any) {
	if pod, ok := obj.(*corev1.Pod); ok {
		c.ObservePod(pod)
	}
}

func (c *PlatformCollector) pvcEvent(obj any) {
	if pvc, ok := obj.(*corev1.PersistentVolumeClaim); ok {
		c.ObservePVC(pvc)
	}
}

// rescanNamespace replays a namespace's pods and PVCs after its
// Organization label is learned — informer ordering may deliver the pods
// before the namespace, and those adds were skipped.
func (c *PlatformCollector) rescanNamespace(podInf, pvcInf cache.SharedIndexInformer, namespace string) {
	for _, obj := range podInf.GetStore().List() {
		if pod, ok := obj.(*corev1.Pod); ok && pod.Namespace == namespace {
			c.ObservePod(pod)
		}
	}
	for _, obj := range pvcInf.GetStore().List() {
		if pvc, ok := obj.(*corev1.PersistentVolumeClaim); ok && pvc.Namespace == namespace {
			c.ObservePVC(pvc)
		}
	}
}

// EmitAll runs one reconciliation pass over every tracked Organization —
// every Organization with a tracked pod or PVC, and every Organization that
// owns a namespace even with nothing running in it: its plan line (§2.8) is
// owed for the hour whether or not a pod is scheduled.
func (c *PlatformCollector) EmitAll(ctx context.Context) {
	c.init()
	c.mu.Lock()
	orgs := map[string]bool{}
	for _, tr := range c.res {
		orgs[tr.Org] = true
	}
	for _, org := range c.nsOrg {
		orgs[org] = true
	}
	c.dirty = map[string]bool{}
	c.mu.Unlock()
	for org := range orgs {
		if ctx.Err() != nil {
			return
		}
		if _, err := c.EmitOrg(ctx, org); err != nil {
			slog.Warn("openova adapter: platform emit failed; continuing with the next Organization", "org", org, "error", err)
		}
	}
}

// EmitDirty emits only the Organizations touched by events since the last
// pass — the event-driven half of D3a.
func (c *PlatformCollector) EmitDirty(ctx context.Context) {
	c.init()
	c.mu.Lock()
	orgs := make([]string, 0, len(c.dirty))
	for org := range c.dirty {
		orgs = append(orgs, org)
	}
	c.dirty = map[string]bool{}
	c.mu.Unlock()
	sort.Strings(orgs)
	for _, org := range orgs {
		if ctx.Err() != nil {
			return
		}
		if _, err := c.EmitOrg(ctx, org); err != nil {
			slog.Warn("openova adapter: platform emit failed; continuing with the next Organization", "org", org, "error", err)
		}
	}
}

// EmitOrg recomputes one Organization's usage from its source's last
// collection stamp to now and upserts it (idempotent per hour slice).
//
// The Sovereign's own Organization (overheadOrg) is not a customer: its
// footprint — every unlabelled platform namespace and any namespace
// labelled with its slug — is written to the INTERNAL platform source with
// customer_id NULL and the platform-overhead tier, and it carries no plan
// line. Every other Organization's records go to its own openova-org
// source under its customer.
func (c *PlatformCollector) EmitOrg(ctx context.Context, org string) (int, error) {
	c.init()
	now := c.now()
	c.mu.Lock()
	internal := org != "" && org == c.overheadOrg
	c.mu.Unlock()
	var cust store.Customer
	var src store.CostSource
	if internal {
		var err error
		if src, _, err = c.Repo.EnsureInternalSource(ctx, org); err != nil {
			return 0, fmt.Errorf("internal platform source: %w", err)
		}
	} else {
		var err error
		cust, err = c.Repo.GetCustomerBySlug(ctx, org)
		if errors.Is(err, store.ErrNotFound) {
			// The Organization sync has not created the customer yet; the next
			// pass picks the records up — nothing is lost, the windows are
			// recomputed from the tracked lifecycles.
			return 0, nil
		}
		if err != nil {
			return 0, err
		}
		if cust.OrgCandidateUID != "" {
			// Whose usage this is waits for the sovereign-admin; the windows
			// are recomputed from the tracked lifecycles after the answer.
			return 0, nil
		}
		if src, err = c.orgSource(ctx, cust); err != nil {
			return 0, err
		}
	}
	if src.Status == store.StatusDisabled {
		// Decommissioned: nothing new is collected. Its history stays and
		// keeps rating on every surface.
		return 0, nil
	}
	from := now.Add(-platformBackfill)
	if src.LastCollectedAt != nil && !src.LastCollectedAt.IsZero() && src.LastCollectedAt.After(from) {
		from = src.LastCollectedAt.UTC()
	}
	// An Organization that took over a name starts at its own beginning: the
	// tracked resources under the name may still be the earlier one's.
	var since time.Time
	if cust.OrgSince != nil {
		if since = cust.OrgSince.UTC(); since.After(from) {
			from = since
		}
	}

	c.mu.Lock()
	var tracked []*trackedResource
	var keys []string
	overhead := map[string]bool{}
	for k, tr := range c.res {
		if tr.Org == org {
			cp := *tr
			// Deep-copy the transitions: emission runs after the lock is
			// released and a concurrent informer event appends to (or
			// re-slices) the tracked resource's own list.
			cp.Transitions = append([]window.Transition(nil), tr.Transitions...)
			tracked = append(tracked, &cp)
			keys = append(keys, k)
			// A virtual machine record an owner change closed (closeOwner)
			// keeps the namespace's former owner: it is not the overhead
			// line's because the namespace fell to it afterwards.
			overhead[k] = c.isOverheadNs(tr.Namespace) && (tr.Kind != "vm" || c.nsOrg[tr.Namespace] == tr.Org)
		}
	}
	c.mu.Unlock()

	// The limit meters (DESIGN.md §22.11) are written for an Organization on
	// a sized package only: its headline is a limit, and grow mode bills the
	// limits above it. A flexi Organization (billed off the request meters)
	// and the Sovereign's own footprint carry none.
	limits := !internal && billablePlan(cust) != ""
	var batch []store.UsageRecord
	written := 0
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		n, err := c.Repo.UpsertUsage(ctx, batch)
		written += n
		batch = batch[:0]
		return err
	}
	for i, tr := range tracked {
		if !tr.Deleted.IsZero() && tr.Deleted.Before(from.Truncate(time.Hour)) {
			continue
		}
		if tr.Created.Before(since) {
			continue // older than the Organization: a remainder of the earlier one
		}
		// Flavor carries the resource's billable SIZE, and Transitions the
		// moments it changed, so window.HourSlices — the one implementation
		// of this math, shared with the cloud collector — splits the hour at
		// a resize and hands each slice the size that was in force for it.
		lc := window.Lifecycle{Created: tr.Created, Deleted: tr.Deleted, Flavor: shapeOf(tr), Transitions: tr.Transitions}
		for _, sl := range window.HourSlices(from, now, lc) {
			for _, line := range platformSKUs(tr, sl.Flavor, limits && !overhead[keys[i]]) {
				qty := window.Quantity(sl.Hours(), line.factor)
				if qty <= 0 {
					continue
				}
				lb := map[string]any{"name": tr.Namespace + "/" + tr.Name, "namespace": tr.Namespace, "kind": tr.Kind}
				if len(tr.Tags) > 0 {
					lb["tags"] = tr.Tags
				}
				if internal || overhead[keys[i]] {
					// ADR-0014 D3 case 3: the Sovereign's own footprint is a
					// platform-overhead line, not tenant consumption. The
					// allocation view splits on the internal source (#6850);
					// the label is kept so a record says what it is on its own.
					lb["tier"] = overheadTier
				}
				labels, _ := json.Marshal(lb)
				batch = append(batch, store.UsageRecord{
					CustomerID:   cust.ID,
					SourceID:     src.ID,
					ResourceID:   resourceIDOf(keys[i]),
					ResourceKind: "k8s-" + tr.Kind,
					SKU:          line.sku,
					Quantity:     store.Decimal(strconv.FormatFloat(qty, 'f', 6, 64)),
					Unit:         line.unit,
					WindowStart:  sl.Start,
					WindowEnd:    sl.End,
					Labels:       labels,
					MeterClass:   lineClass(line.sku),
				})
				if len(batch) >= usageBatch {
					if err := flush(); err != nil {
						return written, err
					}
				}
			}
		}
	}
	// Plan revenue (DESIGN.md §2.8): the catalog plan the Organization pays
	// for, metered as one plan.<slug> record per hour slice with the same
	// window math as the k8s.* records above, on the same source — so a
	// re-run over the same hour updates the same row. Only while the
	// customer is active and on a plan other than flexi (pay per use has no
	// plan line). The Sovereign's own Organization carries no plan (OrgSync
	// stores "" for it), so the pool it feeds is never inflated by one.
	//
	// A plan change mid-hour leaves the old plan's partial slice alongside
	// the new plan's — at most one plan-hour of overlap, kept rather than
	// deleted because the ledger is append-only per (resource, sku, hour).
	// The internal source has no customer and no plan (cust is zero there).
	if plan := billablePlan(cust); !internal && plan != "" {
		lc := window.Lifecycle{Created: planStart(cust)}
		for _, sl := range window.HourSlices(from, now, lc) {
			qty := window.Quantity(sl.Hours(), 1)
			if qty <= 0 {
				continue
			}
			labels, _ := json.Marshal(map[string]any{"name": store.PlanName(plan) + " plan", "plan": plan})
			batch = append(batch, store.UsageRecord{
				CustomerID:   cust.ID,
				SourceID:     src.ID,
				ResourceID:   store.PlanKind + "/" + plan,
				ResourceKind: store.PlanKind,
				SKU:          store.PlanSKU(plan),
				Quantity:     store.Decimal(strconv.FormatFloat(qty, 'f', 6, 64)),
				Unit:         store.PlanUnit,
				WindowStart:  sl.Start,
				WindowEnd:    sl.End,
				Labels:       labels,
				MeterClass:   store.MeterClassPlatformPlan,
			})
			if len(batch) >= usageBatch {
				if err := flush(); err != nil {
					return written, err
				}
			}
		}
	}
	if err := flush(); err != nil {
		return written, err
	}
	if err := c.Repo.SetSourceCollected(ctx, src.ID, now); err != nil {
		return written, err
	}
	c.prune(now)
	c.metricsReg().Inc("chargeback_platform_usage_records_written_total", "Platform usage records upserted", nil, float64(written))
	if written > 0 {
		slog.Info("openova adapter: platform usage emitted", "org", org, "records", written, "window_from", from, "window_to", now)
	}
	return written, nil
}

// billablePlan is the plan slug an active customer owes a plan line for; ""
// when the customer is not active, has no plan, or is on flexi.
func billablePlan(cust store.Customer) string {
	if cust.Status != "active" || !store.PlanBillable(cust.PlanSlug) {
		return ""
	}
	return cust.PlanSlug
}

// planStart is the instant the plan line begins: the customer's billing
// start_date when the operator set one, else the beginning of an Organization
// that took over a name (org_since), else the moment the Organization was
// first synced (created_at). Before that the Organization did not exist
// to this ledger, and a plan cannot be owed for hours nobody was on it.
func planStart(cust store.Customer) time.Time {
	if cust.StartDate != nil {
		if d, err := time.Parse("2006-01-02", *cust.StartDate); err == nil {
			return d.UTC()
		}
	}
	if cust.OrgSince != nil {
		return cust.OrgSince.UTC()
	}
	return cust.CreatedAt.UTC()
}

type skuLine struct {
	sku    string
	unit   string
	factor float64
}

// platformSKUs is the resource's billable lines for ONE hour slice: the
// factors come from the size in force for that slice (shape), falling back
// to the last observed size when the slice carries no shape — which is what
// a resource tracked before this collector recorded sizes looks like.
func platformSKUs(tr *trackedResource, shape string, withLimits bool) []skuLine {
	if tr.Kind == "vm" {
		return vmSKUs(tr, shape)
	}
	sz := size{vcpu: tr.VCPU, mem: tr.MemGiB, pvc: tr.PVCGB, lvcpu: tr.LimitVCPU, lmem: tr.LimitMemGiB, hasLimits: tr.LimitVCPU != 0 || tr.LimitMemGiB != 0}
	if f, ok := parseShape(shape); ok {
		sz = f
	}
	switch tr.Kind {
	case "pod":
		out := []skuLine{
			{SKUVCPU, UnitVCPU, sz.vcpu},
			{SKUMem, UnitMem, sz.mem},
		}
		if withLimits {
			// DESIGN.md §22.11 — the LIMIT meters, for an Organization on
			// a sized package: what grow mode bills above the headline is
			// measured in the unit the headline is defined in.
			lv, lm := sz.lvcpu, sz.lmem
			if !sz.hasLimits {
				lv, lm = sz.vcpu, sz.mem
			}
			out = append(out, skuLine{store.SKUVCPULimit, UnitVCPU, lv}, skuLine{store.SKUMemLimit, UnitMem, lm})
		}
		return out
	case "pvc":
		return []skuLine{{SKUPVC, UnitPVC, sz.pvc}}
	}
	return nil
}

// size is a tracked resource's billable size, encoded into (and decoded out
// of) the Flavor field of a window.Transition. Encoding it as a token rather
// than adding numeric fields to window.Transition is what lets the platform
// collector reuse the cloud collector's window math unchanged: to that math
// a pod growing from 500m to 1 CPU is exactly an ECS changing flavour.
type size struct {
	vcpu, mem, pvc float64
	// lvcpu / lmem are the limits; hasLimits is false when the token carries
	// none, which means the limits equal the requests.
	lvcpu, lmem float64
	hasLimits   bool
}

// shapeOf renders the resource's current billable size as a shape token.
// Two sizes that bill identically render identically, so an informer update
// that changes nothing billable records no transition.
func shapeOf(tr *trackedResource) string {
	switch tr.Kind {
	case "pvc":
		return "gb=" + fmtFactor(tr.PVCGB)
	case "vm":
		return vmShapeOf(tr)
	}
	tok := "cpu=" + fmtFactor(tr.VCPU) + ",mem=" + fmtFactor(tr.MemGiB)
	// The limits ride the token only where they differ from the requests,
	// so a pod sized requests == limits keeps exactly the token it had
	// before the limit meters (DESIGN.md §22.11).
	if (tr.LimitVCPU != 0 || tr.LimitMemGiB != 0) && (tr.LimitVCPU != tr.VCPU || tr.LimitMemGiB != tr.MemGiB) {
		tok += ",lcpu=" + fmtFactor(tr.LimitVCPU) + ",lmem=" + fmtFactor(tr.LimitMemGiB)
	}
	return tok
}

// parseShape decodes a shape token. ok is false for an empty or unreadable
// token, and the caller then bills at the last observed size.
func parseShape(shape string) (size, bool) {
	if shape == "" {
		return size{}, false
	}
	var out size
	for _, part := range strings.Split(shape, ",") {
		k, v, found := strings.Cut(part, "=")
		if !found {
			return size{}, false
		}
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return size{}, false
		}
		switch k {
		case "cpu":
			out.vcpu = f
		case "mem":
			out.mem = f
		case "gb":
			out.pvc = f
		case "lcpu":
			out.lvcpu, out.hasLimits = f, true
		case "lmem":
			out.lmem, out.hasLimits = f, true
		default:
			return size{}, false
		}
	}
	return out, true
}

// fmtFactor renders a factor exactly, with no trailing zeros, so the token
// of an unchanged size is byte-identical from one observation to the next.
func fmtFactor(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

// noteSize records a size transition when the resource's billable size
// differs from the one the transitions already put in force at `at`. The
// first observation seeds the list at the resource's creation, so a resource
// that never resizes carries exactly one transition, at a time HourSlices
// never splits on — its output is byte-identical to having no transitions.
// Callers hold c.mu.
func (c *PlatformCollector) noteSize(tr *trackedResource, at time.Time) {
	shape := shapeOf(tr)
	if len(tr.Transitions) == 0 {
		start := tr.Created
		if start.IsZero() || start.After(at) {
			start = at
		}
		tr.Transitions = []window.Transition{{At: start.UTC(), Flavor: shape, Source: "created"}}
		return
	}
	if _, cur := window.StateAt(at, window.Lifecycle{}, tr.Transitions); cur == shape {
		return
	}
	tr.Transitions = append(tr.Transitions, window.Transition{At: at.UTC(), Flavor: shape, Source: "observed"})
	if n := len(tr.Transitions); n > maxPlatformTransitions {
		tr.Transitions = append([]window.Transition(nil), tr.Transitions[n-maxPlatformTransitions:]...)
	}
}

// resourceIDOf is the ledger's resource id of a record key: the key itself,
// without the "@<n>" suffix of a record an owner change archived
// (closeOwner), so a machine keeps one id across its owners.
func resourceIDOf(key string) string {
	id, _, _ := strings.Cut(key, "@")
	return id
}

// orgSource finds — or auto-creates — the customer's per-Organization
// platform source (one cost_source per Organization).
func (c *PlatformCollector) orgSource(ctx context.Context, cust store.Customer) (store.CostSource, error) {
	srcs, err := c.Repo.ListSources(ctx, store.OperatorScope, cust.ID)
	if err != nil {
		return store.CostSource{}, err
	}
	for _, s := range srcs {
		if s.Kind == SourceKindOrg {
			return s, nil
		}
	}
	slug := cust.Slug
	if cust.OrgSlug != nil && *cust.OrgSlug != "" {
		slug = *cust.OrgSlug
	}
	src, _, err := c.Repo.UpsertSource(ctx, cust.ID, SourceKindOrg, "", slug)
	if err != nil {
		return store.CostSource{}, fmt.Errorf("auto-create platform source: %w", err)
	}
	// A DISABLED source is a decommission the operator asked for: never
	// re-verify it here, and never collect into it (EmitOrg stops on it).
	if src.Status != "verified" && src.Status != store.StatusDisabled {
		if err := c.Repo.SetSourceVerified(ctx, src.ID, ""); err != nil {
			return store.CostSource{}, err
		}
	}
	return src, nil
}

// prune drops resources whose whole life has been emitted: deleted more
// than two reconciliation passes ago, so the final partial hour was written.
func (c *PlatformCollector) prune(now time.Time) {
	cutoff := now.Add(-2 * c.reconcile())
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, tr := range c.res {
		if !tr.Deleted.IsZero() && tr.Deleted.Before(cutoff) {
			delete(c.res, k)
		}
	}
}
