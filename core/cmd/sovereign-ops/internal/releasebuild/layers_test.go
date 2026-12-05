package releasebuild

import (
	"context"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// realTree is the source tree of this checkout.
const realTree = "../../../../.."

// realKit reads the kit of this checkout with the value sets of the build, as
// the hand-over scenario's fixture source holds it: every file of
// clusters/_template but the overlays of the provider packs other than the
// local pack's (tests/hermetic/handover/handover.sh, prune_tree). An overlay
// left out holds no HelmRelease that reads a values document: the test fails
// on a line valuesFrom in one of its files.
func realKit(t *testing.T) *kitSources {
	t.Helper()
	dir := t.TempDir()
	providers := filepath.Join(realTree, kitDir, "providers")
	err := filepath.WalkDir(filepath.Join(realTree, kitDir), func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(realTree, p)
		if d.IsDir() && filepath.Dir(p) == providers && d.Name() != "local" {
			err := filepath.WalkDir(p, func(q string, e fs.DirEntry, err error) error {
				if err == nil && !e.IsDir() {
					for _, line := range strings.Split(string(readFile(q)), "\n") {
						if strings.HasPrefix(strings.TrimSpace(line), "valuesFrom:") {
							t.Errorf("%s holds a valuesFrom, and the test of the layers leaves that overlay out", q)
						}
					}
				}
				return err
			})
			if err != nil {
				return err
			}
			return filepath.SkipDir
		}
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(dir, rel), 0o750)
		}
		return os.WriteFile(filepath.Join(dir, rel), readFile(p), 0o600)
	})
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

// TestLayersTheBuildCannotRenderWithAreRefused: a layer whose document the kit
// does not hold fails the build, named, unless runtimeLayers names its
// writer; so does a layer the kit holds twice, one that holds no document
// under the key the slot reads, and a whole Secret.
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
// kit, and so rendered with, or named in runtimeLayers with its writer; every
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
	images, err := chartImages(context.Background(), d, j, t.TempDir())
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
