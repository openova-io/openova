package openova

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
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

// helmRelease is a HelmRelease of the acme namespace with its chart from the
// platform's source, and the objects ("<name>_<group>_<Kind>") helm-controller
// recorded for it.
func helmRelease(name, chart string, inventory ...string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease",
		"metadata": map[string]any{"name": name, "namespace": "acme"},
		"spec": map[string]any{"chart": map[string]any{"spec": map[string]any{"chart": chart,
			"sourceRef": map[string]any{"kind": "HelmRepository", "name": "openova-catalog", "namespace": "flux-system"}}}},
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

// ordered is a release as the application-controller renders it from the
// Application app, created the given minutes after testNoon.
func ordered(u *unstructured.Unstructured, app string, minute int) *unstructured.Unstructured {
	u.SetLabels(map[string]string{"catalyst.openova.io/app": app})
	u.SetCreationTimestamp(metav1.NewTime(testNoon.Add(time.Duration(minute) * time.Minute)))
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
		ordered(helmRelease("agenity-rtz-a", "bp-agenity", "agenity-rtz-a-bp-agenity_apps_StatefulSet", "agenity-rtz-a-bp-agenity-pods_apps_Deployment", "oidc-gate-agenity-acme_apps_Deployment", "agent-notes__PersistentVolumeClaim"), "agenity", 0),
		withField(helmRelease("bp-kagent", "bp-kagent", "kagent-controller_apps_Deployment", "bp-kagent-postgres_postgresql.cnpg.io_Cluster"),
			"bp-kagent-acme", "spec", "releaseName"),
		ordered(helmRelease("blog-rtz-a", "bp-wordpress-tenant", "blog_apps_Deployment", "blog-pg_postgresql.cnpg.io_Cluster", "blog-files__PersistentVolumeClaim"), "blog", 1),
		ordered(helmRelease("sso-rtz-a", "bp-keycloak", "sso-rtz-a-keycloak_apps_StatefulSet"), "sso", 2),
		ordered(helmRelease("odd-rtz-a", "bp-shop", "bp-keycloak-mine_apps_StatefulSet", "kagent-controller-mine_apps_Deployment", "vcluster-report_batch_CronJob"), "odd", 3),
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
	{"agent workspace", "agenity-rtz-a-bp-agenity-0", "apps/v1/StatefulSet/agenity-rtz-a-bp-agenity", false},
	{"agent workspace's volume", "state-agenity-rtz-a-bp-agenity-0", "", true},
	{"agent spawner", "agenity-rtz-a-bp-agenity-pods-6f7d-x2", "apps/v1/ReplicaSet/agenity-rtz-a-bp-agenity-pods-6f7d", false},
	{"gate", "oidc-gate-agenity-acme-5d8-q2", "apps/v1/ReplicaSet/oidc-gate-agenity-acme-5d8", false},
	{"agent runtime", "kagent-controller-7c9-aa", "apps/v1/ReplicaSet/kagent-controller-7c9", false},
	{"runtime database", "bp-kagent-postgres-1", "postgresql.cnpg.io/v1/Cluster/bp-kagent-postgres", false},
	{"runtime database's volume", "bp-kagent-postgres-1", "postgresql.cnpg.io/v1/Cluster/bp-kagent-postgres", true},
	{"runtime database's first Job", "bp-kagent-postgres-1-initdb-z", "batch/v1/Job/bp-kagent-postgres-1-initdb", false},
	{"sign-in service's install Job", "bp-keycloak-config-cli-z", "batch/v1/Job/bp-keycloak-config-cli", false},
}

// recordedPlatformVolume is found in an inventory alone.
var recordedPlatformVolume = workload{"a recorded volume", "agent-notes", "", true}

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
		if r.GetLabels()[orderedLabel] == "" || r.GetName() == "agenity-rtz-a" {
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

// TestEveryReleaseThePlatformGives: one row for each release the platform puts
// into an Organization's namespace, under every name it writes or has written.
// Its workloads are off the bill, before and after the inventory is recorded.
func TestEveryReleaseThePlatformGives(t *testing.T) {
	set := func(name string) workload { return workload{name, name + "-0", "apps/v1/StatefulSet/" + name, false} }
	deploy := func(name string) workload {
		return workload{name, name + "-6f7d-x2", "apps/v1/ReplicaSet/" + name + "-6f7d", false}
	}
	volume := func(name string) workload { return workload{name, name, "", true} }
	db := func(name string) workload {
		return workload{name, name + "-1", "postgresql.cnpg.io/v1/Cluster/" + name, false}
	}
	workspace := func(full string) []workload {
		return []workload{set(full), deploy(full + "-pods"), deploy("oidc-gate-agenity-acme"), volume("state-" + full + "-0"), volume("repo-" + full + "-0")}
	}
	const long = "an-application-with-a-name-so-long-that-its-release-is-shor-1a2b3"
	for _, row := range []struct {
		release, chart, app string
		workloads           []workload
	}{
		{"vcluster", "vcluster", "", []workload{set("vcluster"), volume("data-vcluster-0")}},
		{"vcluster", "bp-vcluster", "", []workload{set("vcluster"), volume("data-vcluster-0")}},
		{"bp-keycloak", "bp-keycloak", "", []workload{set("bp-keycloak"), set("bp-keycloak-postgresql"), volume("data-bp-keycloak-postgresql-0")}},
		{"bp-kagent", "bp-kagent", "", []workload{deploy("kagent-controller"), db("bp-kagent-postgres")}},
		{"bp-agenity", "bp-agenity", "", workspace("bp-agenity")},
		{"agenity-rtz-a", "bp-agenity", "agenity", workspace("agenity-rtz-a-bp-agenity")},
		{"agenity-rtz-b", "bp-agenity", "agenity", workspace("agenity-rtz-b-bp-agenity")},
		{"agenity-mgmt-a", "bp-agenity", "agenity", workspace("agenity-mgmt-a-bp-agenity")},
		{"agenity-dmz-b", "bp-agenity", "agenity", workspace("agenity-dmz-b-bp-agenity")},
		{"agenity", "bp-agenity", "agenity", workspace("agenity-bp-agenity")},
		{long, "bp-agenity", "an-application", workspace(long)},
		{"bp-newapi", "bp-newapi", "", []workload{deploy("bp-newapi"), db("bp-newapi-newapi-pg")}},
		{"newapi-rtz-a", "bp-newapi", "newapi", []workload{deploy("newapi-rtz-a-bp-newapi"), db("newapi-rtz-a-newapi-pg")}},
		{"bp-openclaw", "bp-openclaw", "", []workload{deploy("bp-openclaw")}},
		{"openclaw-rtz-a", "bp-openclaw", "openclaw", []workload{deploy("openclaw-rtz-a-bp-openclaw")}},
	} {
		var inventory []string
		for _, w := range row.workloads {
			switch {
			case strings.Contains(w.owner, "/StatefulSet/"):
				inventory = append(inventory, w.what+"_apps_StatefulSet")
			case strings.Contains(w.owner, "/ReplicaSet/"):
				inventory = append(inventory, w.what+"_apps_Deployment")
			case strings.Contains(w.owner, "/Cluster/"):
				inventory = append(inventory, w.what+"_postgresql.cnpg.io_Cluster")
			}
		}
		for state, recorded := range map[string][]string{"installing": nil, "installed": inventory} {
			t.Run(row.release+" of "+row.chart+" "+state, func(t *testing.T) {
				u := helmRelease(row.release, row.chart, recorded...)
				if row.app != "" {
					ordered(u, row.app, 0)
				}
				c, _ := releaseCollector(u, ordered(helmRelease("blog-rtz-a", "bp-wordpress-tenant", "blog_apps_Deployment"), "blog", 1))
				for _, w := range row.workloads {
					if observe(c, "acme", w, nil) {
						t.Errorf("%s is the platform's and is metered for the customer", w.name)
					}
				}
				if !observe(c, "acme", customerWorkloads[0], nil) {
					t.Error("the customer's website is not metered")
				}
			})
		}
	}
}

// TestInventoryNamesTheOwner: an object whose name says nothing is found in
// the inventory of the release that made it.
func TestInventoryNamesTheOwner(t *testing.T) {
	c, _ := releaseCollector(
		helmRelease("bp-keycloak", "bp-keycloak", "directory_apps_Deployment"),
		ordered(helmRelease("odd-rtz-a", "bp-shop", "directory-6f7d_apps_StatefulSet"), "odd", 1))
	if observe(c, "acme", workload{"directory", "directory-6f7d-x2", "apps/v1/ReplicaSet/directory-6f7d", false}, nil) {
		t.Error("a Deployment in the platform's inventory is metered for the customer")
	}
}

// workspacePod is the workspace of a release of bp-agenity.
func workspacePod(release string) workload {
	full := release + "-bp-agenity"
	return workload{release, full + "-0", "apps/v1/StatefulSet/" + full, false}
}

// TestOrderedReleaseIsTheCustomers: a chart the platform gives does not make a
// customer's own order free, nor does a chart of the same name from elsewhere.
func TestOrderedReleaseIsTheCustomers(t *testing.T) {
	source := func(u *unstructured.Unstructured, kind, namespace string) *unstructured.Unstructured {
		withField(u, kind, "spec", "chart", "spec", "sourceRef", "kind")
		return withField(u, namespace, "spec", "chart", "spec", "sourceRef", "namespace")
	}
	pod := func(name string) workload { return workload{name, name + "-0", "apps/v1/StatefulSet/" + name, false} }
	byRegion := helmRelease("sso", "bp-keycloak", "sso_apps_StatefulSet")
	byRegion.SetLabels(map[string]string{"catalyst.openova.io/application": "sso"})
	for name, tc := range map[string]struct {
		release *unstructured.Unstructured
		w       workload
		billed  bool
	}{
		"the platform's":                           {helmRelease("bp-keycloak", "bp-keycloak"), pod("bp-keycloak"), false},
		"another chart under a platform's name":    {helmRelease("bp-keycloak", "bp-shop"), pod("bp-keycloak"), true},
		"an ordered sign-in service":               {ordered(helmRelease("sso-rtz-a", "bp-keycloak"), "sso", 0), pod("sso-rtz-a"), true},
		"one without a topology":                   {byRegion, pod("sso"), true},
		"one named like the platform's":            {ordered(helmRelease("bp-keycloak", "bp-keycloak"), "bp-keycloak", 0), pod("bp-keycloak"), true},
		"an ordered agent runtime":                 {ordered(helmRelease("kagent-rtz-a", "bp-kagent"), "kagent", 0), pod("kagent-rtz-a"), true},
		"an ordered virtual cluster":               {ordered(helmRelease("vcluster", "vcluster"), "vcluster", 0), pod("vcluster"), true},
		"a workspace chart of the Organization":    {source(ordered(helmRelease("agenity-rtz-a", "bp-agenity"), "agenity", 0), "HelmRepository", "acme"), workspacePod("agenity-rtz-a"), true},
		"a workspace chart of no named source":     {source(ordered(helmRelease("agenity-rtz-a", "bp-agenity"), "agenity", 0), "HelmRepository", ""), workspacePod("agenity-rtz-a"), true},
		"a workspace chart in a Git repository":    {source(ordered(helmRelease("agenity-rtz-a", "bp-agenity"), "agenity", 0), "GitRepository", "flux-system"), workspacePod("agenity-rtz-a"), true},
		"a release inside the virtual cluster":     {withField(helmRelease("bp-keycloak", "bp-keycloak"), map[string]any{"secretRef": map[string]any{"name": "k"}}, "spec", "kubeConfig"), pod("bp-keycloak"), true},
		"objects recorded for another namespace":   {withField(helmRelease("bp-newapi", "bp-newapi"), []any{map[string]any{"id": "other_shop_apps_StatefulSet"}}, "status", "inventory", "entries"), pod("shop"), true},
		"the platform's runtime from its own repo": {source(helmRelease("bp-kagent", "bp-kagent"), "GitRepository", "flux-system"), pod("bp-kagent"), false},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := releaseCollector(tc.release)
			if got := observe(c, "acme", tc.w, nil); got != tc.billed {
				t.Errorf("metered = %v, want %v", got, tc.billed)
			}
		})
	}
}

