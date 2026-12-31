package openova

import (
	"context"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/tools/cache"

	"github.com/openova-io/openova/products/chargeback/internal/adapter/openova/platformscope"
)

// ─── What the platform runs for an Organization is not its usage ────────────
//
// The platform delivers every Organization with releases nobody chose from the
// catalog: its vCluster, its Keycloak, its agent runtime, its agent workspace
// and, where they still run, the retired gateway and proxy shell.
// They stand in the Organization's own host namespace beside the releases the
// customer ordered. The org-controller keeps them out of the plan's quota
// (core/controllers/organization/internal/gitops/platform_scope.go) and the
// meters keep them off the bill. The Sovereign's own Organization, the
// platform-overhead line, counts everything, so that it reconciles to the
// cloud total (#6850).
//
// Which side an object is on is read from the platform's own records, the
// HelmReleases of the namespace, never from a label or a name on the workload:
//
//   - a release is the platform's by its chart and by where that chart comes
//     from (platformCharts), whatever the release is called: the agent
//     workspace is `bp-agenity` in an older Organization and `agenity-rtz-a`
//     in one made today. Every HelmRelease is written by the platform; a
//     customer writes Applications;
//   - the application-controller labels the release of an Application with the
//     Application's name. A chart the platform gives as an Application is then
//     the platform's for ONE Application of the namespace, the oldest by the
//     API server's own time. A second one, and any other chart ordered as an
//     Application, is the customer's;
//   - helm-controller records in status.inventory every object it installed. A
//     pod or volume belongs to the release that recorded the object that owns
//     it;
//   - an inventory holds no hook, no object made at run time, and nothing
//     before the first install ends. For those the owner's name is compared
//     with the names of ALL releases of the namespace and the longest wins; an
//     equal length is the customer's;
//   - what no record explains is the customer's.
//
// Everything the vCluster syncer carries down is the customer's, whatever it
// is called and whatever virtual namespace it is in: the syncer stamps
// vclusterManagedByLabel on it and a customer cannot take that off. The one
// exception is the vCluster's own DNS server (ownDNS).
const (
	vclusterManagedByLabel      = "vcluster.loft.sh/managed-by"
	vclusterNamespaceLabel      = "vcluster.loft.sh/namespace"
	vclusterObjectNamespaceAnno = "vcluster.loft.sh/object-namespace"
	vclusterSystemNamespace     = "kube-system"

	// orderedLabel names the Application a release was rendered from;
	// orderedLabelByRegion is the same on a release of the renderer without a
	// topology (core/controllers/application/internal/render, pkg/render).
	orderedLabel         = "catalyst.openova.io/app"
	orderedLabelByRegion = "catalyst.openova.io/application"

	// ownDNSPods is how many pods of a namespace may be the vCluster's own DNS
	// server at one time: the one it runs, and the one replacing it.
	ownDNSPods = 2

	// releaseWarnEvery is how often the wait for the release records is logged.
	releaseWarnEvery = 30 * time.Second
	// releasesUnreadMetric counts those log lines: while it grows, no usage of
	// any Organization is written.
	releasesUnreadMetric = "chargeback_platform_releases_unread_total"
)

var helmReleaseGVR = schema.GroupVersionResource{Group: "helm.toolkit.fluxcd.io", Version: "v2", Resource: "helmreleases"}

// platformChart is a chart the platform installs for every Organization.
type platformChart struct {
	// application: the platform gives it as an Application too.
	application bool
	// dns: its values hold the vCluster's own DNS server.
	dns bool
	// fixed are the names the chart gives that do not begin with the release's.
	fixed []string
}

var platformCharts = map[string]platformChart{
	"vcluster":    {dns: true},
	"bp-vcluster": {dns: true},
	"bp-keycloak": {},
	"bp-kagent":   {fixed: []string{"kagent-controller", "bp-kagent-postgres"}},
	"bp-agenity":  {application: true, fixed: []string{"oidc-gate-agenity"}},
	"bp-newapi":   {application: true},
	"bp-openclaw": {application: true},
}

