package releasebuild

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// realTree is the source tree of this checkout.
const realTree = "../../../../.."

// realKit reads the kit of this checkout with the value sets of the build, as
// the build reads it: every file of clusters/_template, the overlay of every
// provider pack included.
func realKit(t *testing.T) *kitSources {
	t.Helper()
	dir := t.TempDir()
	err := copyTree(filepath.Join(realTree, kitDir), filepath.Join(dir, kitDir), "")
	if err == nil {
		err = copyTree(filepath.Join(realTree, "tests", "fixtures", "variables"), filepath.Join(dir, "tests", "fixtures", "variables"), "")
	}
	if err != nil {
		t.Fatal(err)
	}
	sets, err := readValueSets(dir, defaultValueSets)
	if err != nil {
		t.Fatal(err)
	}
	sets, _ = capabilitySets(sets) // as the build does
	k, err := readKit(dir, sets)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// writeTree writes files (slash path -> content) under a new folder.
func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for p, c := range files {
		f := filepath.Join(dir, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(f), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte(c), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// layerSlot is a kit slot that reads, through valuesFrom, a Secret value at a
// targetPath (not a layer) and then the layers named.
func layerSlot(layers ...string) string {
	s := `apiVersion: source.toolkit.fluxcd.io/v1
kind: HelmRepository
metadata: {name: repo, namespace: flux-system}
spec: {type: oci, url: oci://ghcr.io/openova-io}
---
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata: {name: bp-a, namespace: flux-system}
spec:
  chart: {spec: {chart: bp-a, version: 1.0.0, sourceRef: {kind: HelmRepository, name: repo}}}
  values: {a: {x: 1, z: inline}}
  valuesFrom:
    - {kind: Secret, name: creds, valuesKey: token, targetPath: a.token}
`
	for _, l := range layers {
		kind, name, _ := strings.Cut(l, " ")
		s += "    - {kind: " + kind + ", name: " + name + ", optional: true}\n"
	}
	return s
}

// layerDoc is the ConfigMap flux-system/<name> with a values document that a
// substitution turns on.
func layerDoc(name string) string {
	return `apiVersion: v1
kind: ConfigMap
metadata: {name: ` + name + `, namespace: flux-system}
data:
  values.yaml: |
    a:
      z: layer
      enabled: ${ON:=false}
`
}

// TestLayersRenderWithTheDocumentsOfTheKit: a slot that reads a values
// document the kit holds renders, with every value set, once with its own
// values and once more with that document merged under them, as Flux merges:
// the slot's values win, the document adds what they leave out, and a
// substitution of the value set turns the document's switch on.
func TestLayersRenderWithTheDocumentsOfTheKit(t *testing.T) {
	tree := writeTree(t, map[string]string{
		kitDir + "/bootstrap-kit/01-a.yaml":  layerSlot("ConfigMap layer-a"),
		kitDir + "/sovereign-tls/layer.yaml": layerDoc("layer-a"),
	})
	k, err := readKit(tree, []map[string]string{{}, {"ON": "true"}})
	if err != nil || len(k.problems) != 0 || len(k.slots) != 1 {
		t.Fatalf("readKit: %v %q", err, k.problems)
	}
	s := k.slots[0]
	if want := []map[string]interface{}{{"a": map[string]interface{}{"x": 1.0, "z": "inline"}}, {"a": map[string]interface{}{"x": 1.0, "z": "inline"}}}; !reflect.DeepEqual(s.values, want) {
		t.Errorf("the slot's own values changed: %v", s.values)
	}
	want := []layered{
		{0, "ConfigMap flux-system/layer-a", map[string]interface{}{"a": map[string]interface{}{"x": 1.0, "z": "inline", "enabled": false}}},
		{1, "ConfigMap flux-system/layer-a", map[string]interface{}{"a": map[string]interface{}{"x": 1.0, "z": "inline", "enabled": true}}},
	}
	if !reflect.DeepEqual(s.layered, want) {
		t.Errorf("layered renderings:\n got %v\nwant %v", s.layered, want)
	}
}

// packLayer is a layer that only provider packs hold, which runtimeLayers
// names with the folder of every pack, clusters/_template/providers/*/;
// onePackLayer is one it names with the folder of the local pack alone.
const (
	packLayer    = "provider-values-bp-machine-operations"
	onePackLayer = "compliance-policy-values"
)

// TestLayersTheBuildCannotRenderWithAreRefused: a layer whose document the kit
// does not hold fails the build, named, unless runtimeLayers names its
// writer; so does a layer the kit holds twice, one that holds no document
// under the key the slot reads, and a whole Secret. A document under
// clusters/_template/providers/<pack>/ belongs to that pack: a layer only
// packs hold passes when runtimeLayers names the folder of each of them, or
// the folder of every pack, and fails when it misses one, when a pack holds it
// twice or when the shared kit holds it too.
func TestLayersTheBuildCannotRenderWithAreRefused(t *testing.T) {
	cases := []struct {
		name  string
		files map[string]string
		want  string
	}{
		{"a ConfigMap born later that runtimeLayers does not name", map[string]string{kitDir + "/bootstrap-kit/01-a.yaml": layerSlot("ConfigMap born-later")},
			"it reads the values document ConfigMap flux-system/born-later (key values.yaml) through valuesFrom, which no file of the kit holds and runtimeLayers does not name"},
		{"a whole Secret", map[string]string{kitDir + "/bootstrap-kit/01-a.yaml": layerSlot("Secret extra")},
			"it reads the values document Secret flux-system/extra (key values.yaml)"},
		{"two documents of one layer", map[string]string{kitDir + "/bootstrap-kit/01-a.yaml": layerSlot("ConfigMap layer-a"),
			kitDir + "/one/layer.yaml": layerDoc("layer-a"), kitDir + "/two/layer.yaml": layerDoc("layer-a")},
			"the kit holds 2 documents of ConfigMap flux-system/layer-a"},
		{"a document without the key", map[string]string{kitDir + "/bootstrap-kit/01-a.yaml": layerSlot("ConfigMap layer-a"),
			kitDir + "/one/layer.yaml": strings.Replace(layerDoc("layer-a"), "values.yaml:", "other.yaml:", 1)},
			"the kit's document of ConfigMap flux-system/layer-a holds no key values.yaml with value set 1"},
		{"a key that holds no values document", map[string]string{kitDir + "/bootstrap-kit/01-a.yaml": layerSlot("ConfigMap layer-a"),
			kitDir + "/one/layer.yaml": strings.Replace(layerDoc("layer-a"), "    a:\n      z: layer\n      enabled: ${ON:=false}\n", "    - a list, not a map\n", 1)},
			"the key values.yaml of the kit's document of ConfigMap flux-system/layer-a is no values document with value set 1: error unmarshaling JSON"},
		{"a layer runtimeLayers names", map[string]string{kitDir + "/bootstrap-kit/01-a.yaml": layerSlot("ConfigMap platform-placement")}, ""},
		{"a layer only the packs runtimeLayers names hold", map[string]string{kitDir + "/bootstrap-kit/01-a.yaml": layerSlot("ConfigMap " + packLayer),
			kitDir + "/providers/huawei/values/" + packLayer + ".yaml": layerDoc(packLayer), kitDir + "/providers/local/values/" + packLayer + ".yaml": layerDoc(packLayer)}, ""},
		{"a layer every pack may hold, held by a third pack", map[string]string{kitDir + "/bootstrap-kit/01-a.yaml": layerSlot("ConfigMap " + packLayer),
			kitDir + "/providers/huawei/values/" + packLayer + ".yaml": layerDoc(packLayer), kitDir + "/providers/hetzner/values/" + packLayer + ".yaml": layerDoc(packLayer)}, ""},
		{"a layer one pack holds, held by another pack too", map[string]string{kitDir + "/bootstrap-kit/01-a.yaml": layerSlot("ConfigMap " + onePackLayer),
			kitDir + "/providers/local/kit/policy-values.yaml": layerDoc(onePackLayer), kitDir + "/providers/hetzner/values/" + onePackLayer + ".yaml": layerDoc(onePackLayer)},
			"which only the provider packs [hetzner local] hold, and runtimeLayers does not name the folder of [hetzner]"},
		{"a layer only its own pack holds", map[string]string{kitDir + "/bootstrap-kit/01-a.yaml": layerSlot("ConfigMap " + onePackLayer),
			kitDir + "/providers/local/kit/policy-values.yaml": layerDoc(onePackLayer)}, ""},
		{"a layer only a pack holds that runtimeLayers does not name", map[string]string{kitDir + "/bootstrap-kit/01-a.yaml": layerSlot("ConfigMap pack-only"),
			kitDir + "/providers/huawei/values/pack-only.yaml": layerDoc("pack-only")},
			"which only the provider packs [huawei] hold, and runtimeLayers does not name the folder of [huawei]"},
		{"a layer the shared kit and a pack hold", map[string]string{kitDir + "/bootstrap-kit/01-a.yaml": layerSlot("ConfigMap layer-a"),
			kitDir + "/one/layer.yaml": layerDoc("layer-a"), kitDir + "/providers/huawei/values/layer-a.yaml": layerDoc("layer-a")},
			"which the shared kit holds and the provider packs [huawei] hold too"},
		{"two documents of one layer in a pack", map[string]string{kitDir + "/bootstrap-kit/01-a.yaml": layerSlot("ConfigMap " + packLayer),
			kitDir + "/providers/huawei/values/one.yaml": layerDoc(packLayer), kitDir + "/providers/huawei/values/two.yaml": layerDoc(packLayer),
			kitDir + "/providers/local/values/" + packLayer + ".yaml": layerDoc(packLayer)},
			"the provider pack huawei holds 2 documents of ConfigMap flux-system/" + packLayer},
	}
	for _, c := range cases {
		k, err := readKit(writeTree(t, c.files), []map[string]string{{}})
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		got := strings.Join(k.problems, "\n")
		if c.want == "" && got != "" || c.want != "" && (len(k.problems) != 1 || !strings.Contains(got, c.want) || !strings.Contains(got, "01-a.yaml (HelmRelease bp-a)")) {
			t.Errorf("%s: problems %q, want one naming the slot and %q", c.name, got, c.want)
		}
	}
}

// TestAKitReadWithNoValueSetIsRefused: without a value set no slot is read,
// so no layer is judged; the read fails instead of passing on nothing.
func TestAKitReadWithNoValueSetIsRefused(t *testing.T) {
	tree := writeTree(t, map[string]string{kitDir + "/bootstrap-kit/01-a.yaml": layerSlot("ConfigMap born-later")})
	if k, err := readKit(tree, nil); err == nil || !strings.Contains(err.Error(), "no value set") {
		t.Errorf("readKit with no value set: %v, %v; want an error that says so", k, err)
	}
}

// TestEveryLayerOfTheKitIsRenderedOrNamed: on the real tree, every values
// document a slot of the kit reads through valuesFrom is either held by the
// shared kit, and so rendered with, or named in runtimeLayers with its writer
// or the folder of each provider pack that holds it; every
// name of runtimeLayers is read by a slot (none is stale); and the slot of
// bp-cilium renders with the mesh layer of sovereign-tls, the mesh turned on
// in a value set of the build. A new layer of the kit fails this test.
func TestEveryLayerOfTheKitIsRenderedOrNamed(t *testing.T) {
	k := realKit(t)
	for _, p := range k.layerProblems {
		t.Errorf("a layer of the kit the build does not render with: %s", p)
	}
	read := map[string]bool{}
	var cilium *slot
	for _, s := range k.slots {
		for _, l := range s.layers {
			read[l.String()] = true
		}
		if strings.Contains(s.where, "(HelmRelease bp-cilium)") {
			cilium = s
		}
	}
	for name := range runtimeLayers {
		if !read[name] {
			t.Errorf("runtimeLayers names %s, which no slot of the kit reads", name)
		}
	}
	if cilium == nil {
		t.Fatal("the kit has no slot of bp-cilium")
	}
	on := false
	for _, l := range cilium.layered {
		c, _ := l.values["cilium"].(map[string]interface{})
		mesh, _ := c["clustermesh"].(map[string]interface{})
		on = on || strings.Contains(l.from, "ConfigMap flux-system/cilium-mesh-values") && mesh["useAPIServer"] == true
	}
	if !on {
		t.Errorf("no rendering of %s turns the mesh API server on with the mesh layer: %v", cilium.where, cilium.layered)
	}
}

// TestTheReleaseListsTheMeshAPIServer: the slot of bp-cilium of the real kit,
// with the chart of this tree and, as its dependency cilium, the stand-in of
// the release fixture (tests/fixtures/release/charts/cilium-1.19.3: the
// upstream chart's switch and image of the mesh API server, so the test
// downloads nothing), gives the build the image of Cilium's mesh API server,
// which a region of a two-region Sovereign pulls as soon as the mesh layer
// exists: a release without it leaves that region's mesh API server without
// its image.
func TestTheReleaseListsTheMeshAPIServer(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Fatal("helm is not on PATH: the build renders with it")
	}
	chart := filepath.Join(t.TempDir(), "bp-cilium")
	if err := copyTree(filepath.Join(realTree, "platform", "cilium", "chart"), chart, "charts"); err != nil {
		t.Fatal(err)
	}
	if err := copyTree(filepath.Join(fixture, "charts", "cilium-1.19.3"), filepath.Join(chart, "charts", "cilium"), ""); err != nil {
		t.Fatal(err)
	}
	k := realKit(t)
	var j *chartJob
	for _, s := range k.slots {
		if strings.Contains(s.where, "(HelmRelease bp-cilium)") {
			j = &chartJob{r: s.chart, where: s.where, slots: []*slot{s}}
		}
	}
	if j == nil {
		t.Fatal("the kit has no slot of bp-cilium")
	}
	d := deps{
		fetch: func(_ context.Context, _ ref, dst string) (string, error) {
			out := filepath.Join(dst, "bp-cilium")
			return out, copyTree(chart, out, "")
		},
		render: helmTemplate("helm"),
	}
	images, err := chartImages(context.Background(), d, j, t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var mesh []string
	for _, f := range images {
		if strings.HasPrefix(f.value, "quay.io/cilium/clustermesh-apiserver:") {
			mesh = append(mesh, f.value+" ("+f.where+")")
		}
	}
	if len(mesh) == 0 {
		t.Fatalf("the renderings of %s list no image quay.io/cilium/clustermesh-apiserver, which the mesh API server of a two-region Sovereign pulls", j.where)
	}
	t.Logf("the mesh API server's image: %s", strings.Join(mesh, "; "))
}

// TestTheReleaseListsTheCapabilitiesOfACreation: the slots of the capabilities
// a creation may switch on (bp-bge by MODEL_PLANE_EMBEDDINGS, bp-speech by
// MODEL_PLANE_TRANSCRIPTION, bp-keycloak by KEYCLOAK_OPEN_BANKING), with the
// charts of this tree, give the build the image the capability runs. The first
// two charts render nothing until their key is true, the third no open-banking
// init container, so a release built without a value set that holds the keys
// leaves a Sovereign created with them without the images. Each such image is
// listed with its key and no other, and every image a rendering with all of them
// off holds is listed with none, so the copy leaves out no image of the platform
// and none of a capability that is on. The test downloads nothing: the library chart of the first two gives no object and is an empty
// stand-in, the dependencies of the third lie in this tree (own).
func TestTheReleaseListsTheCapabilitiesOfACreation(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Fatal("helm is not on PATH: the build renders with it")
	}
	k := realKit(t)
	sets, err := readValueSets(realTree, defaultValueSets)
	if err != nil {
		t.Fatal(err)
	}
	_, only := capabilitySets(sets)
	// An Organization installs a listed Blueprint of another class without the
	// kit's key, and its image would not be in the region's registry.
	for name, c := range map[string]struct {
		folder, image, key string
		own                bool
	}{
		"bp-bge":      {"bge", "michaelf34/infinity:", "MODEL_PLANE_EMBEDDINGS", false},
		"bp-speech":   {"speech", "speaches-ai/speaches:", "MODEL_PLANE_TRANSCRIPTION", false},
		"bp-keycloak": {"keycloak", "openova-io/openova/keycloak-fapi-consent:", "KEYCLOAK_OPEN_BANKING", true},
	} {
		t.Run(name, func(t *testing.T) {
			var bp struct {
				Spec struct{ Class, Visibility string }
			}
			b, err := os.ReadFile(filepath.Join(realTree, "platform", c.folder, "blueprint.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			if err := yaml.Unmarshal(b, &bp); err != nil {
				t.Fatal(err)
			}
			if bp.Spec.Class != "platform-component" || bp.Spec.Visibility != "unlisted" {
				t.Errorf("%s is %s and %s: the image of a capability is copied by the kit's key alone, so only the kit may install its Blueprint",
					name, bp.Spec.Visibility, bp.Spec.Class)
			}
			standIn, skip := map[string]string{
				"charts/common/Chart.yaml": "apiVersion: v2\nname: common\nversion: 0.1.3\ntype: library\n",
			}, "charts"
			if c.own {
				standIn, skip = map[string]string{"charts/.keep": ""}, "charts/secrets-lib"
			}
			chart := writeTree(t, standIn)
			if err := copyTree(filepath.Join(realTree, "platform", c.folder, "chart"), chart, skip); err != nil {
				t.Fatal(err)
			}
			if c.own {
				if err := copyTree(filepath.Join(realTree, "platform", "secrets-lib", "chart"), filepath.Join(chart, "charts", "secrets-lib"), "tests"); err != nil {
					t.Fatal(err)
				}
			}
			var j *chartJob
			for _, s := range k.slots {
				if strings.Contains(s.where, "(HelmRelease "+name+")") {
					j = &chartJob{r: s.chart, where: s.where, slots: []*slot{s}}
				}
			}
			if j == nil {
				t.Fatalf("the kit has no slot of %s", name)
			}
			d := deps{
				fetch: func(_ context.Context, _ ref, dst string) (string, error) {
					out := filepath.Join(dst, name)
					return out, copyTree(chart, out, "")
				},
				render: helmTemplate("helm"),
			}
			images, err := chartImages(context.Background(), d, j, t.TempDir(), only)
			if err != nil {
				t.Fatal(err)
			}
			listed := map[string]string{} // an image, and the keys the release lists it with
			for _, f := range capabilityImages(images) {
				if was, ok := listed[f.value]; ok && was != f.only {
					t.Errorf("%s is listed with %q and with %q", f.value, was, f.only)
				}
				listed[f.value] = f.only
			}
			for _, f := range images {
				if f.only == "" && listed[f.value] != "" {
					t.Errorf("%s runs with every capability off and is listed with %s", f.value, listed[f.value])
				}
			}
			ran := false
			for image, keys := range listed {
				if keys != "" {
					t.Logf("%s: %s", keys, image)
				}
				if strings.Contains(image, c.image) {
					ran = true
					if keys != c.key {
						t.Errorf("%s is listed with %q, want %q", image, keys, c.key)
					}
				} else if keys != "" && keys != c.key {
					t.Errorf("%s of %s is listed with %q", image, name, keys)
				}
			}
			if !ran {
				t.Errorf("the renderings of %s list no image %s, which a Sovereign created with this capability pulls", j.where, c.image)
			}
		})
	}
}
