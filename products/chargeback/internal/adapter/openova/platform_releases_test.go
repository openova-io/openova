package openova

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/products/chargeback/internal/metrics"
)

const dnsImage = "registry.example/proxy-dockerhub/coredns/coredns:1.11.3"

func labelled[T metav1.Object](obj T, labels map[string]string) T {
	obj.SetLabels(labels)
	return obj
}

// ownedBy sets the controller of an object: "<apiVersion>/<Kind>/<name>".
func ownedBy[T metav1.Object](obj T, owner string) T {
	i := strings.LastIndex(owner, "/")
	j := strings.LastIndex(owner[:i], "/")
	yes := true
	obj.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: owner[:j], Kind: owner[j+1 : i], Name: owner[i+1:], Controller: &yes}})
	return obj
}

// helmRelease is a HelmRelease of the acme namespace with the objects
// ("<name>_<group>_<Kind>") helm-controller recorded for it.
func helmRelease(name, chart string, inventory ...string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease",
		"metadata": map[string]any{"name": name, "namespace": "acme"},
		"spec":     map[string]any{"chart": map[string]any{"spec": map[string]any{"chart": chart}}},
	}}
	var entries []any
	for _, id := range inventory {
		entries = append(entries, map[string]any{"id": "acme_" + id, "v": "v1"})
	}
	if entries != nil {
		_ = unstructured.SetNestedSlice(u.Object, entries, "status", "inventory", "entries")
	}
	return u
}

func withField(u *unstructured.Unstructured, value any, path ...string) *unstructured.Unstructured {
	if err := unstructured.SetNestedField(u.Object, value, path...); err != nil {
		panic(err)
	}
	return u
}

// orgReleases are the releases of one Organization: what the platform writes
// for every one, and three the customer ordered. The customer's `odd` release
// was given names that begin like the platform's.
func orgReleases() []*unstructured.Unstructured {
	dns := map[string]any{"image": dnsImage, "resources": map[string]any{
		"requests": map[string]any{"cpu": "20m", "memory": "64Mi"},
		"limits":   map[string]any{"cpu": "1000m", "memory": "170Mi"},
	}}
	return []*unstructured.Unstructured{
		withField(helmRelease("vcluster", "vcluster", "vcluster_apps_StatefulSet"), dns,
			"spec", "values", "vcluster", "controlPlane", "coredns", "deployment"),
		helmRelease("bp-keycloak", "bp-keycloak", "bp-keycloak_apps_StatefulSet", "bp-keycloak-postgresql_apps_StatefulSet"),
		helmRelease("bp-agenity", "bp-agenity", "bp-agenity_apps_StatefulSet", "bp-agenity-pods_apps_Deployment", "oidc-gate-agenity-acme_apps_Deployment", "bp-agenity-notes__PersistentVolumeClaim"),
		withField(helmRelease("bp-kagent", "bp-kagent", "kagent-controller_apps_Deployment", "bp-kagent-postgres_postgresql.cnpg.io_Cluster"),
			"bp-kagent-acme", "spec", "releaseName"),
		helmRelease("blog-rtz-a", "bp-wordpress-tenant", "blog_apps_Deployment", "blog-pg_postgresql.cnpg.io_Cluster", "blog-files__PersistentVolumeClaim"),
		helmRelease("sso-rtz-a", "bp-keycloak", "sso-rtz-a-keycloak_apps_StatefulSet"),
		helmRelease("odd-rtz-a", "bp-shop", "bp-keycloak-mine_apps_StatefulSet", "kagent-controller-mine_apps_Deployment", "vcluster-report_batch_CronJob"),
	}
}

// workload is one pod or volume of the acme namespace.
type workload struct {
	what, name, owner string
	volume            bool
}