// platformChartOf is the chart of a release when it is one of platformCharts
// from a source of the platform, else "". A source in the Organization's own
// namespace is not the platform's, and neither is a Git repository an
// Application's Blueprint names: only the platform writes a HelmRepository.
func platformChartOf(u *unstructured.Unstructured) string {
	at := func(path ...string) string {
		v, _, _ := unstructured.NestedString(u.Object, append([]string{"spec", "chart", "spec"}, path...)...)
		return v
	}
	chart, from := at("chart"), at("sourceRef", "namespace")
	if _, listed := platformCharts[chart]; !listed || from == "" || from == u.GetNamespace() {
		return ""
	}
	if orderedAs(u) != "" && at("sourceRef", "kind") != "HelmRepository" {
		return ""
	}
	return chart
}

// orderedAs is the Application a release was rendered from, "" for a release
// the platform wrote itself.
func orderedAs(u *unstructured.Unstructured) string {
	if app := u.GetLabels()[orderedLabel]; app != "" {
		return app
	}
	return u.GetLabels()[orderedLabelByRegion]
}

// holdsDNS reports whether u is the Organization's own vCluster release.
func holdsDNS(u *unstructured.Unstructured) bool {
	return platformCharts[platformChartOf(u)].dns && orderedAs(u) == ""
}

// releaseRecord is what one HelmRelease says about its namespace.
type releaseRecord struct {
	chart       string // platformChartOf
	application string // orderedAs
	created     int64
	gone        bool            // the HelmRelease was deleted
	platform    bool            // set by settleSides
	names       []string        // the release's name and its objects'
	objects     map[string]bool // objectKey of every object in the inventory
	sets        []string        // the StatefulSets among them
	dns         *corev1.Container
}

func objectKey(group, kind, name string) string { return group + "/" + kind + "/" + name }

// readRelease reads a HelmRelease; nil when the release installs into the
// virtual cluster, whose pods are the syncer's.
func readRelease(u *unstructured.Unstructured) *releaseRecord {
	if _, remote, _ := unstructured.NestedMap(u.Object, "spec", "kubeConfig"); remote {
		return nil
	}
	r := &releaseRecord{
		chart: platformChartOf(u), application: orderedAs(u), created: u.GetCreationTimestamp().Unix(),
		objects: map[string]bool{},
	}
	name, _, _ := unstructured.NestedString(u.Object, "spec", "releaseName")
	if name == "" {
		name = u.GetName()
	}
	r.names = append(r.names, name)
	entries, _, _ := unstructured.NestedSlice(u.Object, "status", "inventory", "entries")
	for _, e := range entries {
		m, _ := e.(map[string]any)
		id, _ := m["id"].(string)
		// <namespace>_<name>_<group>_<kind>
		p := strings.Split(id, "_")
		if len(p) != 4 || p[0] != u.GetNamespace() {
			continue
		}
		r.names = append(r.names, p[1])
		r.objects[objectKey(p[2], p[3], p[1])] = true
		if p[3] == "StatefulSet" {
			r.sets = append(r.sets, p[1])
		}
	}
	if holdsDNS(u) {
		r.dns = recordedDNS(u)
	}
	return r
}

// called are the names a workload of the release may begin with.
func (r *releaseRecord) called() []string {
	if !r.platform {
		return r.names
	}
	return append(slices.Clone(platformCharts[r.chart].fixed), r.names...)
}

