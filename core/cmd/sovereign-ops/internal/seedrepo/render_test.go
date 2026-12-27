package seedrepo

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// repoRoot is the root of the repository, seen from this package.
const repoRoot = "../../../../../"

const regionTemplate = repoRoot + "clusters/_template/sovereign-region/"

type object = map[string]interface{}

// render renders a kustomization the way kustomize does for what the region
// overlays use: resources (files and folders) and patches given inline, a
// strategic merge of a custom resource (maps merge, lists are replaced) or a
// $patch: delete. Any other field of a kustomization fails the test.
func render(t *testing.T, dir string) []object {
	t.Helper()
	b, err := os.ReadFile(filepath.Clean(filepath.Join(dir, "kustomization.yaml")))
	if err != nil {
		t.Fatal(err)
	}
	var k struct {
		APIVersion string   `json:"apiVersion"`
		Kind       string   `json:"kind"`
		Resources  []string `json:"resources"`
		Patches    []struct {
			Patch string `json:"patch"`
		} `json:"patches"`
	}
	if err := yaml.UnmarshalStrict(b, &k); err != nil {
		t.Fatalf("%s: %v", dir, err)
	}
	var out []object
	for _, r := range k.Resources {
		p := filepath.Join(dir, r)
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			out = append(out, render(t, p)...)
			continue
		}
		out = append(out, documents(t, p)...)
	}
	for _, p := range k.Patches {
		var patch object
		if err := yaml.Unmarshal([]byte(p.Patch), &patch); err != nil {
			t.Fatalf("%s: patch: %v", dir, err)
		}
		out = apply(t, dir, out, patch)
	}
	return out
}

func documents(t *testing.T, path string) []object {
	t.Helper()
	b, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}
	var out []object
	for _, doc := range regexp.MustCompile(`(?m)^---$`).Split(string(b), -1) {
		var o object
		if err := yaml.Unmarshal([]byte(doc), &o); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if len(o) > 0 {
			out = append(out, o)
		}
	}
	return out
}

func str(o object, path ...string) string {
	var v interface{} = o
	for _, p := range path {
		m, _ := v.(map[string]interface{})
		v = m[p]
	}
	s, _ := v.(string)
	return s
}

func same(a, b object) bool {
	return str(a, "kind") == str(b, "kind") && str(a, "metadata", "name") == str(b, "metadata", "name") &&
		str(a, "metadata", "namespace") == str(b, "metadata", "namespace")
}

func apply(t *testing.T, dir string, objs []object, patch object) []object {
	t.Helper()
	for i, o := range objs {
		if !same(o, patch) {
			continue
		}
		if patch["$patch"] == "delete" {
			return append(objs[:i:i], objs[i+1:]...)
		}
		objs[i] = merge(o, patch)
		return objs
	}
	t.Fatalf("%s: a patch of %s %s matches no resource", dir, str(patch, "kind"), str(patch, "metadata", "name"))
	return nil
}

func merge(dst, src object) object {
	for k, v := range src {
		if sv, ok := v.(map[string]interface{}); ok {
			if dv, ok := dst[k].(map[string]interface{}); ok {
				dst[k] = merge(dv, sv)
				continue
			}
		}
		dst[k] = v
	}
	return dst
}

func find(objs []object, kind, namespace, name string) object {
	for _, o := range objs {
		if same(o, object{"kind": kind, "metadata": map[string]interface{}{"name": name, "namespace": namespace}}) {
			return o
		}
	}
	return nil
}

// checks lists the health checks of a Flux Kustomization as kind ns/name.
func checks(k object) []string {
	var out []string
	spec, _ := k["spec"].(map[string]interface{})
	list, _ := spec["healthChecks"].([]interface{})
	for _, c := range list {
		m, _ := c.(map[string]interface{})
		out = append(out, str(m, "kind")+" "+str(m, "namespace")+"/"+str(m, "name"))
	}
	sort.Strings(out)
	return out
}

// gateChecks is what the seed waits for in every region that seeds: the
// region's Gitea and bp-catalyst-platform, whose pre-install hook mints the
// Gitea token and whose catalyst-api writes the peer access.
var gateChecks = []string{"HelmRelease flux-system/bp-catalyst-platform", "HelmRelease flux-system/bp-gitea"}