var platformWorkloads = []workload{
	{"control plane", "vcluster-0", "apps/v1/StatefulSet/vcluster", false},
	{"control plane's volume", "data-vcluster-0", "", true},
	{"sign-in service", "bp-keycloak-0", "apps/v1/StatefulSet/bp-keycloak", false},
	{"sign-in database", "bp-keycloak-postgresql-0", "apps/v1/StatefulSet/bp-keycloak-postgresql", false},
	{"sign-in database's volume", "data-bp-keycloak-postgresql-0", "", true},
	{"agent workspace", "bp-agenity-0", "apps/v1/StatefulSet/bp-agenity", false},
	{"agent workspace's volume", "home-bp-agenity-0", "", true},
	{"agent spawner", "bp-agenity-pods-6f7d-x2", "apps/v1/ReplicaSet/bp-agenity-pods-6f7d", false},
	{"gate", "oidc-gate-agenity-acme-5d8-q2", "apps/v1/ReplicaSet/oidc-gate-agenity-acme-5d8", false},
	{"agent runtime", "kagent-controller-7c9-aa", "apps/v1/ReplicaSet/kagent-controller-7c9", false},
	{"runtime database", "bp-kagent-postgres-1", "postgresql.cnpg.io/v1/Cluster/bp-kagent-postgres", false},
	{"runtime database's volume", "bp-kagent-postgres-1", "postgresql.cnpg.io/v1/Cluster/bp-kagent-postgres", true},
	{"runtime database's first Job", "bp-kagent-postgres-1-initdb-z", "batch/v1/Job/bp-kagent-postgres-1-initdb", false},
	{"sign-in service's install Job", "bp-keycloak-config-cli-z", "batch/v1/Job/bp-keycloak-config-cli", false},
}

// recordedPlatformVolume is found in an inventory alone.
var recordedPlatformVolume = workload{"a recorded volume", "bp-agenity-notes", "", true}

var customerWorkloads = []workload{
	{"website", "blog-7d4-k2", "apps/v1/ReplicaSet/blog-7d4", false},
	{"website's volume", "blog-files", "", true},
	{"website's database", "blog-pg-1", "postgresql.cnpg.io/v1/Cluster/blog-pg", false},
	{"website's database volume", "blog-pg-1", "postgresql.cnpg.io/v1/Cluster/blog-pg", true},
	{"ordered sign-in service", "sso-rtz-a-keycloak-0", "apps/v1/StatefulSet/sso-rtz-a-keycloak", false},
	{"set named like the platform's", "bp-keycloak-mine-0", "apps/v1/StatefulSet/bp-keycloak-mine", false},
	{"its volume", "data-bp-keycloak-mine-0", "", true},
	{"its volume with a template named like the platform's", "bp-keycloak-postgresql-bp-keycloak-mine-0", "", true},
	{"Deployment named like the platform's", "kagent-controller-mine-7c9-aa", "apps/v1/ReplicaSet/kagent-controller-mine-7c9", false},
	{"CronJob named like the platform's", "vcluster-report-28-x", "batch/v1/Job/vcluster-report-28", false},
	{"its install Job", "bp-keycloak-mine-setup-z", "batch/v1/Job/bp-keycloak-mine-setup", false},
	{"a pod nothing owns", "bp-keycloak-9", "", false},
	{"a pod no record explains", "thing-0", "apps/v1/StatefulSet/thing", false},
}

// labelSets: the names the platform uses, a customer's, and none.
var labelSets = map[string]map[string]string{
	"no labels": nil,
	"the platform's labels": {
		"app": "vcluster", "release": "vcluster",
		"app.kubernetes.io/instance": "bp-keycloak", "app.kubernetes.io/name": "bp-agenity",
		"catalyst.openova.io/blueprint": "bp-kagent", "cnpg.io/cluster": "bp-kagent-postgres",
	},
	"a customer's labels": {"app": "shop", "app.kubernetes.io/instance": "blog-rtz-a", "app.kubernetes.io/name": "wordpress", "cnpg.io/cluster": "blog-pg"},
}

var testNoon = time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

