package render

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/yaml"
)

const repositoryRoot = "../../../../.."

func fenceHR(name, namespace string, spec map[string]interface{}) *unstructured.Unstructured {
	if spec == nil {
		spec = map[string]interface{}{}
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease",
		"metadata": map[string]interface{}{"name": name, "namespace": namespace},
		"spec":     spec,
	}}
}

// fenceDenies evaluates the deny rule of a fence against the labels of one pod
// of the same namespace, the way Cilium does: the expressions of one entry are
// joined by "and", the entries by "or".
func fenceDenies(t *testing.T, fence *unstructured.Unstructured, pod map[string]string) bool {
	t.Helper()
	rules, _, err := unstructured.NestedSlice(fence.Object, "spec", "egressDeny")
	if err != nil || len(rules) != 1 {
		t.Fatalf("egressDeny = %v (%v), want one rule", rules, err)
	}
	set := labels.Set{policyClusterLabel: "any-region"}
	for k, v := range pod {
		set[k] = v
	}
	for _, e := range rules[0].(map[string]interface{})["toEndpoints"].([]interface{}) {
		var sel metav1.LabelSelector
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(e.(map[string]interface{}), &sel); err != nil {
			t.Fatalf("selector %v: %v", e, err)
		}
		s, err := metav1.LabelSelectorAsSelector(&sel)
		if err != nil {
			t.Fatalf("selector %v: %v", e, err)
		}
		if s.Matches(set) {
			return true
		}
	}
	return false
}

func TestReleaseFence_ClosesForeignEndpointsAndNeverItsOwn(t *testing.T) {
	own := []string{"product-a", "product-a-replica", "orders-db", strings.Repeat("x", 64), ""}
	fence, err := ReleaseFence(fenceHR("product-a", "acme", nil), own)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		pod  map[string]string
		deny bool
	}{
		{"its own pod", map[string]string{ReleaseLabel: "product-a"}, false},
		{"its own other release", map[string]string{ReleaseLabel: "product-a-replica"}, false},
		{"its own database", map[string]string{ReleaseLabel: "orders-db", DatabaseLabel: "orders-db"}, false},
		{"its own database with the database label alone", map[string]string{DatabaseLabel: "orders-db"}, false},
		{"another product", map[string]string{ReleaseLabel: "product-b"}, true},
		{"another product's database", map[string]string{ReleaseLabel: "b-db", DatabaseLabel: "b-db"}, true},
		{"another database with the database label alone", map[string]string{DatabaseLabel: "b-db"}, true},
		{"another database under this release's label", map[string]string{ReleaseLabel: "product-a", DatabaseLabel: "b-db"}, true},
		{"a platform pod with neither label", map[string]string{"app": "vcluster"}, false},
	}
	for _, c := range cases {
		if got := fenceDenies(t, fence, c.pod); got != c.deny {
			t.Errorf("%s: denied = %v, want %v", c.name, got, c.deny)
		}
	}
}

// The release is own even when the caller names nothing.
func TestReleaseFence_ReleaseIsAlwaysItsOwn(t *testing.T) {
	for _, spec := range []map[string]interface{}{
		nil,
		{"releaseName": "short"},
		{"targetNamespace": "elsewhere"},
		{"releaseName": strings.Repeat("a-long-name", 6)},
	} {
		hr := fenceHR("product-a", "acme", spec)
		fence, err := ReleaseFence(hr, nil)
		if err != nil {
			t.Fatal(err)
		}
		release := HelmReleaseName(hr)
		if len(release) > helmReleaseNameMax {
			t.Errorf("release name %q is longer than Helm accepts", release)
		}
		sel, _, _ := unstructured.NestedString(fence.Object, "spec", "endpointSelector", "matchLabels", ReleaseLabel)
		if sel != release {
			t.Errorf("the fence selects %q, want %q", sel, release)
		}
		if fence.GetNamespace() != HelmReleaseNamespace(hr) {
			t.Errorf("the fence lies in %q, the pods in %q", fence.GetNamespace(), HelmReleaseNamespace(hr))
		}
		if fenceDenies(t, fence, map[string]string{ReleaseLabel: release}) {
			t.Errorf("release %q is denied its own pods", release)
		}
	}
	if _, err := ReleaseFence(fenceHR("", "acme", nil), nil); err == nil {
		t.Error("a HelmRelease without a name got a fence that selects nothing")
	}
}

