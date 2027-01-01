package releasebuild

import (
	"context"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/controllers/pkg/release"
	"sigs.k8s.io/yaml"
)

const slotHead = `apiVersion: source.toolkit.fluxcd.io/v1
kind: HelmRepository
metadata: {name: NAME, namespace: flux-system}
spec: {type: oci, url: oci://ghcr.io/openova-io}
---
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata: {name: NAME, namespace: flux-system}
spec:
  targetNamespace: cap
  chart: {spec: {chart: CHART, version: 0.1.0, sourceRef: {kind: HelmRepository, name: NAME}}}
`

const capTemplate = `{{- if or .Values.one .Values.two }}
apiVersion: apps/v1
kind: Deployment
metadata: {name: cap}
spec:
  template:
    spec:
      containers:
        - {name: either, image: "ghcr.io/openova-io/openova/cap-either:1"}
        {{- if .Values.one }}
        - {name: one, image: "{{ .Values.image.repository }}:{{ .Values.image.tag }}"}
        - {name: shared, image: "docker.io/fixture/alpha:1.2.3"}
        {{- end }}
        {{- if .Values.two }}
        - {name: two, image: "ghcr.io/openova-io/openova/cap-two:1"}
        - {name: later, image: "ghcr.io/fixture/gamma:0.3.0"}
        - {name: large, image: "docker.io/michaelf34/infinity:1"}
        - {name: outside, image: "quay.io/fixture/cap-outside:1"}
        {{- end }}
        {{- if and .Values.one .Values.two }}
        - {name: pair, image: "ghcr.io/openova-io/openova/cap-pair:1"}
        {{- end }}
{{- end }}
`

// capabilityTree is the fixture with the gate, one chart whose images two
// switches start, and the charts that the stand-in registry serves. The chart
// names cap-one in its values, off or on, and cap-named, which nothing starts.
func capabilityTree(t *testing.T) (tree, charts string) {
	t.Helper()
	tree = filepath.Join(t.TempDir(), "src")
	if err := copyTree(fixture, tree, "charts"); err != nil {
		t.Fatal(err)
	}
	charts = filepath.Join(t.TempDir(), "charts")
	if err := copyTree(filepath.Join(fixture, "charts"), charts, ""); err != nil {
		t.Fatal(err)
	}
	slot := func(name, chart, rest string) string {
		return strings.NewReplacer("NAME", name, "CHART", chart).Replace(slotHead) + rest
	}
	kit := filepath.Join(tree, "clusters/_template/bootstrap-kit")
	putFile(t, filepath.Join(kit, "04-gate.yaml"), slot("capability-images", "bp-gate",
		"  values:\n    capabilities: \"CAP_ONE=${CAP_ONE:=false},CAP_TWO=${CAP_TWO:=false}\"\n"))
	putFile(t, filepath.Join(kit, "05-cap.yaml"), slot("bp-cap", "bp-cap",
		"  dependsOn:\n    - name: capability-images\n  values:\n    one: ${CAP_ONE:=false}\n    two: ${CAP_TWO:=false}\n"))
	replaceOnce(t, filepath.Join(kit, "kustomization.yaml"), "  - 03-", "  - 04-gate.yaml\n  - 05-cap.yaml\n  - 03-")
	putFile(t, filepath.Join(tree, "platform/cap/blueprint.yaml"), "apiVersion: catalyst.openova.io/v1\nkind: Blueprint\nmetadata:\n  name: bp-cap\nspec:\n  version: 0.1.0\n  visibility: unlisted\n")
	set := filepath.Join(tree, "tests/fixtures/variables/model-plane.env")
	putFile(t, set, string(readFile(set))+"\nCAP_ONE=true\nCAP_TWO=true\n")
	putFile(t, filepath.Join(charts, "bp-gate-0.1.0/Chart.yaml"), "apiVersion: v2\nname: bp-gate\nversion: 0.1.0\n")
	putFile(t, filepath.Join(charts, "bp-cap-0.1.0/Chart.yaml"), "apiVersion: v2\nname: bp-cap\nversion: 0.1.0\n")
	putFile(t, filepath.Join(charts, "bp-cap-0.1.0/values.yaml"), "one: false\ntwo: false\nimage:\n  repository: ghcr.io/openova-io/openova/cap-one\n  tag: \"1\"\nother:\n  image: ghcr.io/openova-io/openova/cap-named:1\n")
	putFile(t, filepath.Join(charts, "bp-cap-0.1.0/templates/cap.yaml"), capTemplate)
	return tree, charts
}

