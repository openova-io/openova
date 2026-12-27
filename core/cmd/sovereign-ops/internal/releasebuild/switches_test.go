package releasebuild

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"sigs.k8s.io/yaml"
)

// flip is one value of one switch over one value set of the build.
type flip struct {
	name, value string
	base        int
}

func (f flip) String() string { return f.name + "=" + f.value }

// variables calls see for every ${NAME...} of text, the ones inside a default
// included, with the text of its default ("" when it has none).
func variables(text string, see func(name, def string)) error {
	for i := 0; i < len(text); {
		switch {
		case strings.HasPrefix(text[i:], "$$"):
			i += 2
		case strings.HasPrefix(text[i:], "${"):
			end, err := closing(text, i+2)
			if err != nil {
				return err
			}
			expr := text[i+2 : end]
			name := varName.FindString(expr)
			def := strings.TrimLeft(expr[len(name):], ":-=")
			see(name, def)
			if err := variables(def, see); err != nil {
				return err
			}
			i = end + 1
		default:
			i++
		}
	}
	return nil
}

// kitSwitches are the switches of the kit under tree: every variable that a
// document of it substitutes and whose default there, or whose value in a set
// of sets, is true or false.
func kitSwitches(tree string, sets []map[string]string) ([]string, error) {
	names, err := files(tree, kitDir, func(n string) bool { return strings.HasSuffix(n, ".yaml") || strings.HasSuffix(n, ".yml") })
	if err != nil {
		return nil, err
	}
	isSwitch := map[string]bool{}
	for _, name := range names {
		b, err := os.ReadFile(filepath.Join(tree, name)) // #nosec G304 -- a file of the checkout under test
		if err != nil {
			return nil, err
		}
		for _, doc := range splitDocs([]byte(stripCommentLines(string(b)))) {
			if substitutionDisabled(doc) {
				continue
			}
			err := variables(string(doc), func(v, def string) {
				values := []string{def}
				for _, s := range sets {
					values = append(values, s[v])
				}
				for _, value := range values {
					if value == "true" || value == "false" {
						isSwitch[v] = true
					}
				}
			})
			if err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
		}
	}
	var out []string
	for v := range isSwitch {
		out = append(out, v)
	}
	sort.Strings(out)
	return out, nil
}

// chartFolders are the charts of this checkout by name.
func chartFolders(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, pattern := range []string{"platform/*/chart/Chart.yaml", "products/*/chart/Chart.yaml"} {
		list, err := filepath.Glob(filepath.Join(realTree, filepath.FromSlash(pattern)))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range list {
			b, err := os.ReadFile(f) // #nosec G304 -- a chart of the checkout under test
			if err != nil {
				t.Fatal(err)
			}
			var c struct{ Name string }
			if err := yaml.Unmarshal(b, &c); err != nil {
				t.Fatalf("%s: %v", f, err)
			}
			out[c.Name] = filepath.Dir(f)
		}
	}
	return out
}

// depBuild lets one dependency build run at a time.
var depBuild sync.Mutex

