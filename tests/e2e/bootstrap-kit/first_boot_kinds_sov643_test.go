// first_boot_kinds_sov643_test.go (SOV-643): a region gets its storage driver
// without waiting for a kind that a later release brings.
//
// Flux checks a Kustomization's whole folder against the API server before it
// applies any of it. A Composition beside the storage driver's release keeps
// the release away until Crossplane is installed (`no matches for kind
// "Composition" in version "apiextensions.crossplane.io/v1"`), and the region
// has no volume meanwhile. So the test builds every Kustomization of the root
// as Flux does, for each provider pack, and reads the group of each object of
// those that hold a HelmRelease and of those they depend on.
package bootstrapkit

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"sigs.k8s.io/kustomize/api/types"
)

// fbStorage is the storage driver's release of each provider pack.
var fbStorage = map[string]string{
	"aws":          "bp-aws-ebs-csi",
	"given-server": "lvm-localpv",
	"hetzner":      "bp-hcloud-csi",
	"huawei":       "bp-huawei-evs-csi",
	"local":        "local-path",
}

// fbBuiltIn are the API groups that Kubernetes itself serves.
var fbBuiltIn = []string{
	"", "apps", "batch", "autoscaling", "policy", "networking.k8s.io", "storage.k8s.io",
	"rbac.authorization.k8s.io", "scheduling.k8s.io", "coordination.k8s.io", "node.k8s.io",
	"admissionregistration.k8s.io", "apiextensions.k8s.io", "apiregistration.k8s.io",
}

// fbCloudInit are the other groups that are there before Flux applies its
// first Kustomization, each with the text of the first boot's cloud-init that
// installs it. Every other group comes with a release of the kit.
var fbCloudInit = map[string]string{
	"gateway.networking.k8s.io":   "sh oci_fetch gateway-api-experimental-install ",
	"source.toolkit.fluxcd.io":    "sh oci_fetch flux-install ",
	"kustomize.toolkit.fluxcd.io": "sh oci_fetch flux-install ",
	"helm.toolkit.fluxcd.io":      "until kubectl get crd helmreleases.helm.toolkit.fluxcd.io ",
}

const (
	fbRoot = "./clusters/_template/root/base-primary"
	fbKey  = "${PROVIDER_OVERLAY_PATH:=./clusters/_template/providers/PROVIDER_OVERLAY_PATH-is-empty}"
)

func fbStr(d map[string]any, keys ...string) string {
	s, _ := ppGet(d, keys...).(string)
	return s
}

func fbNames(list any) []string {
	var out []string
	items, _ := list.([]any)
	for _, i := range items {
		if m, ok := i.(map[string]any); ok {
			out = append(out, fbStr(m, "name"))
		}
	}
	return out
}

func fbStrings(list any) []string {
	var out []string
	items, _ := list.([]any)
	for _, i := range items {
		out = append(out, fmt.Sprint(i))
	}
	return out
}

func fbID(d map[string]any) string {
	return fbStr(d, "kind") + "/" + fbStr(d, "metadata", "name")
}

// fbChildren is the Flux Kustomizations of a root by name.
func fbChildren(t *testing.T, tree fstest.MapFS, root string) map[string]map[string]any {
	t.Helper()
	docs, err := ppFluxBuild(ppMem(t, tree), root, nil, types.LoadRestrictionsNone)
	if err != nil {
		t.Fatalf("%s: %v", root, err)
	}
	out := map[string]map[string]any{}
	for _, d := range docs {
		if fbStr(d, "kind") == "Kustomization" {
			out[fbStr(d, "metadata", "name")] = d
		}
	}
	return out
}

// fbPath is the path of a child once the kit key names the pack. The local
// pack runs its reduced kit in place of the whole one.
func fbPath(child map[string]any, pack string) string {
	p := strings.Replace(fbStr(child, "spec", "path"), fbKey, "./"+ppProviders+"/"+pack, 1)
	if pack == "local" && p == "./"+ppKit {
		return "./" + ppProviders + "/local/kit"
	}
	return p
}