// releaseCollector is a collector that knows the acme namespace and releases.
func releaseCollector(releases ...*unstructured.Unstructured) (*PlatformCollector, *fakeRepo) {
	repo := newFakeRepo()
	repo.addActiveCustomer("acme")
	c := &PlatformCollector{Repo: repo, Metrics: metrics.New(), Now: func() time.Time { return testNoon }}
	c.SetOverheadOrg("sov")
	c.ObserveNamespace(orgNamespace("acme"))
	for _, r := range releases {
		c.ObserveRelease(r)
	}
	return c, repo
}

// observe shows w in namespace ns and reports whether it is metered there.
func observe(c *PlatformCollector, ns string, w workload, labels map[string]string) bool {
	created := testNoon.Add(-90 * time.Minute)
	uid := "u-" + ns + "-" + strings.ReplaceAll(w.what, " ", "-")
	var tracked bool
	if w.volume {
		pvc := labelled(testPVC(ns, w.name, uid, created, "5Gi"), labels)
		if w.owner != "" {
			ownedBy(pvc, w.owner)
		}
		c.ObservePVC(pvc)
		_, tracked = c.res["pvc/"+uid]
		return tracked
	}
	pod := labelled(testPod(ns, w.name, uid, created, "500m", "1Gi"), labels)
	if w.owner != "" {
		ownedBy(pod, w.owner)
	}
	c.ObservePod(pod)
	_, tracked = c.res["pod/"+uid]
	return tracked
}

// TestBillReadsThePlatformsReleases: a workload of each kind is on its side of
// the bill whatever labels it wears.
func TestBillReadsThePlatformsReleases(t *testing.T) {
	for set, labels := range labelSets {
		t.Run(set, func(t *testing.T) {
			c, repo := releaseCollector(orgReleases()...)
			for _, w := range append([]workload{recordedPlatformVolume}, platformWorkloads...) {
				if observe(c, "acme", w, labels) {
					t.Errorf("%s (%s) is the platform's and is metered for the customer", w.what, w.name)
				}
			}
			for _, w := range customerWorkloads {
				if !observe(c, "acme", w, labels) {
					t.Errorf("%s (%s) is the customer's and is not metered", w.what, w.name)
				}
			}
			if _, err := c.EmitOrg(context.Background(), "acme"); err != nil {
				t.Fatal(err)
			}
			cust, _ := repo.customerBySlug("acme")
			billed := map[string]bool{}
			for _, r := range repo.usageRecords(repo.sourcesOf(cust.ID)[0].ID) {
				billed[r.ResourceID] = true
			}
			if len(billed) != len(customerWorkloads) {
				t.Errorf("%d resources on the bill, want the customer's %d: %v", len(billed), len(customerWorkloads), billed)
			}
		})
	}
}

// TestReleaseWithoutAnInventory: until a release has ended its first install
// it records its name alone, and the platform's workloads are off the bill
// already. A customer's release still tells its own by the longer name.
func TestReleaseWithoutAnInventory(t *testing.T) {
	var releases []*unstructured.Unstructured
	for _, r := range orgReleases() {
		if platformReleases[r.GetName()].charts != nil {
			unstructured.RemoveNestedField(r.Object, "status")
		}
		releases = append(releases, r)
	}
	c, _ := releaseCollector(releases...)
	for _, w := range platformWorkloads {
		if observe(c, "acme", w, nil) {
			t.Errorf("%s (%s) is the platform's and is metered for the customer", w.what, w.name)
		}
	}
	for _, w := range customerWorkloads {
		if strings.HasPrefix(w.name, "bp-keycloak-postgresql-") {
			continue
		}
		if !observe(c, "acme", w, nil) {
			t.Errorf("%s (%s) is the customer's and is not metered", w.what, w.name)
		}
	}
}