// chartWithDependencies copies the chart in folder to a new folder and fills
// its charts/: a dependency of this checkout from its own folder, and a remote
// one as the checkout holds it, after `scripts/helm-dep.sh build` when it lacks it.
func chartWithDependencies(t *testing.T, folder string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(folder, "Chart.yaml")) // #nosec G304 -- a chart of this tree
	if err != nil {
		t.Fatal(err)
	}
	var c struct {
		Dependencies []struct{ Name, Repository string }
	}
	if err := yaml.Unmarshal(b, &c); err != nil {
		t.Fatal(err)
	}
	has := func(chart, name string) bool {
		into := filepath.Join(chart, "charts", name)
		packed, err := filepath.Glob(into + "-[0-9v]*.tgz")
		if err != nil {
			t.Fatal(err)
		}
		_, err = os.Stat(into)
		return err == nil || len(packed) > 0
	}
	for _, d := range c.Dependencies {
		if strings.HasPrefix(d.Repository, "file://") || has(folder, d.Name) {
			continue
		}
		// One build at a time: helm keeps one list of repositories.
		depBuild.Lock()
		out, err := exec.Command("bash", filepath.Join(realTree, "scripts", "helm-dep.sh"), "build", folder).CombinedOutput() // #nosec G204 -- the script and a chart of this tree
		depBuild.Unlock()
		if err != nil {
			t.Fatalf("the dependencies of %s: %v\n%s", folder, err, out)
		}
		break
	}
	dir := filepath.Join(t.TempDir(), "chart")
	if err := copyTree(folder, dir, ""); err != nil {
		t.Fatal(err)
	}
	for _, d := range c.Dependencies {
		if has(dir, d.Name) {
			continue
		}
		local, ok := strings.CutPrefix(d.Repository, "file://")
		if !ok {
			t.Fatalf("scripts/helm-dep.sh build left %s without its dependency %s", folder, d.Name)
		}
		into := filepath.Join(dir, "charts", d.Name)
		if err := copyTree(filepath.Join(folder, filepath.FromSlash(local)), into, "tests"); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// renderings are the distinct values documents of s that the value sets from
// up to (not with) to give, its layers, patches and targets included, that seen
// does not hold yet.
func renderings(s *slot, from, to int, seen map[string]bool) ([]map[string]interface{}, error) {
	var out []map[string]interface{}
	add := func(set int, values map[string]interface{}) error {
		if set < from || set >= to {
			return nil
		}
		values, err := s.withTargets(set, values)
		if err != nil {
			return err
		}
		b, err := yaml.Marshal(values)
		if err != nil || seen[string(b)] {
			return err
		}
		seen[string(b)] = true
		out = append(out, values)
		return nil
	}
	for si, values := range s.values {
		if err := add(si, values); err != nil {
			return nil, err
		}
	}
	for _, l := range s.layered {
		if err := add(l.set, l.values); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// knownMissing are the images a switch adds and no release lists, by the switch,
// each with its reason. An entry covers its switch and its images only, and it
// is refused once the switch no longer adds the image unlisted.
var knownMissing = map[string][]string{
	// No program sets it: only a sovereign-admin who runs a model on a machine
	// with a graphics processor does. Its engine is more than five gigabytes
	// compressed, and an image of the list is copied into the registry of every
	// installation: whether each one carries it is a decision of its own.
	"SOVEREIGN_VLLM_ENABLED=true": {"/vllm/vllm-openai:"},
	// A real gap of an installation without the shared database: the first boot
	// sets it there. The key cannot join a set yet: the second patch of slot 09
	// selects Keycloak only on the shared database, and the guard kit-policies,
	// which renders the kit with the same sets, refuses a patch that selects
	// nothing. Once the slot or the guard allows it, the key joins
	// model-plane.env and this entry goes.
	"SOVEREIGN_KEYCLOAK_PG_OWN_CLUSTER=true": {"/bitnamilegacy/postgresql:"},
}

// added is an image that a rendering with a turned switch gives.
type added struct {
	by    string
	image found
}

// TestNoSwitchOfTheKitAddsAnImageTheReleaseLacks: the release's list is derived
// by rendering the kit with defaultValueSets, so an image that a chart renders
// only when a switch of the kit is turned gets into the list only when one of
// the sets turns it. The test finds the switches in the kit itself
// (kitSwitches), turns each one both ways over each set of the build, renders
// every slot whose values that changes with the chart of this tree, and refuses
// an image that no rendering of the build gives (knownMissing excepted).
//
// A chart may refuse a switch over a set that lacks what the switch needs (a
// pair of databases needs two regions). That is accepted only when the same
// value of the switch renders over another set; refused everywhere, the switch
// is not judged and the test is red: one of the sets has to hold it with what
// it needs.
//
// It needs the dependencies of every kit chart and builds those the checkout
// lacks, which reads the charts' upstream repositories, so it runs only with
// KIT_CHART_DEPS=required: tree-guards.yaml sets it on every pull request, after
// the render of the kit has built most of them. It turns one switch at a time, and
// it judges true and false only: a variable that holds a name, an address or a
// list has no other value to be read here.
func TestNoSwitchOfTheKitAddsAnImageTheReleaseLacks(t *testing.T) {
	if os.Getenv("KIT_CHART_DEPS") != "required" {
		t.Skip("KIT_CHART_DEPS=required is not set: the test builds the dependencies of every kit chart (tree-guards.yaml runs it)")
	}
	base, err := readValueSets(realTree, defaultValueSets)
	if err != nil {
		t.Fatal(err)
	}
	switches, err := kitSwitches(realTree, base)
	if err != nil {
		t.Fatal(err)
	}
	if len(switches) == 0 {
		t.Fatal("the kit has no switch: nothing was judged")
	}
	sets, flips, carried := append([]map[string]string{}, base...), []flip{}, map[string]bool{}
	for _, name := range switches {
		for bi, b := range base {
			for _, value := range []string{"true", "false"} {
				f := flip{name, value, bi}
				if b[name] == value {
					carried[f.String()] = true
					continue
				}
				set := map[string]string{name: value}
				for k, v := range b {
					if k != name {
						set[k] = v
					}
				}
				sets, flips = append(sets, set), append(flips, f)
			}
		}
	}
	built, err := readKit(realTree, base)
	if err != nil {
		t.Fatal(err)
	}
	k, err := readKit(realTree, sets)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d switches: %s", len(switches), strings.Join(switches, " "))

	var mu sync.Mutex
	listed, candidates := map[string]bool{}, []added{}
	for _, im := range built.images {
		listed[im.value] = true
	}
	for _, im := range k.images {
		candidates = append(candidates, added{"a switch of a plain manifest", im})
	}
	folders := chartFolders(t)
	t.Run("slots", func(t *testing.T) {
		for _, s := range k.slots {
			t.Run(s.where, func(t *testing.T) {
				t.Parallel()
				list, more := judgeSlot(t, s, folders, len(base), flips, carried)
				mu.Lock()
				defer mu.Unlock()
				for _, im := range list {
					listed[im.value] = true
				}
				candidates = append(candidates, more...)
			})
		}
	})
	hit := map[string]bool{}
	for _, c := range candidates {
		if listed[c.image.value] {
			continue
		}
		known := false
		for _, part := range knownMissing[c.by] {
			if strings.Contains(c.image.value, part) {
				known, hit[c.by+" "+part] = true, true
			}
		}
		if !known {
			listed[c.image.value] = true // one report for each image
			t.Errorf("%s adds the image %s (%s), which no value set of the build (%s) gives the release: a Sovereign created with it pulls an image its release lacks. Set the switch in one of the sets", c.by, c.image.value, c.image.where, strings.Join(defaultValueSets, ", "))
		}
	}
	for by, parts := range knownMissing {
		for _, part := range parts {
			if !hit[by+" "+part] {
				t.Errorf("knownMissing names %s with %s, which the switch no longer adds unlisted: remove the entry", by, part)
			}
		}
	}
}

// judgeSlot renders s with the values of the first sets value sets, which are
// the build's, and with those each flip gives, and returns the images of both.
func judgeSlot(t *testing.T, s *slot, folders map[string]string, sets int, flips []flip, carried map[string]bool) ([]found, []added) {
	t.Helper()
	folder, ok := folders[s.chart.Repo[strings.LastIndex(s.chart.Repo, "/")+1:]]
	if !ok {
		t.Fatalf("no chart folder of this tree holds %s", s.chart)
	}
	chart := chartWithDependencies(t, folder)
	d := deps{fetch: func(context.Context, ref, string) (string, error) { return chart, nil }, render: helmTemplate("helm")}
	seen := map[string]bool{}
	images := func(from, to int) ([]found, bool, error) {
		values, err := renderings(s, from, to, seen)
		if err != nil {
			t.Fatal(err)
		}
		if len(values) == 0 {
			return nil, false, nil
		}
		one := &slot{where: s.where, releaseName: s.releaseName, namespace: s.namespace, values: values}
		list, err := chartImages(context.Background(), d, &chartJob{r: s.chart, where: s.where, slots: []*slot{one}}, t.TempDir())
		return list, true, err
	}
	list, _, err := images(0, sets)
	if err != nil {
		t.Fatal(err)
	}
	var more []added
	judged, refused := map[string]bool{}, map[string]error{}
	for i, f := range flips {
		turned, any, err := images(sets+i, sets+i+1)
		switch {
		case err != nil:
			refused[f.String()] = err
		case any:
			judged[f.String()] = true
			for _, im := range turned {
				more = append(more, added{f.String(), im})
			}
		}
	}
	for f, err := range refused {
		if !judged[f] && !carried[f] {
			t.Errorf("%s cannot be judged, the chart refuses it over every value set of the build: %v", f, err)
		}
	}
	return list, more
}