// fbProblems holds the rule on a repository tree for one pack.
func fbProblems(t *testing.T, tree fstest.MapFS, pack string) []string {
	t.Helper()
	var problems []string
	children := fbChildren(t, tree, fbRoot)
	built := map[string][]map[string]any{}
	mem := ppMem(t, tree)
	for _, name := range slices.Sorted(maps.Keys(children)) {
		p := fbPath(children[name], pack)
		if !strings.HasPrefix(p, "./"+ppTree+"/") {
			continue // the Sovereign's own repository, not the kit
		}
		docs, err := ppFluxBuild(mem, p, fbStrings(ppGet(children[name], "spec", "components")), types.LoadRestrictionsNone)
		if name == "bootstrap-kit-crs" && err != nil && strings.Contains(err.Error(), "kustomization.yaml is empty") {
			continue // generated, and empty while no app has a document for it
		}
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %s does not build: %v", pack, name, err))
			continue
		}
		built[name] = docs
	}

	storage := 0
	for _, name := range slices.Sorted(maps.Keys(built)) {
		releases, driver := 0, false
		for _, d := range built[name] {
			if fbStr(d, "kind") == "HelmRelease" {
				releases++
				driver = driver || fbStr(d, "metadata", "name") == fbStorage[pack]
			}
		}
		if releases == 0 {
			continue
		}
		what := "releases"
		if driver {
			storage++
			what = "the storage driver " + fbStorage[pack]
		}
		// The Kustomization itself and all it waits for.
		seen, todo := map[string]bool{}, []string{name}
		for len(todo) > 0 {
			k := todo[0]
			todo = todo[1:]
			if seen[k] {
				continue
			}
			seen[k] = true
			if children[k] == nil {
				problems = append(problems, fmt.Sprintf("%s: %s waits for %s, which the root does not hold", pack, name, k))
				continue
			}
			todo = append(todo, fbNames(ppGet(children[k], "spec", "dependsOn"))...)
			if checks, _ := ppGet(children[k], "spec", "healthChecks").([]any); driver && len(checks) > 0 {
				problems = append(problems, fmt.Sprintf("%s: %s holds %s and waits for the health checks of %s", pack, name, what, k))
			}
			for _, d := range built[k] {
				if driver && k != name && fbStr(d, "kind") == "HelmRelease" {
					problems = append(problems, fmt.Sprintf("%s: %s holds %s and waits for the release %s of %s", pack, name, what, fbStr(d, "metadata", "name"), k))
				}
				group, _, ok := strings.Cut(fbStr(d, "apiVersion"), "/")
				if !ok {
					group = ""
				}
				if fbCloudInit[group] == "" && !slices.Contains(fbBuiltIn, group) {
					problems = append(problems, fmt.Sprintf("%s: %s holds %s, and %s applies %s of %s, a kind that is not there at first boot",
						pack, name, what, k, fbID(d), group))
				}
			}
		}
	}
	if storage != 1 {
		problems = append(problems, fmt.Sprintf("%s: %d Kustomizations hold the storage driver %s, want 1", pack, storage, fbStorage[pack]))
	}
	return problems
}

