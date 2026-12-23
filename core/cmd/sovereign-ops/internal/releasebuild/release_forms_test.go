package releasebuild

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// blueprintDoc is a blueprint.yaml whose spec.manifests.chart is chart.
func blueprintDoc(name, version, chart string) string {
	return "apiVersion: catalyst.openova.io/v1\nkind: Blueprint\nmetadata: {name: " + name + "}\n" +
		"spec:\n  version: " + version + "\n  manifests: {chart: " + chart + "}\n"
}

// TestABlueprintMayNameItsOwnChartFolder: ./chart is the chart published
// under the name of the Blueprint; any other path is no published chart and
// stays unreadable.
func TestABlueprintMayNameItsOwnChartFolder(t *testing.T) {
	tree := writeTree(t, map[string]string{
		"platform/a/blueprint.yaml": blueprintDoc("bp-a", "1.2.3", "./chart"),
		"platform/b/blueprint.yaml": blueprintDoc("bp-b", "2.0.0", "bp-b"),
		"platform/c/blueprint.yaml": blueprintDoc("bp-c", "3.0.0", "./other"),
		"products/d/blueprint.yaml": blueprintDoc("bp-d", "4.0.0", "../a/chart"),
	})
	charts, err := blueprintCharts(tree, "registry.example", "charts")
	if err != nil {
		t.Fatal(err)
	}
	got, unread := map[string]string{}, []string{}
	for _, c := range charts {
		if r, err := parseRef(c.value); err != nil {
			unread = append(unread, c.where)
		} else {
			got[c.where] = r.String()
		}
	}
	want := map[string]string{
		"platform/a/blueprint.yaml": "registry.example/charts/bp-a:1.2.3",
		"platform/b/blueprint.yaml": "registry.example/charts/bp-b:2.0.0",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("charts:\n got %v\nwant %v", got, want)
	}
	if wantUnread := []string{"platform/c/blueprint.yaml", "products/d/blueprint.yaml"}; !reflect.DeepEqual(unread, wantUnread) {
		t.Errorf("references the build cannot read: %v, want %v", unread, wantUnread)
	}
}

// TestEveryBlueprintOfTheCatalogNamesAChart: the build reads a chart reference
// from every blueprint.yaml of this checkout, and one that names its own chart
// folder has the name that chart is published under.
func TestEveryBlueprintOfTheCatalogNamesAChart(t *testing.T) {
	charts, err := blueprintCharts(realTree, "registry.example", "charts")
	if err != nil {
		t.Fatal(err)
	}
	own := 0
	for _, c := range charts {
		r, err := parseRef(c.value)
		if err != nil {
			t.Errorf("%s: %v", c.where, err)
			continue
		}
		var bp struct {
			Spec struct{ Manifests struct{ Chart string } }
		}
		if err := yaml.Unmarshal(readFile(filepath.Join(realTree, c.where)), &bp); err != nil {
			t.Fatal(err)
		}
		if bp.Spec.Manifests.Chart != ownChart {
			continue
		}
		own++
		var chart struct{ Name string }
		file := filepath.Join(realTree, filepath.Dir(c.where), "chart", "Chart.yaml")
		if err := yaml.Unmarshal(readFile(file), &chart); err != nil {
			t.Fatal(err)
		}
		if want := "registry.example/charts/" + chart.Name; r.Host+"/"+r.Repo != want {
			t.Errorf("%s: the build reads the chart %s, and the chart is published as %s", c.where, r, want)
		}
	}
	if len(charts) == 0 || own == 0 {
		t.Fatalf("%d Blueprints, %d with their own chart folder: the test reads nothing", len(charts), own)
	}
}

// patchDoc is a patch of the release bp-a with the spec given.
func patchDoc(release, spec string) string {
	return "apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata: {name: " + release + ", namespace: flux-system}\nspec: " + spec + "\n"
}

const patchKustomization = "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\npatches:\n  - path: values.yaml\n"