// settleSides decides which releases of a namespace are the platform's and
// reports whether that changed for one of them. An Application is as old as its
// oldest release, also a deleted one. When its last release is deleted, the
// next Application takes the place; a deleted release keeps its own side for
// the pods it leaves behind.
func settleSides(releases map[string]*releaseRecord) (changed bool) {
	age := func(r *releaseRecord) int64 {
		oldest := r.created
		for _, o := range releases {
			if o.chart == r.chart && o.application == r.application {
				oldest = min(oldest, o.created)
			}
		}
		return oldest
	}
	first := map[string]*releaseRecord{} // by chart
	for _, r := range releases {
		if r.application == "" || r.gone || !platformCharts[r.chart].application {
			continue
		}
		f := first[r.chart]
		if f == nil || age(r) < age(f) || age(r) == age(f) && r.application < f.application {
			first[r.chart] = r
		}
	}
	for _, r := range releases {
		if r.gone {
			continue
		}
		platform := r.chart != ""
		if platform && r.application != "" {
			f := first[r.chart]
			platform = f != nil && f.application == r.application
		}
		changed = changed || platform != r.platform
		r.platform = platform
	}
	return changed
}

// recordedDNS is the DNS server's container as the platform wrote it into the
// vCluster's release; nil when image or size is not recorded.
func recordedDNS(u *unstructured.Unstructured) *corev1.Container {
	at := []string{"spec", "values", "vcluster", "controlPlane", "coredns", "deployment"}
	image, _, _ := unstructured.NestedString(u.Object, append(slices.Clone(at), "image")...)
	if image == "" {
		return nil
	}
	ct := &corev1.Container{Image: image}
	for part, into := range map[string]*corev1.ResourceList{"requests": &ct.Resources.Requests, "limits": &ct.Resources.Limits} {
		*into = corev1.ResourceList{}
		for _, res := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
			s, _, _ := unstructured.NestedString(u.Object, append(slices.Clone(at), "resources", part, string(res))...)
			q, err := resource.ParseQuantity(s)
			if err != nil {
				return nil
			}
			(*into)[res] = q
		}
	}
	return ct
}

// ObserveRelease records a HelmRelease and reports whether the record of its
// namespace changed. A release that is uninstalled loses its inventory before
// its last pods are gone, so the last inventory holds; for the same reason a
// deleted HelmRelease keeps its record.
func (c *PlatformCollector) ObserveRelease(u *unstructured.Unstructured) (changed bool) {
	c.init()
	r := readRelease(u)
	c.mu.Lock()
	defer c.mu.Unlock()
	ns := u.GetNamespace()
	prev := c.releases[ns][u.GetName()]
	if r == nil {
		delete(c.releases[ns], u.GetName())
		return settleSides(c.releases[ns]) || prev != nil
	}
	if prev != nil {
		r.platform = prev.platform
		if prev.chart == r.chart && prev.application == r.application && len(r.objects) == 0 {
			r.names, r.objects, r.sets = prev.names, prev.objects, prev.sets
		}
	}
	if c.releases[ns] == nil {
		c.releases[ns] = map[string]*releaseRecord{}
	}
	c.releases[ns][u.GetName()] = r
	return settleSides(c.releases[ns]) || !reflect.DeepEqual(prev, r)
}

// ObserveReleaseDeleted keeps the record of a deleted HelmRelease and reports
// whether another release of its namespace changed sides.
func (c *PlatformCollector) ObserveReleaseDeleted(u *unstructured.Unstructured) (changed bool) {
	c.init()
	c.mu.Lock()
	defer c.mu.Unlock()
	releases := c.releases[u.GetNamespace()]
	if r := releases[u.GetName()]; r != nil {
		r.gone = true
	}
	return settleSides(releases)
}

