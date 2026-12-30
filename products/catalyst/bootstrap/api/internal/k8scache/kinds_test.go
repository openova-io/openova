// kinds_test.go — the migration kinds of bp-vm-migration (MIG-152, MIG-153).
//
// The Sources, Plans and Migrations pages of the console list five kinds
// through /k8s/<kind>: sourceprovider, networkmap, storagemap, migrationplan
// and migration; the actions of a migration read its live status from the
// cache by the name migration. Their
// definitions ship with bp-vm-migration, not with the catalyst chart, so a
// Sovereign without that Blueprint serves none of them. The tests take the
// kinds from DefaultKinds itself, so they fail when an entry changes its
// group, version, plural, scope or optional flag, or when the ClusterRole
// stops granting the reads or grants more than the reads.
package k8scache

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kfake "k8s.io/client-go/kubernetes/fake"
)

// migrationKinds maps the registry name of each migration kind to its plural.
// The names are written out, not taken from the constants: the console reads
// /k8s/sourceprovider and the others by these exact names.
var migrationKinds = map[string]string{
	"sourceprovider": "sourceproviders",
	"networkmap":     "networkmaps",
	"storagemap":     "storagemaps",
	"migrationplan":  "migrationplans",
	"migration":      "migrations",
}

// TestDefaultKinds_MigrationKinds pins the five kinds: the exact group,
// version and resource, namespaced, optional (a cluster without the Blueprint
// still starts the cache), not sensitive (a source names its login and its
// epoch, never the login itself), and both the name and the plural resolve.
func TestDefaultKinds_MigrationKinds(t *testing.T) {
	r := NewRegistry()
	for _, k := range DefaultKinds {
		if err := r.Add(k); err != nil {
			t.Fatalf("Add %q: %v", k.Name, err)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(migrationKinds)) {
		plural := migrationKinds[name]
		for _, key := range []string{name, plural} {
			k, ok := r.Get(key)
			got := fmt.Sprintf("%v %s %s/%s/%s %v %v %v", ok, k.Name, k.GVR.Group, k.GVR.Version, k.GVR.Resource, k.Namespaced, k.Optional, k.Sensitive)
			if want := fmt.Sprintf("true %s migration.openova.io/v1alpha1/%s true true false", name, plural); got != want {
				t.Errorf("%q resolves to %q, want %q", key, got, want)
			}
		}
	}
}

// migrationFactory builds a factory whose registry holds the pod kind and the
// five migration kinds, each taken from DefaultKinds, on a cluster whose
// discovery serves the given lists.
func migrationFactory(t *testing.T, served []*metav1.APIResourceList) *Factory {
	t.Helper()
	r := NewRegistry()
	for _, k := range DefaultKinds {
		if _, ok := migrationKinds[k.Name]; ok || k.Name == "pod" {
			if err := r.Add(k); err != nil {
				t.Fatalf("registry: %v", err)
			}
		}
	}
	core := kfake.NewSimpleClientset()
	core.Resources = served
	f, err := NewFactory(Config{
		Logger:   quietLogger(),
		Registry: r,
		Clusters: []ClusterRef{{ID: "alpha", DynamicClient: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()), CoreClient: core}},
	})
	if err != nil {
		t.Fatalf("NewFactory on a cluster without the migration kinds: %v", err)
	}
	t.Cleanup(f.Stop)
	return f
}

// TestMigrationKindsAbsentDefinition: on a cluster that does not serve the
// group migration.openova.io the cache still starts and still watches the
// pods, builds no informer for any migration kind (an informer of an unserved
// kind would retry its watch forever) and answers each List with an error, so
// the page reads the failure and never an empty list. On a cluster that
// serves the four, each has an informer and its List answers empty.
func TestMigrationKindsAbsentDefinition(t *testing.T) {
	pods := &metav1.APIResourceList{GroupVersion: "v1", APIResources: []metav1.APIResource{{Name: "pods", Namespaced: true, Kind: "Pod"}}}
	absent := migrationFactory(t, []*metav1.APIResourceList{pods})
	if !hasInformer(absent, "alpha", "pod") {
		t.Errorf("without the migration kinds the cache lost the pod informer")
	}
	for name := range migrationKinds {
		if hasInformer(absent, "alpha", name) {
			t.Errorf("%s: informer built on a cluster that does not serve it", name)
		}
		if got, _, err := absent.List("alpha", name, labels.Everything()); err == nil {
			t.Errorf("%s unserved: List answered %d objects and no error; it must answer unread", name, len(got))
		}
	}

	var res []metav1.APIResource
	for _, plural := range slices.Sorted(maps.Values(migrationKinds)) {
		res = append(res, metav1.APIResource{Name: plural, Namespaced: true})
	}
	served := migrationFactory(t, []*metav1.APIResourceList{pods, {GroupVersion: "migration.openova.io/v1alpha1", APIResources: res}})
	for name := range migrationKinds {
		if !hasInformer(served, "alpha", name) {
			t.Errorf("%s: no informer on a cluster that serves it", name)
		}
		got, _, err := served.List("alpha", name, labels.Everything())
		if err != nil || len(got) != 0 {
			t.Errorf("%s served: List answered %d objects and %v, want 0 and no error", name, len(got), err)
		}
	}
}

// TestMigrationKindsRBAC holds the verbs the pages' reads need, and no more:
// catalyst-api's ClusterRole reads the five kinds of migration.openova.io with
// get, list and watch only, else the cache never syncs a kind (every list of
// the pages answers 404 on a live Sovereign) or the service account could
// change a source, a map, a plan or a migration outside the intent routes. It joins, per
// kind, the verbs of EVERY rule that reaches the kind or a subresource of it,
// by name or by a wildcard of the group or the resource.
func TestMigrationKindsRBAC(t *testing.T) {
	raw, err := os.ReadFile("../../../../chart/templates/clusterrole-cutover-driver.yaml")
	if err != nil {
		t.Fatal(err)
	}
	type rule struct {
		APIGroups []string `yaml:"apiGroups"`
		Resources []string `yaml:"resources"`
		Verbs     []string `yaml:"verbs"`
	}
	type role struct {
		Kind  string `yaml:"kind"`
		Rules []rule `yaml:"rules"`
	}
	reaches := func(res, k string) bool {
		return res == k || res == "*" || strings.HasPrefix(res, k+"/") || strings.HasPrefix(res, "*/")
	}
	verbs := map[string]map[string]bool{}
	named := map[string]int{}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	for {
		var r role
		if err := dec.Decode(&r); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatalf("the ClusterRole does not parse: %v", err)
		}
		if r.Kind != "ClusterRole" {
			continue
		}
		for _, ru := range r.Rules {
			if !slices.Contains(ru.APIGroups, "migration.openova.io") && !slices.Contains(ru.APIGroups, "*") {
				continue
			}
			for _, k := range migrationKinds {
				if slices.Contains(ru.Resources, k) {
					named[k]++
				}
				if !slices.ContainsFunc(ru.Resources, func(res string) bool { return reaches(res, k) }) {
					continue
				}
				if verbs[k] == nil {
					verbs[k] = map[string]bool{}
				}
				for _, v := range ru.Verbs {
					verbs[k][v] = true
				}
			}
		}
	}
	for _, k := range slices.Sorted(maps.Values(migrationKinds)) {
		got := slices.Sorted(maps.Keys(verbs[k]))
		if named[k] != 1 || !slices.Equal(got, []string{"get", "list", "watch"}) {
			t.Errorf(`%s of group migration.openova.io: %d rules name it and the rules that reach it or a subresource of it grant %v; want one rule by name and exactly [get list watch]`, k, named[k], got)
		}
	}
}