// TestReleaseIsThePlatformsByNameAndChart: a chart of the platform's list
// ordered from the catalog, or a release that only has the name, is the
// customer's; a release that installs into the virtual cluster says nothing
// about the namespace.
func TestReleaseIsThePlatformsByNameAndChart(t *testing.T) {
	kc := workload{"sign-in service", "bp-keycloak-0", "apps/v1/StatefulSet/bp-keycloak", false}
	inv := "bp-keycloak_apps_StatefulSet"
	for name, tc := range map[string]struct {
		release *unstructured.Unstructured
		billed  bool
	}{
		"name and chart":               {helmRelease("bp-keycloak", "bp-keycloak", inv), false},
		"another chart":                {helmRelease("bp-keycloak", "bp-shop", inv), true},
		"another name":                 {helmRelease("bp-keycloak-rtz-a", "bp-keycloak", inv), true},
		"inside the virtual cluster":   {withField(helmRelease("bp-keycloak", "bp-keycloak", inv), map[string]any{"secretRef": map[string]any{"name": "k"}}, "spec", "kubeConfig"), true},
		"objects of another namespace": {withField(helmRelease("bp-shop", "bp-shop"), []any{map[string]any{"id": "other_" + inv}}, "status", "inventory", "entries"), true},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := releaseCollector(tc.release)
			if got := observe(c, "acme", kc, nil); got != tc.billed {
				t.Errorf("metered = %v, want %v", got, tc.billed)
			}
		})
	}
}

// TestEqualNamesAreTheCustomers: where the names say as much for the platform
// as for the customer, the workload is billed, whatever order they are read in.
func TestEqualNamesAreTheCustomers(t *testing.T) {
	for range 50 {
		c, _ := releaseCollector(helmRelease("bp-keycloak", "bp-keycloak"), helmRelease("shop-rtz-a", "bp-shop", "bp-keycloak__ConfigMap"))
		if !observe(c, "acme", workload{"Job", "bp-keycloak-setup-z", "batch/v1/Job/bp-keycloak-setup", false}, nil) {
			t.Fatal("an equal match took the workload off the bill")
		}
	}
}

// TestRecordOutlivesItsRelease: helm-controller empties the inventory of a
// release it uninstalls while the last pods and the volumes still stand.
func TestRecordOutlivesItsRelease(t *testing.T) {
	c, _ := releaseCollector(helmRelease("bp-newapi", "bp-newapi", "gateway_apps_Deployment"))
	if c.ObserveRelease(helmRelease("bp-newapi", "bp-newapi")) {
		t.Error("an emptied inventory changed the record")
	}
	if observe(c, "acme", workload{"gateway", "gateway-1-a", "apps/v1/ReplicaSet/gateway-1", false}, nil) {
		t.Error("the last pod of an uninstalled platform release is metered for the customer")
	}
}

// TestTheSovereignsOwnLineCountsThePlatform: the platform-overhead line keeps
// every workload, or it could not reconcile to the cloud total (#6850).
func TestTheSovereignsOwnLineCountsThePlatform(t *testing.T) {
	c, _ := releaseCollector()
	c.ObserveNamespace(ns("mgmt", nil))
	c.ObserveNamespace(ns("sov", map[string]string{orgLabel: "sov"}))
	for _, r := range orgReleases() {
		for _, namespace := range []string{"mgmt", "sov"} {
			r := r.DeepCopy()
			r.SetNamespace(namespace)
			c.ObserveRelease(r)
		}
	}
	for _, namespace := range []string{"mgmt", "sov"} {
		for _, w := range platformWorkloads {
			if !observe(c, namespace, w, labelSets["the platform's labels"]) {
				t.Errorf("%s/%s is not on the Sovereign's own line", namespace, w.name)
			}
		}
	}
}

// synced is a pod the syncer carried down from the virtual namespace vns.
func synced(name, vns, image, cpu, mem string, labels map[string]string) *corev1.Pod {
	l := map[string]string{vclusterManagedByLabel: "vcluster", vclusterNamespaceLabel: vns}
	for k, v := range labels {
		l[k] = v
	}
	pod := labelled(testPod("acme", name, name, testNoon.Add(-time.Hour), cpu, mem), l)
	ct := &pod.Spec.Containers[0]
	ct.Image = image
	ct.Resources.Limits = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("170Mi")}
	return pod
}