func TestReleaseFence_OnlyTakesAway(t *testing.T) {
	fence, err := ReleaseFence(fenceHR("product-a", "acme", nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	spec := fence.Object["spec"].(map[string]interface{})
	if want := map[string]interface{}{"ingress": false, "egress": false}; !reflect.DeepEqual(spec["enableDefaultDeny"], want) {
		t.Errorf("enableDefaultDeny = %v, want %v", spec["enableDefaultDeny"], want)
	}
	for _, allow := range []string{"ingress", "egress"} {
		if _, ok := spec[allow]; ok {
			t.Errorf("the fence carries an allow rule %q", allow)
		}
	}
}

func TestDatabaseClusterNames(t *testing.T) {
	str := func(v string, path ...string) map[string]interface{} {
		m := map[string]interface{}{}
		if err := unstructured.SetNestedField(m, v, path...); err != nil {
			t.Fatal(err)
		}
		return m
	}
	cases := []struct {
		chart, release string
		values         map[string]interface{}
		want           []string
	}{
		{"bp-gitea", "g", nil, []string{"gitea-pg"}},
		{"bp-gitea", "g", str("own-pg", "postgres", "cluster", "name"), []string{"own-pg"}},
		{"bp-postgres", "p", str("orders", "instance", "name"), []string{"orders", "orders-replica"}},
		{"bp-cnpg-pair", "p", nil, []string{"p-bp-cnpg-pair-primary", "p-bp-cnpg-pair-replica"}},
		{"bp-chargeback", "c", nil, []string{"c-chargeback-pg"}},
		{"bp-chargeback", "chargeback", nil, []string{"chargeback-pg"}},
		{"bp-wordpress-tenant", "w", str("shop", "openova", "application", "name"), []string{"shop-db"}},
	}
	for _, c := range cases {
		got, declared, err := DatabaseClusterNames(repositoryBlueprint(t, c.chart), c.release, c.values, nil)
		if err != nil || !declared || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s %v: %v (declared %v, %v), want %v", c.chart, c.values, got, declared, err, c.want)
		}
	}
	elsewhere := declaringBlueprint("bp-from-elsewhere", nil)
	for _, bp := range []*unstructured.Unstructured{nil, elsewhere} {
		if got, declared, err := DatabaseClusterNames(bp, "x", nil, nil); err != nil || declared || got != nil {
			t.Errorf("no declaration: %v (declared %v, %v)", got, declared, err)
		}
	}
}

// A declaration that cannot be read is an error. An empty answer would close
// the release to its own database.
func TestDatabaseClusterNames_BadDeclaration(t *testing.T) {
	for _, declaration := range []map[string]interface{}{
		{},
		{"value": "instance.name"},
		{"default": int64(3)},
		{"default": "x-pg", "sufixes": []interface{}{"-a"}},
	} {
		got, _, err := DatabaseClusterNames(declaringBlueprint("bp-x", declaration), "x", nil, nil)
		if err == nil || got != nil {
			t.Errorf("%v: %v and no error", declaration, got)
		}
	}
}

func declaringBlueprint(name string, databaseClusters map[string]interface{}) *unstructured.Unstructured {
	manifests := map[string]interface{}{"chart": name}
	if databaseClusters != nil {
		manifests["databaseClusters"] = databaseClusters
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"metadata": map[string]interface{}{"name": name},
		"spec":     map[string]interface{}{"manifests": manifests},
	}}
}

