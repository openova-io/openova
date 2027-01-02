package bootstrapkit

// Every kit that installs the platform release brings every service its
// workloads are given the address of as a store.
//
// The platform release names no dependsOn on its databases, its cache and its
// event bus, so a kit that is the closure of its roots over dependsOn leaves
// one out unless a root names it. A service that connects at start then never
// starts: on such a kit five services waited for an event bus that no release
// brought.
//
// The test lists no store. It takes the environment of every container of
// namespace org-services as the chart of the tree renders it with the kit's own
// values (env, and the ConfigMaps named by envFrom and configMapKeyRef), and
// every value that is <service>.<namespace>.svc...:<port> of another namespace,
// with or without a scheme, and wants a HelmRelease of the same kit that renders
// that Service. An http address is a call between services, made when a request
// needs it and not at start, so it is not judged.

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const ssvNamespace = "org-services"

// ssvStore is a store address: an optional scheme and user, then the host of a
// Service with its port.
var ssvStore = regexp.MustCompile(`^(?:([a-z][a-z0-9+.-]*)://)?(?:[^@/]*@)?([a-z0-9-]+\.[a-z0-9-]+\.svc[a-z0-9.-]*:[0-9]+)(?:[/?].*)?$`)

func TestServiceStores_EveryKitBringsTheStoresItsServicesName(t *testing.T) {
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	bin, err := exec.LookPath(helmBin)
	if err != nil {
		t.Skipf("helm not on PATH (%v)", err)
	}
	root := repoRoot(t)
	repo := os.DirFS(root)
	platform := filepath.Join(root, "products", "catalyst", "chart")
	ensureChartDeps(t, bin, platform)
	vars := ksvFixture(t, root)

	for _, dir := range append(prnKits(t, repo), sskHandover) {
		t.Run(dir, func(t *testing.T) {
			kit := meshKitDocs(t, repo, dir, vars)
			docs, _ := prnRender(t, bin, platform, kit)
			stores := ssvStores(docs)
			if len(stores) < 2 {
				t.Fatalf("the services of %s name %d stores in other namespaces (%v): this test has lost what it judges", ssvNamespace, len(stores), stores)
			}
			for addr, users := range stores {
				if !sskBrings(t, bin, root, kit, addr) {
					t.Errorf("%s: no HelmRelease of this kit renders the Service at %s, so these never start or never work. Name the release of that store among the roots of this kit",
						strings.Join(users, ", "), addr)
				}
			}
		})
	}
}

// A store nobody has named yet is judged as the ones of today are.
func TestServiceStores_FindsAFollower(t *testing.T) {
	container := map[string]any{
		"name":    "follower",
		"envFrom": []any{map[string]any{"configMapRef": map[string]any{"name": "cfg"}}},
		"env": []any{
			map[string]any{"name": "SEARCH_ADDR", "value": "search.search-system.svc.cluster.local:9200"},
			map[string]any{"name": "PICKED", "valueFrom": map[string]any{"configMapKeyRef": map[string]any{"name": "other", "key": "GRAPH"}}},
			map[string]any{"name": "API", "value": "http://api.platform.svc.cluster.local:8080/v1"},
			map[string]any{"name": "OWN", "value": "mongodb://docs.org-services.svc.cluster.local:27017"},
		},
	}
	cm := func(name, key, value string) map[string]any {
		return map[string]any{"kind": "ConfigMap", "metadata": map[string]any{"name": name, "namespace": ssvNamespace}, "data": map[string]any{key: value}}
	}
	got := ssvStores([]map[string]any{
		{
			"kind": "Deployment", "metadata": map[string]any{"name": "follower", "namespace": ssvNamespace},
			"spec": map[string]any{"template": map[string]any{"spec": map[string]any{"containers": []any{container}}}},
		},
		cm("cfg", "QUEUE", "nats://u:p@queue.queue-system.svc.cluster.local:4222"),
		cm("other", "GRAPH", "bolt://graph.graph-system.svc:7687/x"),
	})
	want := map[string][]string{
		"search.search-system.svc.cluster.local:9200": {"follower SEARCH_ADDR"},
		"queue.queue-system.svc.cluster.local:4222":   {"follower QUEUE"},
		"graph.graph-system.svc:7687":                 {"follower PICKED"},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("stores %v, want %v", got, want)
	}
}

// ssvStores maps each store address of another namespace to the workloads and
// variables that carry it.
func ssvStores(docs []map[string]any) map[string][]string {
	maps := map[string]map[string]any{}
	for _, d := range docs {
		if kiString(d, "kind") == "ConfigMap" && kiString(d, "metadata", "namespace") == ssvNamespace {
			data, _ := kiAt(d, "data").(map[string]any)
			maps[kiString(d, "metadata", "name")] = data
		}
	}
	found := map[string][]string{}
	add := func(workload, name string, value any) {
		text, _ := value.(string)
		m := ssvStore.FindStringSubmatch(text)
		if m == nil || m[1] == "http" || m[1] == "https" || strings.Split(m[2], ".")[1] == ssvNamespace {
			return
		}
		if user := workload + " " + name; !slices.Contains(found[m[2]], user) {
			found[m[2]] = append(found[m[2]], user)
			slices.Sort(found[m[2]])
		}
	}
	for _, d := range docs {
		if kiString(d, "metadata", "namespace") != ssvNamespace {
			continue
		}
		workload := kiString(d, "metadata", "name")
		for _, list := range []string{"spec.template.spec.initContainers", "spec.template.spec.containers"} {
			containers, _ := kiAt(d, list).([]any)
			for _, c := range containers {
				from, _ := kiAt(c, "envFrom").([]any)
				for _, f := range from {
					for name, value := range maps[kiString(f, "configMapRef", "name")] {
						add(workload, name, value)
					}
				}
				env, _ := kiAt(c, "env").([]any)
				for _, e := range env {
					add(workload, kiString(e, "name"), kiAt(e, "value"))
					ref := maps[kiString(e, "valueFrom", "configMapKeyRef", "name")]
					add(workload, kiString(e, "name"), ref[kiString(e, "valueFrom", "configMapKeyRef", "key")])
				}
			}
		}
	}
	return found
}