// TestSyncedWorkloadIsTheCustomers: what comes from the vCluster is billed
// under any labels and from any virtual namespace, but for the vCluster's own
// DNS server.
func TestSyncedWorkloadIsTheCustomers(t *testing.T) {
	c, _ := releaseCollector(orgReleases()...)
	metered := func(p *corev1.Pod) bool {
		c.ObservePod(p)
		_, ok := c.res["pod/"+p.Name]
		return ok
	}
	unbounded := synced("dns-unbounded", "kube-system", dnsImage, "20m", "64Mi", nil)
	unbounded.Spec.Containers[0].Resources.Limits = nil
	two := synced("dns-two", "kube-system", dnsImage, "20m", "64Mi", nil)
	two.Spec.Containers = append(two.Spec.Containers, corev1.Container{Name: "more", Image: "shop:1"})
	helper := synced("dns-helper", "kube-system", dnsImage, "20m", "64Mi", nil)
	helper.Spec.InitContainers = []corev1.Container{{Name: "first", Image: "shop:1"}}
	for _, p := range []*corev1.Pod{
		synced("shop", "shop", "shop:1", "2", "4Gi", labelSets["the platform's labels"]),
		synced("system", "kube-system", "shop:1", "20m", "64Mi", map[string]string{"k8s-app": "vcluster-kube-dns"}),
		synced("dns-elsewhere", "shop", dnsImage, "20m", "64Mi", nil),
		synced("dns-larger", "kube-system", dnsImage, "2", "64Mi", nil),
		unbounded, two, helper,
	} {
		if !metered(p) {
			t.Errorf("%s is the customer's and is not metered", p.Name)
		}
	}
	volume := labelled(testPVC("acme", "data-vcluster-0", "synced-volume", testNoon.Add(-time.Hour), "5Gi"),
		map[string]string{vclusterManagedByLabel: "vcluster", vclusterNamespaceLabel: "kube-system"})
	c.ObservePVC(volume)
	if _, ok := c.res["pvc/synced-volume"]; !ok {
		t.Error("a synced volume is the customer's and is not metered")
	}

	// The DNS server and its successor; a third is not the platform's.
	dns := func(name string) *corev1.Pod { return synced(name, "kube-system", dnsImage, "20m", "64Mi", nil) }
	if metered(dns("dns-1")) || metered(dns("dns-2")) || metered(dns("dns-1")) {
		t.Error("the vCluster's own DNS server is metered for the customer")
	}
	if !metered(dns("dns-3")) {
		t.Error("a third DNS server is not metered")
	}
	// One goes, one finishes: each makes room, and neither lands on the bill.
	c.ObservePodDeleted(dns("dns-1"))
	if metered(dns("dns-4")) {
		t.Error("the successor of a deleted DNS server is metered")
	}
	done := dns("dns-2")
	done.Status.Phase = corev1.PodFailed
	for _, p := range []*corev1.Pod{done, done, dns("dns-5")} {
		if metered(p) {
			t.Errorf("%s, a finished DNS server or its successor, is metered", p.Name)
		}
	}
}

// TestVirtualMachineIsTheCustomers: no release of the platform holds a virtual
// machine, so one that wears the platform's labels is billed.
func TestVirtualMachineIsTheCustomers(t *testing.T) {
	c, _ := releaseCollector(orgReleases()...)
	u := vmObject("acme", "bp-keycloak", "vm-1", testNoon.Add(-time.Hour), "s6.large.2", 40, nil, "Running")
	u.SetLabels(map[string]string{vmBlueprintLabel: vmBlueprint, "app.kubernetes.io/instance": "bp-keycloak", "app": "vcluster"})
	if err := c.ObserveVM(u); err != nil {
		t.Fatal(err)
	}
	if c.res["vm/vm-1"] == nil {
		t.Error("the virtual machine is not metered")
	}
}