// overheadExcluded decides, for a pod or volume in a namespace attributed to
// org, whether the platform runs it for the Organization, so that it stays off
// the customer's meters. An agent pod works for the customer although the
// agent workspace starts it (platformscope). Callers hold c.mu.
func (c *PlatformCollector) overheadExcluded(org string, obj metav1.Object) bool {
	if org == c.overheadOrg || slices.Contains(platformscope.CustomerComponents(), obj.GetLabels()[platformscope.ComponentLabel]) {
		return false
	}
	if _, synced := obj.GetLabels()[vclusterManagedByLabel]; synced {
		pod, ok := obj.(*corev1.Pod)
		return ok && c.ownDNS(pod)
	}
	releases := c.releases[obj.GetNamespace()]
	_, volume := obj.(*corev1.PersistentVolumeClaim)
	owner := metav1.GetControllerOf(obj)
	if owner == nil {
		if !volume {
			return false
		}
		if releaseOf(releases, func(r *releaseRecord) int {
			if r.objects[objectKey("", "PersistentVolumeClaim", obj.GetName())] {
				return 1
			}
			return 0
		}) == platformSide {
			return true
		}
		// The claim of a StatefulSet has no owner: <template>-<set>-<ordinal>.
		claim := strings.TrimRight(obj.GetName(), "0123456789")
		if side := releaseOf(releases, func(r *releaseRecord) int {
			return longest(r.sets, func(set string) bool { return strings.HasSuffix(claim, "-"+set+"-") })
		}); side != noSide {
			return side == platformSide
		}
		return releaseOf(releases, func(r *releaseRecord) int {
			return longest(r.called(), func(n string) bool { return strings.Contains("-"+obj.GetName()+"-", "-"+n+"-") })
		}) == platformSide
	}
	keys := ownerKeys(owner)
	if side := releaseOf(releases, func(r *releaseRecord) int {
		if slices.ContainsFunc(keys, func(k string) bool { return r.objects[k] }) {
			return 1
		}
		return 0
	}); side != noSide {
		return side == platformSide
	}
	return releaseOf(releases, func(r *releaseRecord) int {
		return longest(r.called(), func(n string) bool { return strings.HasPrefix(owner.Name+"-", n+"-") })
	}) == platformSide
}

// ownerKeys are the objects a release may have recorded for an owner: the
// owner itself, or the Deployment or CronJob that made it.
func ownerKeys(o *metav1.OwnerReference) []string {
	group, _, found := strings.Cut(o.APIVersion, "/")
	if !found {
		group = ""
	}
	keys := []string{objectKey(group, o.Kind, o.Name)}
	if maker := map[string]string{"ReplicaSet": "Deployment", "Job": "CronJob"}[o.Kind]; maker != "" {
		if i := strings.LastIndex(o.Name, "-"); i > 0 {
			keys = append(keys, objectKey(group, maker, o.Name[:i]))
		}
	}
	return keys
}

type side int

const (
	noSide side = iota
	customerSide
	platformSide
)

// releaseOf is the side of the release that matches best; two equal matches
// are the customer's, and no match is noSide.
func releaseOf(releases map[string]*releaseRecord, match func(*releaseRecord) int) side {
	best, found := 0, noSide
	for _, r := range releases {
		n := match(r)
		switch {
		case n == 0 || n < best:
		case !r.platform:
			best, found = n, customerSide
		case n > best:
			best, found = n, platformSide
		}
	}
	return found
}

// longest is the length of the longest of names that matches.
func longest(names []string, match func(string) bool) (n int) {
	for _, name := range names {
		if len(name) > n && match(name) {
			n = len(name)
		}
	}
	return n
}

// ownDNS reports whether a synced pod is the vCluster's own DNS server. The
// customer can write to that virtual namespace, so the pod is measured against
// the platform's record: the one container, with the recorded image, no larger
// than the recorded size, and no more than ownDNSPods of them. Callers hold
// c.mu.
func (c *PlatformCollector) ownDNS(pod *corev1.Pod) bool {
	if pod.Labels[vclusterNamespaceLabel] != vclusterSystemNamespace && pod.Annotations[vclusterObjectNamespaceAnno] != vclusterSystemNamespace {
		return false
	}
	if len(pod.Spec.Containers) != 1 || len(pod.Spec.InitContainers) != 0 {
		return false
	}
	ct := pod.Spec.Containers[0]
	recorded := false
	for _, r := range c.releases[pod.Namespace] {
		recorded = recorded || r.platform && r.dns != nil && ct.Image == r.dns.Image &&
			within(ct.Resources.Requests, r.dns.Resources.Requests) && within(ct.Resources.Limits, r.dns.Resources.Limits)
	}
	if !recorded {
		return false
	}
	key := resourceKey("pod", pod.Namespace, pod.Name, string(pod.UID))
	held := c.dnsPods[pod.Namespace]
	if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
		// Finished: it makes room for its successor and is not billed now.
		_, billed := c.res[key]
		delete(held, key)
		return !billed
	}
	if !held[key] && len(held) >= ownDNSPods {
		return false
	}
	if held == nil {
		held = map[string]bool{}
		c.dnsPods[pod.Namespace] = held
	}
	held[key] = true
	return true
}