// TestAPatchOfAReleaseIsRenderedNotListed: a HelmRelease document that a
// kustomization.yaml names as a patch is no release: the slot it patches is
// rendered once more, per rendering, with its values on top.
func TestAPatchOfAReleaseIsRenderedNotListed(t *testing.T) {
	k, err := readKit(writeTree(t, map[string]string{
		kitDir + "/bootstrap-kit/01-a.yaml":            layerSlot("ConfigMap layer-a"),
		kitDir + "/sovereign-tls/layer.yaml":           layerDoc("layer-a"),
		kitDir + "/providers/p/one/kustomization.yaml": patchKustomization,
		kitDir + "/providers/p/one/values.yaml":        patchDoc("bp-a", "{values: {a: {z: patched, up: true}}}"),
	}), []map[string]string{{}})
	if err != nil || len(k.problems) != 0 || len(k.slots) != 1 {
		t.Fatalf("readKit: %v %q, %d slots", err, k.problems, len(k.slots))
	}
	where := "the patch " + kitDir + "/providers/p/one/values.yaml (HelmRelease bp-a)"
	want := []layered{
		{0, "ConfigMap flux-system/layer-a", map[string]interface{}{"a": map[string]interface{}{"x": 1.0, "z": "inline", "enabled": false}}},
		{0, where, map[string]interface{}{"a": map[string]interface{}{"x": 1.0, "z": "patched", "up": true}}},
		{0, "ConfigMap flux-system/layer-a and " + where, map[string]interface{}{"a": map[string]interface{}{"x": 1.0, "z": "patched", "up": true, "enabled": false}}},
	}
	if got := k.slots[0].layered; !reflect.DeepEqual(got, want) {
		t.Errorf("renderings:\n got %v\nwant %v", got, want)
	}
}

// TestAPatchTheBuildCannotFollowFails: a patch hides nothing. One of no slot,
// one that changes more than values, one with a target, and a HelmRelease
// without a chart that no kustomization.yaml names all fail.
func TestAPatchTheBuildCannotFollowFails(t *testing.T) {
	for name, c := range map[string]struct{ kustomization, patch, want string }{
		"of no slot":    {patchKustomization, patchDoc("bp-z", "{values: {a: 1}}"), "it patches the release flux-system/bp-z, which no slot of the kit is"},
		"of the chart":  {patchKustomization, patchDoc("bp-a", "{chart: {spec: {version: 2.0.0}}}"), "the patch sets spec.chart of the release"},
		"of no value":   {patchKustomization, patchDoc("bp-a", "{}"), "the patch holds no spec.values"},
		"with a target": {patchKustomization + "    target: {kind: HelmRelease}\n", patchDoc("bp-a", "{values: {a: {x: 2}}}"), "is not an OCI HelmRepository"},
		"unnamed":       {"kind: Kustomization\n", patchDoc("bp-a", "{values: {a: {x: 2}}}"), "is not an OCI HelmRepository"},
	} {
		t.Run(name, func(t *testing.T) {
			k, err := readKit(writeTree(t, map[string]string{
				kitDir + "/bootstrap-kit/01-a.yaml":            layerSlot(),
				kitDir + "/providers/p/one/kustomization.yaml": c.kustomization,
				kitDir + "/providers/p/one/values.yaml":        c.patch,
			}), []map[string]string{{}})
			text := ""
			if err != nil {
				text = err.Error()
			} else {
				text = strings.Join(k.problems, "\n")
			}
			if !strings.Contains(text, c.want) {
				t.Errorf("got %q, want %q", text, c.want)
			}
		})
	}
}

// localPath is the release local-path of the local pack, from the source
// given.
func localPath(source string) string {
	return patchDoc("local-path", "{chart: {spec: {chart: ./deploy, sourceRef: {kind: GitRepository, name: "+source+"}}}}")
}