// TestOneWorkspaceIsThePlatforms: of several Applications of the workspace
// chart the oldest is the platform's, in all its regions and in whatever order
// the releases are read.
func TestOneWorkspaceIsThePlatforms(t *testing.T) {
	mine := func(name, app string, minute int) *unstructured.Unstructured {
		return ordered(helmRelease(name, "bp-agenity", name+"-bp-agenity_apps_StatefulSet"), app, minute)
	}
	a, b := mine("agenity-rtz-a", "agenity", 0), mine("agenity-rtz-b", "agenity", 9)
	second, third := mine("second-rtz-a", "second", 5), mine("third-rtz-a", "third", 5)
	for _, order := range [][]*unstructured.Unstructured{{a, b, second, third}, {third, second, b, a}, {b, third, a, second}} {
		c, _ := releaseCollector(order...)
		sides := func(want map[string]bool) {
			t.Helper()
			for release, billed := range want {
				if got := observe(c, "acme", workspacePod(release), nil); got != billed {
					t.Errorf("%s: metered = %v, want %v", release, got, billed)
				}
			}
		}
		sides(map[string]bool{"agenity-rtz-a": false, "agenity-rtz-b": false, "second-rtz-a": true, "third-rtz-a": true})
		for _, r := range order {
			if c.ObserveRelease(r) {
				t.Errorf("%s: the same release read again changed the record", r.GetName())
			}
		}

		// The platform's is uninstalled: its last pod stays off the bill and
		// one other takes its place, of two equally old always the same.
		if c.ObserveReleaseDeleted(a) {
			t.Error("the platform's lost its place with a release left in another region")
		}
		if !c.ObserveReleaseDeleted(b) {
			t.Error("no release changed sides when the place became free")
		}
		sides(map[string]bool{"agenity-rtz-a": false, "agenity-rtz-b": false, "second-rtz-a": false, "third-rtz-a": true})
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
// releases are refused at first: until they are read nothing is written and no source is
// stamped; afterwards the customer's pod is billed from its creation and the
// platform's never. A release that arrives later takes its pod off the meters,
// and so does one that takes the place of a deleted one.
func TestReleasesAreReadBeforeAnythingIsWritten(t *testing.T) {
	created := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Hour)
	kc := ownedBy(testPod("acme", "bp-keycloak-0", "kc", created, "1", "2Gi"), "apps/v1/StatefulSet/bp-keycloak")
	late := ownedBy(testPod("acme", "bp-openclaw-1-a", "late", created, "1", "2Gi"), "apps/v1/ReplicaSet/bp-openclaw-1")
	second := ownedBy(testPod("acme", "second-rtz-a-bp-agenity-0", "second", created, "1", "2Gi"), "apps/v1/StatefulSet/second-rtz-a-bp-agenity")
	client := k8sfake.NewSimpleClientset(orgNamespace("acme"), kc, late, second, testPod("acme", "web-0", "web", created, "1", "2Gi"))
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{vmGVR: "VirtualMachineList", helmReleaseGVR: "HelmReleaseList"},
		withField(helmRelease("bp-keycloak", "bp-keycloak", "bp-keycloak_apps_StatefulSet"), "value", "spec", "values", "smtp"))
	// An error, not a wait: a reactor that waits holds the client's lock, and
	// the list of the virtual machines would wait with it.
	var open atomic.Bool
	var refused atomic.Int32
	dyn.PrependReactor("list", "helmreleases", func(clienttesting.Action) (bool, runtime.Object, error) {
		if open.Load() {
			return false, nil, nil
		}
		refused.Add(1)
		return true, nil, errors.New("the releases cannot be read yet")
	})
	repo := newFakeRepo()
	cust := repo.addActiveCustomer("acme")
	c := &PlatformCollector{Client: client, Dyn: dyn, Repo: repo, Metrics: metrics.New(), Debounce: 20 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)

	waitFor(t, 20*time.Second, "a refused list", func() bool { return refused.Load() > 0 })
	time.Sleep(time.Second)
	if n := len(repo.sourcesOf(cust.ID)); n != 0 {
		t.Fatalf("%d sources written before the releases were read", n)
	}
	open.Store(true)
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
	waitFor(t, 60*time.Second, "usage after the releases were read", func() bool { return len(first()) > 0 })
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

	for i, app := range []string{"agenity", "second"} {
		if _, err := dyn.Resource(helmReleaseGVR).Namespace("acme").Create(ctx, ordered(helmRelease(app+"-rtz-a", "bp-agenity"), app, i), metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, 10*time.Second, "both workspaces to be read", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.releases["acme"]["second-rtz-a"] != nil
	})
	if !tracked("pod/second") {
		t.Fatal("the second workspace is not metered")
	}
	if err := dyn.Resource(helmReleaseGVR).Namespace("acme").Delete(ctx, "agenity-rtz-a", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 10*time.Second, "the remaining workspace to leave the meters", func() bool { return !tracked("pod/second") })
}

// TestTrimReleaseKeepsNoValues: the values of the releases stay out of memory,
// but for the vCluster's, whose DNS server is read from them.
func TestTrimReleaseKeepsNoValues(t *testing.T) {
	for _, r := range orgReleases() {
		if r.GetName() != "vcluster" {
			withField(r, "x", "spec", "values", "secret")
		}
		want := readRelease(r.DeepCopy())
		out, err := trimRelease(r)
		if err != nil {
			t.Fatal(err)
		}
		u := out.(*unstructured.Unstructured)
		if _, kept, _ := unstructured.NestedMap(u.Object, "spec", "values"); kept != (u.GetName() == "vcluster") {
			t.Errorf("%s: values kept = %v", u.GetName(), kept)
		}
		if got := readRelease(u); len(got.names) != len(want.names) || got.chart != want.chart || got.application != want.application || (got.dns == nil) != (want.dns == nil) {
			t.Errorf("%s: read %+v after the trim, want %+v", u.GetName(), got, want)
		}
	}
}