// repositoryBlueprint is the Blueprint file of this repository with the name.
func repositoryBlueprint(t *testing.T, name string) *unstructured.Unstructured {
	t.Helper()
	bp, ok := repositoryBlueprints(t)[name]
	if !ok {
		t.Fatalf("no blueprint.yaml of the repository has the name %s", name)
	}
	return bp
}

func repositoryBlueprints(t *testing.T) map[string]*unstructured.Unstructured {
	t.Helper()
	out := map[string]*unstructured.Unstructured{}
	for _, dir := range []string{"platform", "products"} {
		files, err := filepath.Glob(filepath.Join(repositoryRoot, dir, "*", "blueprint.yaml"))
		if err != nil || len(files) == 0 {
			t.Fatalf("no Blueprints under %s (%v)", dir, err)
		}
		for _, file := range files {
			raw, err := os.ReadFile(file) //nolint:gosec // G304: a blueprint.yaml of this repository, found by the glob above.
			if err != nil {
				t.Fatal(err)
			}
			bp := &unstructured.Unstructured{}
			if err := yaml.Unmarshal(raw, &bp.Object); err != nil {
				t.Fatalf("%s: %v", file, err)
			}
			out[bp.GetName()] = bp
		}
	}
	return out
}

// TestDatabaseNamersCoverEveryChart reads the charts of the repository: the
// Blueprint of each one that renders a CNPG Cluster declares the names
// (spec.manifests.databaseClusters). Without the declaration the product's own
// pods would be denied their database at the first start.
func TestDatabaseNamersCoverEveryChart(t *testing.T) {
	cluster := regexp.MustCompile(`(?m)^\s*kind:\s*Cluster\s*$`)
	// The platform's own umbrella chart is no product of an Organization.
	notAProduct := map[string]bool{"bp-catalyst-platform": true}

	declares := map[string]bool{}
	for name, bp := range repositoryBlueprints(t) {
		_, declared, err := DatabaseClusterNames(bp, "x", nil, nil)
		if err != nil {
			t.Error(err)
		}
		if declared {
			declares[name] = true
		}
	}

	found := map[string]bool{}
	for _, dir := range []string{"platform", "products"} {
		charts, err := filepath.Glob(filepath.Join(repositoryRoot, dir, "*", "chart", "Chart.yaml"))
		if err != nil || len(charts) == 0 {
			t.Fatalf("no charts under %s (%v): this test would check nothing", dir, err)
		}
		for _, chart := range charts {
			renders := false
			err := filepath.WalkDir(filepath.Join(filepath.Dir(chart), "templates"), func(path string, d os.DirEntry, err error) error {
				if err != nil {
					if os.IsNotExist(err) {
						return nil
					}
					return err
				}
				if d.IsDir() || renders {
					return nil
				}
				raw, err := os.ReadFile(path) //nolint:gosec // G304: a template of this repository, found by the walk above.
				if err != nil {
					return err
				}
				renders = strings.Contains(string(raw), "postgresql.cnpg.io/") && cluster.Match(raw)
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if !renders {
				continue
			}
			raw, err := os.ReadFile(chart) //nolint:gosec // G304: a Chart.yaml of this repository, found by the glob above.
			if err != nil {
				t.Fatal(err)
			}
			m := regexp.MustCompile(`(?m)^name:\s*"?([a-z0-9-]+)`).FindSubmatch(raw)
			if m == nil {
				t.Fatalf("%s has no name", chart)
			}
			name := string(m[1])
			if notAProduct[name] {
				continue
			}
			found[name] = true
			if !declares[name] {
				t.Errorf("%s renders a CNPG Cluster and its Blueprint has no spec.manifests.databaseClusters", name)
			}
		}
	}
	for name := range declares {
		if !found[name] {
			t.Errorf("the Blueprint %s declares databaseClusters, and no chart of that name renders a CNPG Cluster", name)
		}
	}
}