// TestOnlyTheNamedReleaseMayHaveAGitChart: the release unlisted names is left
// out and named in the output; the same release from another source, and the
// same source in another file, fail.
func TestOnlyTheNamedReleaseMayHaveAGitChart(t *testing.T) {
	const file = kitDir + "/providers/local/kit/local-path.yaml"
	for name, c := range map[string]struct {
		file, source     string
		listed, problems int
	}{
		"the named release":     {file, "local-path-provisioner", 1, 0},
		"another source":        {file, "other", 0, 1},
		"another file or cloud": {kitDir + "/providers/p/kit/local-path.yaml", "local-path-provisioner", 0, 1},
	} {
		t.Run(name, func(t *testing.T) {
			k, err := readKit(writeTree(t, map[string]string{c.file: localPath(c.source)}), []map[string]string{{}})
			if err != nil || len(k.slots) != 0 || len(k.notListed) != c.listed || len(k.problems) != c.problems {
				t.Fatalf("err %v, %d slots, not listed %q, problems %q", err, len(k.slots), k.notListed, k.problems)
			}
		})
	}
}

// TestARequiredTargetPathRendersWithAPlaceholder: every rendering of a slot
// holds the placeholder at each required targetPath, over an inline value and
// inside a list, the value set's own value where the entry reads a Sovereign
// variable, and nothing at an optional one; the slot's own values stay. A
// value set without the variable is a problem.
func TestARequiredTargetPathRendersWithAPlaceholder(t *testing.T) {
	doc := patchDoc("bp-a", `
  chart: {spec: {chart: bp-a, version: 1.0.0, sourceRef: {kind: HelmRepository, name: repo}}}
  values: {store: [{name: default, bucket: ""}], keep: 1}
  valuesFrom:
    - {kind: Secret, name: s, valuesKey: bucket, targetPath: "store[0].bucket"}
    - {kind: Secret, name: s, valuesKey: url, targetPath: "store[1].config.s3Url"}
    - {kind: Secret, name: s, valuesKey: key, targetPath: cloud.accessKey}
    - {kind: Secret, name: s, valuesKey: other, targetPath: cloud.other, optional: true}
    - {kind: ConfigMap, name: sovereign-variables, valuesKey: CHECKSUM, targetPath: "store[0].checksum"}`)
	repo, _, _ := strings.Cut(layerSlot(), "---\n")
	tree := writeTree(t, map[string]string{kitDir + "/bootstrap-kit/01-a.yaml": repo + "---\n" + doc})
	if k, err := readKit(tree, []map[string]string{{"CHECKSUM": ""}, {}}); err != nil || len(k.problems) != 1 || !strings.Contains(k.problems[0], "value set 2 does not hold CHECKSUM") {
		t.Fatalf("a value set without the variable: %v %+v", err, k)
	}
	k, err := readKit(tree, []map[string]string{{"CHECKSUM": ""}, {"CHECKSUM": "CRC32"}})
	if err != nil || len(k.problems) != 0 || len(k.slots) != 1 {
		t.Fatalf("readKit: %v %+v", err, k)
	}
	s := k.slots[0]
	if first, err := s.withTargets(0, s.values[0]); err != nil || first["store"].([]interface{})[0].(map[string]interface{})["checksum"] != "" {
		t.Errorf("the empty variable of value set 1: %v %v", err, first)
	}
	got, err := s.withTargets(1, s.values[1])
	if err != nil {
		t.Fatal(err)
	}
	set := targetPlaceholder
	want := map[string]interface{}{"keep": 1.0, "cloud": map[string]interface{}{"accessKey": set}, "store": []interface{}{
		map[string]interface{}{"name": "default", "bucket": set, "checksum": "CRC32"},
		map[string]interface{}{"config": map[string]interface{}{"s3Url": set}},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("values:\n got %v\nwant %v", got, want)
	}
	if own := s.values[1]["store"].([]interface{})[0].(map[string]interface{})["bucket"]; own != "" {
		t.Errorf("the slot's own values changed: bucket %v", own)
	}
	if _, err := s.withTargets(0, map[string]interface{}{"store": "text"}); err == nil {
		t.Error("a targetPath into a text was set")
	}
	for _, p := range []string{"", "a..b", `a\.b`, "a[x]", "a[0", "a[100]", "{a,b}", "a=b"} {
		if _, err := parseTarget(p); err == nil {
			t.Errorf("the targetPath %q was read", p)
		}
	}
}

// refusing is a chart that, like Velero's, renders only with a value that no
// inline value of its slot brings.
func refusing(t *testing.T, charts string) {
	t.Helper()
	file := filepath.Join(charts, "bp-alpha-1.0.0", "templates", "required.yaml")
	text := "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: required}\ndata: {bucket: {{ required \"bucket is required\" .Values.bucket }}}\n"
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestTheBuildRendersAChartThatNeedsASovereignValue: the whole build over the
// fixture, with a chart that refuses to render without a bucket: it succeeds
// when the slot's valuesFrom brings the bucket, and fails with the chart's
// own words when nothing does.
func TestTheBuildRendersAChartThatNeedsASovereignValue(t *testing.T) {
	for name, brought := range map[string]bool{"brought by valuesFrom": true, "brought by nothing": false} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			charts, src := filepath.Join(dir, "charts"), filepath.Join(dir, "src")
			if err := copyTree(filepath.Join(fixture, "charts"), charts, ""); err != nil {
				t.Fatal(err)
			}
			refusing(t, charts)
			if err := copyTree(fixture, src, "charts"); err != nil {
				t.Fatal(err)
			}
			if brought {
				addTarget(t, filepath.Join(src, filepath.FromSlash(kitDir), "bootstrap-kit"))
			}
			_, err := runBuild(t, src, repoOf(t, src), t.TempDir(), testDeps(registry(), charts))
			if brought && err != nil {
				t.Errorf("the build failed: %v", err)
			}
			if !brought && (err == nil || !strings.Contains(err.Error(), "bucket is required")) {
				t.Errorf("err %v, want the chart's refusal", err)
			}
		})
	}
}