func fbPacks(tree fstest.MapFS) []string {
	packs := map[string]bool{}
	for name := range tree {
		if rest, ok := strings.CutPrefix(name, ppProviders+"/"); ok {
			if pack, _, ok := strings.Cut(rest, "/"); ok {
				packs[pack] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(packs))
}

// TestFirstBoot_StorageDriverWaitsForNoLaterKind: in every pack, a
// Kustomization that holds a release, and each it depends on, applies only
// kinds that are there at first boot.
func TestFirstBoot_StorageDriverWaitsForNoLaterKind(t *testing.T) {
	tree := ppRead(t)
	if packs, want := fbPacks(tree), slices.Sorted(maps.Keys(fbStorage)); !slices.Equal(packs, want) {
		t.Fatalf("provider packs %q, storage drivers known for %q", packs, want)
	}
	for _, pack := range fbPacks(tree) {
		for _, p := range fbProblems(t, tree, pack) {
			t.Error(p)
		}
	}
}

// TestFirstBoot_KindsOfCloudInit: cloud-init installs each group that the rule
// takes as there.
func TestFirstBoot_KindsOfCloudInit(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(repoRoot(t), "infra/providers/_shared/cloudinit-control-plane.tftpl"))
	if err != nil {
		t.Fatal(err)
	}
	for group, text := range fbCloudInit {
		if !strings.Contains(string(b), text) {
			t.Errorf("%s: cloud-init does not hold %q", group, text)
		}
	}
}

// TestFirstBoot_CompositionsWaitForCrossplane: every root holds the gate and
// the Kustomization of the Compositions, which waits for it; the folder builds
// to all Compositions of the pack and nothing else; without a pack it fails.
func TestFirstBoot_CompositionsWaitForCrossplane(t *testing.T) {
	tree := ppRead(t)
	base := fbChildren(t, tree, fbRoot)
	gate, comps := base["crossplane-kinds"], base["provider-compositions"]
	if gate == nil || comps == nil {
		t.Fatal("the root lacks crossplane-kinds or provider-compositions")
	}
	roots := map[string]bool{}
	for name := range tree {
		if dir, ok := strings.CutSuffix(name, "/kustomization.yaml"); ok && strings.Contains(dir, "/root/") {
			roots[dir] = true
		}
	}
	if len(roots) < 2 {
		t.Fatalf("found only %d roots", len(roots))
	}
	for root := range roots {
		got := fbChildren(t, tree, "./"+root)
		for name, want := range map[string]map[string]any{"crossplane-kinds": gate, "provider-compositions": comps} {
			if !reflect.DeepEqual(ppGet(got[name], "spec"), want["spec"]) {
				t.Errorf("%s: %s is not the one of %s", root, name, fbRoot)
			}
		}
	}

	if !slices.Contains(fbNames(ppGet(comps, "spec", "dependsOn")), "crossplane-kinds") {
		t.Error("provider-compositions does not wait for crossplane-kinds")
	}
	// With wait true Flux ignores healthChecks.
	if ppGet(gate, "spec", "wait") == true {
		t.Error("crossplane-kinds has wait: true: Flux would ignore its health checks")
	}
	var checks []string
	list, _ := ppGet(gate, "spec", "healthChecks").([]any)
	for _, c := range list {
		m, _ := c.(map[string]any)
		checks = append(checks, fbStr(m, "apiVersion")+" "+fbStr(m, "kind")+" "+strings.TrimPrefix(fbStr(m, "namespace")+"/"+fbStr(m, "name"), "/"))
	}
	if want := []string{
		"apiextensions.k8s.io/v1 CustomResourceDefinition compositions.apiextensions.crossplane.io",
		"helm.toolkit.fluxcd.io/v2 HelmRelease flux-system/bp-crossplane",
	}; !slices.Equal(checks, want) {
		t.Errorf("health checks of crossplane-kinds: %q, want %q", checks, want)
	}
	if docs, err := ppFluxBuild(ppMem(t, tree), fbPath(gate, "aws"), nil, types.LoadRestrictionsNone); err != nil || len(docs) != 1 || fbID(docs[0]) != "ConfigMap/crossplane-kinds" {
		t.Errorf("the folder of crossplane-kinds builds to %v, error %v; want its ConfigMap alone", docs, err)
	}

	for _, pack := range fbPacks(tree) {
		p := fbPath(comps, pack)
		docs, err := ppFluxBuild(ppMem(t, tree), p, nil, types.LoadRestrictionsNone)
		if err != nil {
			t.Errorf("%s: %v", p, err)
			continue
		}
		var got, want []string
		for _, d := range docs {
			got = append(got, fbStr(d, "apiVersion")+" "+fbID(d))
		}
		for name := range tree {
			if strings.HasPrefix("./"+name, p+"/") && !strings.HasSuffix(name, "/kustomization.yaml") {
				in, err := ppReadDocs(tree, name)
				if err != nil {
					t.Fatal(err)
				}
				for _, d := range in {
					want = append(want, "apiextensions.crossplane.io/v1 Composition/"+fbStr(d, "metadata", "name"))
				}
			}
		}
		slices.Sort(got)
		slices.Sort(want)
		if len(want) == 0 || !slices.Equal(got, want) {
			t.Errorf("%s builds to %q, its files hold %q", p, got, want)
		}
	}

	empty := strings.NewReplacer("${PROVIDER_OVERLAY_PATH:=", "", "}", "").Replace(fbStr(comps, "spec", "path"))
	if _, err := ppFluxBuild(ppMem(t, tree), empty, nil, types.LoadRestrictionsNone); err == nil || !strings.Contains(err.Error(), "PROVIDER_OVERLAY_PATH-is-empty") {
		t.Errorf("without a pack: error %v, want one that names PROVIDER_OVERLAY_PATH-is-empty", err)
	}
}

// TestFirstBoot_RuleSeesAFault: each broken tree is named.
func TestFirstBoot_RuleSeesAFault(t *testing.T) {
	overlay := ppProviders + "/aws/kustomization.yaml"
	pack := "clusters/_template/root/base-primary/provider-pack.yaml"
	for _, c := range []struct{ name, file, old, new, want string }{
		{"a Composition beside the storage driver", overlay, "resources:\n", "resources:\n  - compositions/nodepool-native.yaml\n",
			"aws: provider-pack holds the storage driver bp-aws-ebs-csi, and provider-pack applies Composition/"},
		{"the storage driver waits for Crossplane", pack, "- name: bootstrap-secrets\n", "- name: bootstrap-secrets\n    - name: crossplane-kinds\n",
			"aws: provider-pack holds the storage driver bp-aws-ebs-csi and waits for the health checks of crossplane-kinds"},
		{"the storage driver waits for the kit", pack, "- name: bootstrap-secrets\n", "- name: bootstrap-secrets\n    - name: bootstrap-kit\n",
			"and waits for the release bp-crossplane of bootstrap-kit"},
		{"no storage driver", overlay, "  - ../../bootstrap-kit/55d-bp-aws-ebs-csi.yaml\n", "",
			"aws: 0 Kustomizations hold the storage driver bp-aws-ebs-csi, want 1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			tree := ppRead(t)
			text := string(tree[c.file].Data)
			if strings.Count(text, c.old) != 1 {
				t.Fatalf("%s holds %q %d times, want once", c.file, c.old, strings.Count(text, c.old))
			}
			tree[c.file] = &fstest.MapFile{Data: []byte(strings.Replace(text, c.old, c.new, 1))}
			if got := strings.Join(fbProblems(t, tree, "aws"), "\n"); !strings.Contains(got, c.want) {
				t.Errorf("problems:\n%s\nwant one with %q", got, c.want)
			}
		})
	}
}