func putFile(t *testing.T, file, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(file), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func replaceOnce(t *testing.T, file, from, to string) {
	t.Helper()
	text := string(readFile(file))
	if strings.Count(text, from) != 1 {
		t.Fatalf("%s holds %q %d times", file, from, strings.Count(text, from))
	}
	putFile(t, file, strings.Replace(text, from, to, 1))
}

func capabilityRegistry() map[string]string {
	reg := registry()
	reg["ghcr.io/openova-io/bp-gate:0.1.0"], reg["ghcr.io/openova-io/bp-cap:0.1.0"] = dg("d"), dg("e")
	for _, n := range []string{"one", "two", "either", "pair", "named"} {
		reg["ghcr.io/openova-io/openova/cap-"+n+":1"] = dg("f")
	}
	reg["quay.io/fixture/cap-outside:1"] = dg("f")
	reg["docker.io/michaelf34/infinity:1"] = dg("0")
	return reg
}

// TestBuildLabelsWhatOnlyACapabilityStarts: an image carries the switches that
// start it alone, also when the values of its chart name it with the switch off.
// An image that the base starts too, one that no single switch starts and one
// that only the values name carry none, so no cutover leaves them out. The base
// wins whether its chart is read before this one (alpha) or after it (gamma).
// An image outside the project of the release (cap-outside, infinity) carries
// none: the login that copies it later may not write there.
func TestBuildLabelsWhatOnlyACapabilityStarts(t *testing.T) {
	label := func(t *testing.T, tree, charts string) map[string][]string {
		t.Helper()
		out := filepath.Join(t.TempDir(), "out")
		if _, err := runBuild(t, tree, repoOf(t, tree), out, testDeps(capabilityRegistry(), charts)); err != nil {
			t.Fatal(err)
		}
		got := map[string][]string{}
		for _, a := range readRelease(t, out).Artifacts {
			if name := path.Base(a.Path); a.Kind == release.KindImage && (strings.HasPrefix(name, "cap-") || name == "alpha" || name == "gamma" || name == "infinity") {
				got[name] = a.Capabilities
				if large := a.Fetch == release.FetchOrigin; large != (name == "infinity") {
					t.Errorf("%s is read at its own origin: %v", name, large)
				}
			}
		}
		return got
	}
	base := map[string][]string{"alpha": nil, "gamma": nil, "infinity": nil, "cap-one": nil, "cap-two": nil, "cap-either": nil, "cap-pair": nil, "cap-named": nil, "cap-outside": nil}
	labelled := map[string][]string{"alpha": nil, "gamma": nil, "infinity": nil, "cap-one": {"CAP_ONE"}, "cap-two": {"CAP_TWO"}, "cap-either": {"CAP_ONE", "CAP_TWO"},
		"cap-pair": nil, "cap-named": nil, "cap-outside": nil}
	const cap05 = "clusters/_template/bootstrap-kit/05-cap.yaml"
	for name, c := range map[string]struct {
		edit func(t *testing.T, tree, charts string)
		want map[string][]string
	}{
		"decided": {func(*testing.T, string, string) {}, labelled},
		// Every case below cannot be decided: each image stays in the base.
		"a catalog shows the chart": {func(t *testing.T, tree, _ string) {
			replaceOnce(t, filepath.Join(tree, "platform/cap/blueprint.yaml"), "unlisted", "listed")
		}, base},
		"the slot does not wait for the gate": {func(t *testing.T, tree, _ string) {
			replaceOnce(t, filepath.Join(tree, cap05), "- name: capability-images", "- name: bp-alpha")
		}, base},
		"an image starts with every switch off": {func(t *testing.T, _, charts string) {
			replaceOnce(t, filepath.Join(charts, "bp-cap-0.1.0/templates/cap.yaml"), "{{- if or .Values.one .Values.two }}", "{{- if true }}")
		}, base},
		"one switch alone does not render": {func(t *testing.T, _, charts string) {
			putFile(t, filepath.Join(charts, "bp-cap-0.1.0/templates/check.yaml"), "{{- if and .Values.two (not .Values.one) }}{{ fail \"two needs one\" }}{{ end }}\n")
		}, base},
	} {
		t.Run(name, func(t *testing.T) {
			tree, charts := capabilityTree(t)
			c.edit(t, tree, charts)
			if got := label(t, tree, charts); !reflect.DeepEqual(got, c.want) {
				t.Fatalf("the release labels %v, want %v", got, c.want)
			}
		})
	}
}

// TestBuildRefusesAGateThatMissesASwitch: a gate whose list does not follow the
// variable would fetch nothing for a capability that is on.
func TestBuildRefusesAGateThatMissesASwitch(t *testing.T) {
	tree, charts := capabilityTree(t)
	replaceOnce(t, filepath.Join(tree, "clusters/_template/bootstrap-kit/04-gate.yaml"), "CAP_TWO=${CAP_TWO:=false}", "CAP_TWO=${CAP_TOO:=false}")
	_, err := runBuild(t, tree, repoOf(t, tree), filepath.Join(t.TempDir(), "out"), testDeps(capabilityRegistry(), charts))
	if err == nil || !strings.Contains(err.Error(), "capabilities does not follow the variable CAP_TWO") {
		t.Fatal(err)
	}
}

// TestTheKitsCapabilitiesHoldWhatTheyStart judges the kit of this tree: over
// every value set of the build and with every switch of the kit turned both
// ways, each image that a slot behind the gate starts is one the rule copies for
// that Sovereign; and with the capabilities off the rule leaves images out. The
// login that copies such an image later may push where the image lies.
//
// It reads the kit some hundred times and builds chart dependencies, which takes
// 45 seconds, and 400 with -race: it runs with KIT_CHART_DEPS=required, as its two
// neighbours do, in the guard release-image-list on every pull request.
func TestTheKitsCapabilitiesHoldWhatTheyStart(t *testing.T) {
	if os.Getenv("KIT_CHART_DEPS") != "required" {
		t.Skip("KIT_CHART_DEPS=required is not set: the test builds the dependencies of kit charts (tree-guards.yaml runs it)")
	}
	ctx := context.Background()
	base, err := readValueSets(realTree, defaultValueSets)
	if err != nil {
		t.Fatal(err)
	}
	built, err := readKit(realTree, base)
	if err != nil {
		t.Fatal(err)
	}
	if err := built.readCapabilities(realTree, base); err != nil {
		t.Fatal(err)
	}
	switches, err := kitSwitches(realTree, base)
	if err != nil {
		t.Fatal(err)
	}
	sets := slices.Clone(base)
	for _, b := range base {
		for _, name := range switches {
			for _, value := range []string{"true", "false"} {
				if b[name] == value {
					continue // the set as it stands, read already
				}
				set := map[string]string{}
				for k, v := range b {
					set[k] = v
				}
				set[name] = value
				sets = append(sets, set)
			}
		}
	}
	k, err := readKit(realTree, sets)
	if err != nil {
		t.Fatal(err)
	}
	bps, err := blueprintCharts(realTree, "ghcr.io", "openova-io")
	if err != nil {
		t.Fatal(err)
	}
	onlyKit, err := unlistedCharts(realTree, bps)
	if err != nil {
		t.Fatal(err)
	}
	unlisted := map[string]bool{}
	for v := range onlyKit {
		r, err := parseRef(v)
		if err != nil {
			t.Fatal(err)
		}
		unlisted[r.Repo] = true
	}
	gate := k.slotOf(gateRelease)
	if gate == nil {
		t.Fatalf("the kit has no %s", gateRelease)
	}
	folders, labels := chartFolders(t), map[string]bool{}
	d := deps{render: helmTemplate("helm"), kube: realKube(t)}
	m, err := newMapper(base[0]["REGISTRY_PROXY_PROJECTS_JSON"])
	if err != nil {
		t.Fatal(err)
	}
	writable := laterProject(t, d, chartWithDependencies(t, folders["bp-harbor"]))
	for _, s := range built.slots {
		if s.states == nil {
			continue
		}
		dir := chartWithDependencies(t, folders[path.Base(s.chart.Repo)])
		on := (&chartJob{r: s.chart, where: s.where, slots: []*slot{s}, unlisted: unlisted[s.chart.Repo],
			later: m.below(base[0]["REGISTRY_PATH_RELEASE"])}).capabilityImages(ctx, d, dir, t.TempDir())
		if len(on) == 0 {
			t.Errorf("%s waits for %s and no image of it belongs to a capability", s.where, gateRelease)
		}
		for im, names := range on {
			t.Logf("%s: %s belongs to %s", s.where, im, strings.Join(names, ", "))
			if _, p, err := place(im, m.path); err != nil || !strings.HasPrefix(p, writable+"/") {
				t.Errorf("%s: %s lies at %s, and the login of release-sync may push only into the project %s: %v", s.where, im, p, writable, err)
			}
			for _, n := range names {
				labels[n] = true
			}
		}
		judged := map[string]bool{}
		turned := k.slotOf(s.release)
		for i, own := range turned.values {
			list, _ := gate.values[i][gateList].(string)
			state, err := release.ParseCapabilities(list)
			if err != nil {
				t.Fatal(err)
			}
			values, err := turned.withTargets(i, own)
			if err != nil {
				t.Fatal(err)
			}
			b, err := yaml.Marshal(values)
			if err != nil {
				t.Fatal(err)
			}
			if judged[list+string(b)] {
				continue
			}
			judged[list+string(b)] = true
			file := filepath.Join(t.TempDir(), "values.yaml")
			putFile(t, file, string(b))
			text, err := d.render(ctx, d.kube, dir, s.releaseName, s.namespace, file)
			if err != nil {
				t.Fatalf("%s: %v", s.where, err)
			}
			starts, err := imagesIn(text)
			if err != nil {
				t.Fatal(err)
			}
			for _, im := range starts {
				if !(release.Artifact{Capabilities: on[im]}).Needed(state) {
					t.Errorf("%s starts %s with %s, which the rule leaves out there (it belongs to %v)", s.where, im, list, on[im])
				}
			}
		}
	}
	list, _ := gate.values[0][gateList].(string)
	state, err := release.ParseCapabilities(list)
	if err != nil {
		t.Fatal(err)
	}
	for n := range state {
		if !labels[n] {
			t.Errorf("%s names %s, which starts no image of a slot that waits for it", gate.where, n)
		}
	}
}

// laterProject is the one project into which the login that copies an image
// after the cutover may push, as the chart of the registry renders it.
func laterProject(t *testing.T, d deps, harbor string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "values.yaml")
	putFile(t, file, "pullRobot: {enabled: true, host: registry.example.test}\nreleaseSyncLogin: {enabled: true}\n")
	text, err := d.render(context.Background(), d.kube, harbor, "harbor", "harbor", file)
	if err != nil {
		t.Fatal(err)
	}
	found := regexp.MustCompile(`name: ROBOT_PERMISSIONS\n\s+value: (.+)`).FindAllStringSubmatch(string(text), -1)
	var rights []struct {
		Namespace string
		Access    []struct{ Action string }
	}
	for _, f := range found {
		var value string
		if err := yaml.Unmarshal([]byte(f[1]), &value); err != nil {
			t.Fatal(err)
		}
		if err := yaml.Unmarshal([]byte(value), &rights); err != nil {
			t.Fatal(err)
		}
		if len(rights) == 1 && slices.ContainsFunc(rights[0].Access, func(a struct{ Action string }) bool { return a.Action == "push" }) {
			return rights[0].Namespace
		}
	}
	t.Fatalf("the chart of the registry gives the login of release-sync no push into one project: %v", found)
	return ""
}