// addTarget gives every HelmRelease of bp-alpha in the folder a required
// targetPath bucket.
func addTarget(t *testing.T, folder string) {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(folder, "*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	added := 0
	for _, f := range files {
		docs := strings.Split(string(readFile(f)), "\n---\n")
		for i, doc := range docs {
			var o map[string]interface{}
			if yaml.Unmarshal([]byte(doc), &o) != nil || o["kind"] != "HelmRelease" || !strings.Contains(doc, "chart: bp-alpha\n") {
				continue
			}
			spec := o["spec"].(map[string]interface{})
			from, _ := spec["valuesFrom"].([]interface{})
			spec["valuesFrom"] = append(from, map[string]interface{}{"kind": "Secret", "name": "s", "valuesKey": "b", "targetPath": "bucket"})
			b, err := yaml.Marshal(o)
			if err != nil {
				t.Fatal(err)
			}
			docs[i] = string(b)
			added++
		}
		if err := os.WriteFile(f, []byte(strings.Join(docs, "\n---\n")), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if added == 0 {
		t.Fatal("the fixture has no slot of bp-alpha")
	}
}

// TestTheKitOfThisCheckoutHasNoProblem: the build can take every release and
// manifest of the real kit, and each release it does not list is one that
// unlisted names and the kit still holds.
func TestTheKitOfThisCheckoutHasNoProblem(t *testing.T) {
	k := realKit(t)
	for _, p := range k.problems {
		t.Error(p)
	}
	if len(k.notListed) != len(unlisted) {
		t.Errorf("the kit holds %d of the %d releases unlisted names: %q", len(k.notListed), len(unlisted), k.notListed)
	}
	for _, s := range k.slots {
		for si, values := range s.values {
			if _, err := s.withTargets(si, values); err != nil {
				t.Errorf("%s: %v", s.where, err)
			}
		}
	}
}