// within reports whether every quantity of the bound is stated and not exceeded.
func within(have, bound corev1.ResourceList) bool {
	for name, most := range bound {
		if q, ok := have[name]; !ok || q.Cmp(most) > 0 {
			return false
		}
	}
	return true
}

// releaseInformer builds the informer over the HelmReleases, or nil when the
// collector has no dynamic client. rescan replays a namespace whose records
// changed. synced reports the initial list handed to the handler.
func (c *PlatformCollector) releaseInformer(rescan func(namespace string)) (factory dynamicinformer.DynamicSharedInformerFactory, synced cache.InformerSynced) {
	if c.Dyn == nil {
		slog.Warn("openova adapter: no dynamic client; the platform's releases are not read and every workload counts as the customer's")
		return nil, nil
	}
	factory = dynamicinformer.NewDynamicSharedInformerFactory(c.Dyn, c.reconcile())
	inf := factory.ForResource(helmReleaseGVR).Informer()
	event := func(obj any) {
		if u, ok := obj.(*unstructured.Unstructured); ok && c.ObserveRelease(u) {
			rescan(u.GetNamespace())
		}
	}
	err := inf.SetTransform(trimRelease)
	if err != nil {
		slog.Warn("openova adapter: the releases are kept whole in memory", "error", err)
	}
	reg, err := inf.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    event,
		UpdateFunc: func(_, obj any) { event(obj) },
		DeleteFunc: func(obj any) {
			if d, ok := obj.(cache.DeletedFinalStateUnknown); ok {
				obj = d.Obj
			}
			if u, ok := obj.(*unstructured.Unstructured); ok && c.ObserveReleaseDeleted(u) {
				rescan(u.GetNamespace())
			}
		},
	})
	if err != nil {
		slog.Error("openova adapter: release handler not added; no usage is written", "error", err)
		return factory, func() bool { return false }
	}
	return factory, reg.HasSynced
}

// trimRelease keeps of a release what readRelease reads: the values of the
// customer's Applications do not stay in this process.
func trimRelease(obj any) (any, error) {
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return obj, nil
	}
	u.SetManagedFields(nil)
	u.SetAnnotations(nil)
	if !holdsDNS(u) {
		unstructured.RemoveNestedField(u.Object, "spec", "values")
	}
	unstructured.RemoveNestedField(u.Object, "status", "history")
	unstructured.RemoveNestedField(u.Object, "status", "conditions")
	return u, nil
}

// waitReleases waits until the releases are read, without a bound: a meter
// that starts before would bill the platform's workloads. Nothing is written
// and no source is stamped as collected meanwhile, so the hours of the wait
// are metered afterwards (platformBackfill). False when ctx ended first.
func (c *PlatformCollector) waitReleases(ctx context.Context, synced cache.InformerSynced) bool {
	for synced != nil {
		wctx, cancel := context.WithTimeout(ctx, releaseWarnEvery)
		ok := cache.WaitForCacheSync(wctx.Done(), synced)
		cancel()
		if ok {
			break
		}
		if ctx.Err() != nil {
			return false
		}
		slog.Error("openova adapter: the platform's releases cannot be read yet; no usage is written until they are", "resource", helmReleaseGVR.String())
		c.Metrics.Inc(releasesUnreadMetric, "Waits of the platform collector for the platform's releases; no usage is written while this grows.", nil, 1)
	}
	return ctx.Err() == nil
}