// TestReleasesAreReadBeforeAnythingIsWritten: the real informer path. The
// releases answer late: until then nothing is written and no source is
// stamped; afterwards the customer's pod is billed from its creation and the
// platform's never. A release that arrives later takes its pod off the meters.
func TestReleasesAreReadBeforeAnythingIsWritten(t *testing.T) {
	created := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Hour)
	kc := ownedBy(testPod("acme", "bp-keycloak-0", "kc", created, "1", "2Gi"), "apps/v1/StatefulSet/bp-keycloak")
	late := ownedBy(testPod("acme", "bp-openclaw-1-a", "late", created, "1", "2Gi"), "apps/v1/ReplicaSet/bp-openclaw-1")
	client := k8sfake.NewSimpleClientset(orgNamespace("acme"), kc, late, testPod("acme", "web-0", "web", created, "1", "2Gi"))
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{vmGVR: "VirtualMachineList", helmReleaseGVR: "HelmReleaseList"},
		withField(helmRelease("bp-keycloak", "bp-keycloak", "bp-keycloak_apps_StatefulSet"), "value", "spec", "values", "smtp"))
	open := make(chan struct{})
	dyn.PrependReactor("list", "helmreleases", func(clienttesting.Action) (bool, runtime.Object, error) {
		<-open
		return false, nil, nil
	})
	repo := newFakeRepo()
	cust := repo.addActiveCustomer("acme")
	c := &PlatformCollector{Client: client, Dyn: dyn, Repo: repo, Metrics: metrics.New(), Debounce: 20 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)

	time.Sleep(300 * time.Millisecond)
	if n := len(repo.sourcesOf(cust.ID)); n != 0 {
		t.Fatalf("%d sources written before the releases were read", n)
	}
	close(open)
	first := func() map[string]time.Time {
		out := map[string]time.Time{}
		for _, src := range repo.sourcesOf(cust.ID) {
			for _, r := range repo.usageRecords(src.ID) {
				if at, ok := out[r.ResourceID]; !ok || r.WindowStart.Before(at) {
					out[r.ResourceID] = r.WindowStart
				}
			}
		}
		return out
	}
	waitFor(t, 10*time.Second, "usage after the releases were read", func() bool { return len(first()) > 0 })
	got := first()
	if at := got["pod/web"]; !at.Equal(created) {
		t.Errorf("the customer's pod is billed from %v, want its creation %v", at, created)
	}
	if _, billed := got["pod/kc"]; billed {
		t.Error("the platform's pod is on the bill")
	}

	tracked := func(key string) bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		_, ok := c.res[key]
		return ok
	}
	if !tracked("pod/late") {
		t.Fatal("vacuity: a pod no record explains is not metered")
	}
	if _, err := dyn.Resource(helmReleaseGVR).Namespace("acme").Create(ctx, helmRelease("bp-openclaw", "bp-openclaw"), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 10*time.Second, "the pod to leave the meters", func() bool { return !tracked("pod/late") })
}

// TestTrimReleaseKeepsNoValues: the values of the releases stay out of memory,
// but for the vCluster's, whose DNS server is read from them.
func TestTrimReleaseKeepsNoValues(t *testing.T) {
	for _, r := range orgReleases() {
		if r.GetName() != vclusterRelease {
			withField(r, "x", "spec", "values", "secret")
		}
		want := readRelease(r.DeepCopy())
		out, err := trimRelease(r)
		if err != nil {
			t.Fatal(err)
		}
		u := out.(*unstructured.Unstructured)
		if _, kept, _ := unstructured.NestedMap(u.Object, "spec", "values"); kept != (u.GetName() == vclusterRelease) {
			t.Errorf("%s: values kept = %v", u.GetName(), kept)
		}
		if got := readRelease(u); len(got.names) != len(want.names) || got.platform != want.platform || (got.dns == nil) != (want.dns == nil) {
			t.Errorf("%s: read %+v after the trim, want %+v", u.GetName(), got, want)
		}
	}
}