func seedObjects(t *testing.T, objs []object) (gate, seed object) {
	t.Helper()
	return find(objs, "Kustomization", "flux-system", "seed-repo-gate"), find(objs, "Kustomization", "flux-system", "seed-repo")
}

func TestSeedRenderOneRegion(t *testing.T) {
	gate, seed := seedObjects(t, render(t, regionTemplate+"base"))
	if gate == nil || seed == nil {
		t.Fatal("one region: the base renders no Kustomization seed-repo or seed-repo-gate")
	}
	if got := checks(gate); !reflect.DeepEqual(got, gateChecks) {
		t.Fatalf("one region: the gate checks %q, want %q", got, gateChecks)
	}
	if p := seed["spec"].(map[string]interface{})["patches"]; p != nil {
		t.Fatalf("one region: seed-repo patches its Job (%v); only the writer of two regions does", p)
	}
	if !reflect.DeepEqual(seed["spec"].(map[string]interface{})["dependsOn"], []interface{}{map[string]interface{}{"name": "seed-repo-gate"}}) {
		t.Fatalf("seed-repo depends on %v, want the gate", seed["spec"].(map[string]interface{})["dependsOn"])
	}
	for _, k := range []object{gate, seed} {
		if _, err := os.Stat(filepath.Join(repoRoot, str(k, "spec", "path"), "kustomization.yaml")); err != nil {
			t.Fatalf("%s: path: %v", str(k, "metadata", "name"), err)
		}
	}
	job := find(render(t, repoRoot+str(seed, "spec", "path")), "Job", "catalyst", "seed-repo")
	if job == nil {
		t.Fatal("the path of seed-repo renders no Job catalyst/seed-repo")
	}
	pod := job["spec"].(map[string]interface{})["template"].(map[string]interface{})["spec"].(map[string]interface{})
	c := pod["containers"].([]interface{})[0].(map[string]interface{})
	v := pod["volumes"].([]interface{})[0].(map[string]interface{})
	m := c["volumeMounts"].([]interface{})[0].(map[string]interface{})
	args := strings.Join(toStrings(c["args"]), " ")
	if pod["serviceAccountName"] != "seed-repo" || str(v, "secret", "secretName") != "cutover-secondary-kubeconfigs" ||
		v["secret"].(map[string]interface{})["optional"] != true ||
		m["mountPath"] != "/secondary-kubeconfigs" || m["name"] != v["name"] ||
		!strings.Contains(args, "--peer-kubeconfigs=/secondary-kubeconfigs") || !strings.Contains(args, "--git-token-secret=catalyst-system/catalyst-gitea-token") {
		t.Fatalf("the Job does not read the peers through the mounted Secret of the last cutover step: %v", pod)
	}
	access := render(t, repoRoot+str(gate, "spec", "path"))
	if find(access, "ServiceAccount", "catalyst", "seed-repo") == nil {
		t.Fatal("the gate applies no ServiceAccount catalyst/seed-repo")
	}
	for _, o := range access {
		rules, _ := o["rules"].([]interface{})
		for _, r := range rules {
			if verbs := toStrings(r.(map[string]interface{})["verbs"]); !reflect.DeepEqual(verbs, []string{"get"}) {
				t.Fatalf("%s %s grants %q, want get only", str(o, "kind"), str(o, "metadata", "namespace"), verbs)
			}
		}
	}
	b, err := os.ReadFile(regionTemplate + "base/seed-repo-kustomization.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if n := len(regexp.MustCompile(`(?m)^      newTag: [0-9a-f]{7,40}$`).FindAll(b, -1)); n != 1 {
		t.Fatalf("seed-repo-kustomization.yaml holds %d newTag lines, the pin of build-sovereign-ops needs exactly 1", n)
	}
}

func TestSeedRenderTwoRegions(t *testing.T) {
	gate, seed := seedObjects(t, render(t, regionTemplate+"multi-region"))
	if gate == nil || seed == nil {
		t.Fatal("two regions: the writer renders no Kustomization seed-repo or seed-repo-gate")
	}
	if got := checks(gate); !reflect.DeepEqual(got, gateChecks) {
		t.Fatalf("two regions: the writer's gate checks %q, want %q", got, gateChecks)
	}
	// The writer's Job waits at the mount of the peer Secret: the volume of
	// catalyst/cutover-secondary-kubeconfigs (volume 0, asserted in the one
	// region test) is made not optional.
	patches, _ := seed["spec"].(map[string]interface{})["patches"].([]interface{})
	if len(patches) != 1 {
		t.Fatalf("two regions: the writer's seed-repo carries %d patches, want 1", len(patches))
	}
	p := patches[0].(map[string]interface{})
	ops := regexp.MustCompile(`\s+`).ReplaceAllString(str(p, "patch"), " ")
	if str(p, "target", "kind") != "Job" || str(p, "target", "name") != "seed-repo" ||
		ops != "- op: replace path: /spec/template/spec/volumes/0/secret/optional value: false" {
		t.Fatalf("two regions: the writer's Job does not wait for the peer Secret: %v", p)
	}
	follower := render(t, regionTemplate+"multi-region-follower")
	if gate, seed := seedObjects(t, follower); gate != nil || seed != nil {
		t.Fatal("two regions: the follower renders the seed; only the writer seeds")
	}
	if find(follower, "Kustomization", "flux-system", "sovereign-intent") == nil {
		t.Fatal("the follower overlay rendered nothing of the base")
	}
}

func toStrings(v interface{}) []string {
	list, _ := v.([]interface{})
	out := make([]string, 0, len(list))
	for _, s := range list {
		out = append(out, s.(string))
	}
	return out
}

// TestFirstBootRootLetsGoOfTheSeededRoots holds the hand-over of ADR-0017
// decision 1. The first-boot root sovereign-root and, after the seed, the
// Sovereign's own Git both hold the objects of RootKustomizations. In a root
// folder that brings the seed each of them carries ssa: IfNotPresent, so
// sovereign-root creates it and never writes it again. A folder without the
// seed has no other writer, so there none of them carries it. No other object
// carries it: only what the seed commits has a second writer.
func TestFirstBootRootLetsGoOfTheSeededRoots(t *testing.T) {
	const ssa = "kustomize.toolkit.fluxcd.io/ssa"
	folders, err := filepath.Glob(repoRoot + "clusters/_template/root/*/kustomization.yaml")
	if err != nil {
		t.Fatal(err)
	}
	byProvider, err := filepath.Glob(repoRoot + "clusters/_template/providers/*/root/*/kustomization.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if len(folders) == 0 || len(byProvider) == 0 {
		t.Fatalf("root folders: %d shared, %d of a provider", len(folders), len(byProvider))
	}
	withSeed, without := 0, 0
	for _, f := range append(folders, byProvider...) {
		dir := filepath.Dir(f)
		name, _ := filepath.Rel(repoRoot+"clusters/_template", dir)
		objs := render(t, dir)
		want := ""
		if find(objs, "Kustomization", "flux-system", "sovereign-region-bootstrap") != nil {
			want = "IfNotPresent"
			withSeed++
		} else {
			without++
		}
		seeded := map[string]bool{}
		for _, n := range RootKustomizations {
			seeded[n] = true
			o := find(objs, "Kustomization", "flux-system", n)
			if o == nil {
				if n == "infrastructure-providers" && strings.HasSuffix(name, "secondary") {
					continue
				}
				t.Errorf("%s: no Kustomization %s", name, n)
				continue
			}
			if got := str(o, "metadata", "annotations", ssa); got != want {
				t.Errorf("%s: %s carries %s %q, want %q", name, n, ssa, got, want)
			}
		}
		for _, o := range objs {
			if n := str(o, "metadata", "name"); !seeded[n] && str(o, "metadata", "annotations", ssa) != "" {
				t.Errorf("%s: %s carries %s, but the seed does not commit it", name, n, ssa)
			}
		}
	}
	if withSeed == 0 || without == 0 {
		t.Errorf("%d root folders with the seed, %d without: both kinds were expected", withSeed, without)
	}
}
