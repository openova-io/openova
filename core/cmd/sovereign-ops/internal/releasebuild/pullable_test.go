package releasebuild

import (
	"bufio"
	"context"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"

	"sigs.k8s.io/yaml"
)

// anyRef is a whole reference with its registry and a tag or a digest, wherever
// it stands in a text: an image field, an argument, a script, a document inside
// a ConfigMap. The builder reads fields by their names; this reads none, so it
// finds what a field name the builder does not know hides from it.
var anyRef = regexp.MustCompile(`(?:[a-z0-9][a-z0-9-]*\.)+[a-z]{2,}(?::[0-9]+)?/[a-z0-9][a-z0-9._/-]*(?::[A-Za-z0-9_][A-Za-z0-9._-]*(?:@sha256:[0-9a-f]{64})?|@sha256:[0-9a-f]{64})`)

// codeRef is an image in a manifest that Go code writes, whose registry is a
// variable: the path begins at the proxy project.
var codeRef = regexp.MustCompile(`\}?/(proxy-[a-z0-9]+/[a-z0-9._/-]+:[A-Za-z0-9_][A-Za-z0-9._-]*)`)

// noImage are references of the renders that no node pulls as an image, by
// their path in the release or a part of it, each with its reason. An entry
// that nothing names any more is refused.
var noImage = map[string]string{
	"exclude:true":                      "the label bindings.knative.dev/exclude",
	"include:true":                      "the label bindings.knative.dev/include",
	"aquasec/trivy-checks:1":            "rules the scanner itself downloads; without them it uses those of its own program",
	"falcosecurity/plugins/plugin/":     "a plugin that falcoctl downloads itself, no image of a container",
	"proxy-ghcr/kyverno/kyverno:latest": "an example in the description of a policy",
	"trivy-db:2":                        "an example in an error message of the machine controller",
	"library/wordpress@sha256:cbdb1936": "the value oidc.cliImage, which no template of its chart uses",
}

// TestTheReleaseListsEveryImageAnInstallationCanPull: an installation that uses
// its own registry holds the images of its release and no other, so an image
// that something starts there and the list lacks is a workload that never
// starts. For every chart the build takes (each slot of the kit, each Blueprint
// of the catalog) the test collects what the chart can make a node pull, by
// another way than the builder does:
//   - each reference in the text of its renderings (anyRef), with the values of
//     its slots, with its defaults, and with each choice the configSchema of its
//     Blueprint gives a person (a switch both ways, each value of a list);
//   - each image its values file names, started by a rendering or not;
//   - each image that a manifest written by Go code names;
//   - each image that k3s itself starts, at the version each provider pack
//     installs.
//
// It refuses one that the builder does not list, save those of leftOut and
// noImage. An image that only the program inside another image knows (an
// operator's own manifests) cannot be read from this tree: its chart declares it
// in the annotation artifacthub.io/images (TestTheKnativeImagesAreDeclared).
//
// A switch that is neither in a configSchema nor in the kit is turned by a change
// of this repository alone, which this test judges then. A choice its chart
// refuses without other values is logged, not judged.
//
// Like TestNoSwitchOfTheKitAddsAnImageTheReleaseLacks, which turns the switches
// of the kit, it needs the dependencies of every chart and runs only with
// KIT_CHART_DEPS=required.
func TestTheReleaseListsEveryImageAnInstallationCanPull(t *testing.T) {
	if os.Getenv("KIT_CHART_DEPS") != "required" {
		t.Skip("KIT_CHART_DEPS=required is not set: the test builds the dependencies of every chart (tree-guards.yaml runs it)")
	}
	sets, err := readValueSets(realTree, defaultValueSets)
	if err != nil {
		t.Fatal(err)
	}
	m, err := newMapper(sets[0]["REGISTRY_PROXY_PROJECTS_JSON"])
	if err != nil {
		t.Fatal(err)
	}
	k, err := readKit(realTree, sets)
	if err != nil {
		t.Fatal(err)
	}
	p := &pullable{m: m, listed: map[string]bool{}, images: map[string]bool{}, named: map[string]string{}}
	for _, f := range k.images {
		p.list(t, f.value)
	}
	folders := chartFolders(t)
	jobs, choices := releaseJobs(t, k)
	t.Run("charts", func(t *testing.T) {
		for name, j := range jobs {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				if folders[name] == "" {
					t.Fatalf("no chart folder of this tree holds %s", name)
				}
				p.judge(t, name, j, choices[name], chartWithDependencies(t, folders[name]))
			})
		}
	})
	p.code(t)
	p.k3s(t)

	hit := map[string]bool{}
	var missing []string
	for im, where := range p.named {
		if p.holds(im) {
			continue
		}
		known := false
		for part := range noImage {
			if strings.Contains(im, part) {
				known, hit[part] = true, true
			}
		}
		r, err := parseRef(im)
		if err == nil && isLeftOut(r) {
			known = true
			for part := range leftOut {
				if strings.HasSuffix(r.Repo, part) {
					hit[part] = true
				}
			}
		}
		if !known {
			missing = append(missing, im+" ("+where+")")
		}
	}
	sort.Strings(missing)
	for _, im := range missing {
		t.Errorf("an installation can pull %s, which the release does not list: name it in a field the builder reads, or in the annotation artifacthub.io/images of the chart that starts it", im)
	}
	for _, table := range []map[string]string{noImage, leftOut} {
		for part, why := range table {
			if !hit[part] {
				t.Errorf("no chart names %s any more (%s): remove the entry", part, why)
			}
		}
	}
	p.onDemand(t)
	if p.judged == 0 {
		t.Error("no choice of a configSchema was judged")
	}
	sort.Strings(p.refused)
	t.Logf("%d charts, %d choices judged, %d refused by their chart: %s", len(jobs), p.judged, len(p.refused), strings.Join(p.refused, ", "))
	t.Logf("%d images listed", p.count())
}

// choice is one value a configSchema gives a person for the place at.
type choice struct {
	at    []string
	value interface{}
}

func (c choice) String() string { return fmt.Sprintf("%s=%v", strings.Join(c.at, "."), c.value) }

// choicesOf are the choices of a schema: each boolean both ways and each value
// of an enum.
func choicesOf(schema map[string]interface{}, at []string) []choice {
	var out []choice
	values, _ := schema["enum"].([]interface{})
	if schema["type"] == "boolean" {
		values = []interface{}{true, false}
	}
	for _, v := range values {
		out = append(out, choice{at, v})
	}
	properties, _ := schema["properties"].(map[string]interface{})
	for k, e := range properties {
		if inner, ok := e.(map[string]interface{}); ok {
			out = append(out, choicesOf(inner, append(append([]string{}, at...), k))...)
		}
	}
	return out
}

// releaseJobs are the charts of the release by name, as build() takes them, and
// the choices their Blueprints give.
func releaseJobs(t *testing.T, k *kitSources) (map[string]*chartJob, map[string][]choice) {
	t.Helper()
	bps, err := blueprintCharts(realTree, "ghcr.io", "openova-io")
	if err == nil {
		bps, err = withoutUnbuilt(realTree, bps, k.slots)
	}
	if err != nil {
		t.Fatal(err)
	}
	jobs, choices := map[string]*chartJob{}, map[string][]choice{}
	for _, s := range k.slots {
		n := path.Base(s.chart.Repo)
		if jobs[n] == nil {
			jobs[n] = &chartJob{r: s.chart, where: s.where}
		}
		jobs[n].slots = append(jobs[n].slots, s)
	}
	for _, f := range bps {
		r, err := parseRef(f.value)
		if err != nil {
			t.Fatal(err)
		}
		n := path.Base(r.Repo)
		if jobs[n] == nil {
			jobs[n] = &chartJob{r: r, where: f.where}
		}
		var bp struct {
			Spec struct{ ConfigSchema map[string]interface{} }
		}
		if err := yaml.Unmarshal(readFile(filepath.Join(realTree, filepath.FromSlash(f.where))), &bp); err != nil {
			t.Fatalf("%s: %v", f.where, err)
		}
		choices[n] = append(choices[n], choicesOf(bp.Spec.ConfigSchema, nil)...)
	}
	if len(jobs) == 0 {
		t.Fatal("the release has no chart: nothing was judged")
	}
	return jobs, choices
}

// pullable holds the images the builder lists and those the tree names.
type pullable struct {
	m       mapper
	mu      sync.Mutex
	listed  map[string]bool   // "<path in the release>:<tag>" and "<path>@<digest>"
	named   map[string]string // the same for an image that is named -> where
	images  map[string]bool   // the first key of each listed image
	judged  int               // choices
	refused []string
}

// keys are the forms under which a node asks for r.
func (p *pullable) keys(t *testing.T, s string) []string {
	r, err := parseRef(s)
	if err != nil {
		return nil // not a reference: the builder refuses it by name
	}
	at, err := p.m.path(r)
	if err != nil {
		t.Errorf("%s: %v", s, err)
		return nil
	}
	var out []string
	if r.Digest != "" {
		out = append(out, at+"@"+r.Digest)
	}
	if r.Tag != "" {
		out = append(out, at+":"+r.Tag)
	}
	return out
}

func (p *pullable) list(t *testing.T, s string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, k := range p.keys(t, s) {
		p.listed[k] = true
		if i == 0 {
			p.images[k] = true
		}
	}
}

// name records the image s, by its digest when it has one.
func (p *pullable) name(t *testing.T, s, where string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if k := p.keys(t, s); len(k) > 0 && (p.named[k[0]] == "" || where < p.named[k[0]]) {
		p.named[k[0]] = where
	}
}

// holds says whether the list has the image im. A name without a registry
// (its first part has no dot) is joined with one by a template of its chart, so
// a listed image whose path ends with it is that image.
func (p *pullable) holds(im string) bool {
	if p.listed[im] {
		return true
	}
	short, ok := strings.CutPrefix(im, p.m["docker.io"]+"/")
	if !ok {
		return false
	}
	short = strings.TrimPrefix(short, "library/")
	for l := range p.listed {
		if l == short || strings.HasSuffix(l, "/"+short) {
			return true
		}
	}
	return false
}

// onDemand refuses a line of the table of the images fetched at their origin
// that no listed image needs any more.
func (p *pullable) onDemand(t *testing.T) {
	t.Helper()
	table := string(readFile(filepath.Join(realTree, "core/controllers/pkg/release/ondemand.tsv")))
	for _, line := range strings.Split(strings.TrimSpace(table), "\n") {
		repository, _, _ := strings.Cut(line, "\t")
		r, err := parseRef(repository)
		if err != nil {
			t.Fatal(err)
		}
		at, err := p.m.path(r)
		used := err == nil && isLeftOut(r)
		for im := range p.listed {
			used = used || strings.HasPrefix(im, at+":") || strings.HasPrefix(im, at+"@")
		}
		if !used {
			t.Errorf("ondemand.tsv: no chart names %s any more: remove the line", repository)
		}
	}
}

// count is the number of listed images: a reference with a tag and a digest
// is one.
func (p *pullable) count() int { return len(p.images) }

// judge lists what the builder finds in the chart and names what the chart can
// start.
func (p *pullable) judge(t *testing.T, name string, j *chartJob, choices []choice, chart string) {
	helm := helmTemplate("helm")
	d := deps{fetch: func(context.Context, ref, string) (string, error) { return chart, nil }, kube: realKube(t)}
	d.render = func(ctx context.Context, kube, dir, release, namespace, values string) ([]byte, error) {
		text, err := helm(ctx, kube, dir, release, namespace, values)
		p.text(t, string(text), name+" with the values of the release")
		return text, err
	}
	list, err := chartImages(context.Background(), d, j, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range list {
		p.list(t, f.value)
	}
	file := filepath.Join(chart, "values.yaml")
	own, err := readValues(file)
	if err != nil {
		t.Fatal(err)
	}
	for _, im := range valuesImages(own) {
		p.name(t, im, name+" values.yaml")
	}
	bases := []map[string]interface{}{nil}
	for _, s := range j.slots {
		v, err := s.withTargets(0, s.values[0])
		if err != nil {
			t.Fatal(err)
		}
		bases = append(bases, v)
	}
	f := filepath.Join(t.TempDir(), "values.yaml")
	render := func(values map[string]interface{}, where string) bool {
		b, err := yaml.Marshal(values)
		if err == nil {
			err = os.WriteFile(f, b, 0o600)
		}
		if err != nil {
			t.Fatal(err)
		}
		text, err := helm(context.Background(), realKube(t), chart, name, "default", f)
		if err == nil {
			p.text(t, string(text), where)
		}
		return err == nil
	}
	render(nil, name+" with its defaults")
	for _, c := range choices {
		judged := false
		for _, base := range bases {
			judged = render(with(base, c.at, c.value), name+" with "+c.String()) || judged
		}
		p.mu.Lock()
		if judged {
			p.judged++
		} else {
			p.refused = append(p.refused, name+" "+c.String())
		}
		p.mu.Unlock()
	}
}

// text names each reference of a rendering, and each image the builder's own
// reader finds in it.
func (p *pullable) text(t *testing.T, text, where string) {
	for _, im := range anyRef.FindAllString(stripCommentLines(text), -1) {
		p.name(t, im, where)
	}
	if ims, err := imagesIn([]byte(text)); err == nil {
		for _, im := range ims {
			p.name(t, im, where)
		}
	}
}

// with is a copy of base with value at the place at.
func with(base map[string]interface{}, at []string, value interface{}) map[string]interface{} {
	out := map[string]interface{}{}
	for k, e := range base {
		out[k] = e
	}
	if len(at) == 1 {
		out[at[0]] = value
		return out
	}
	inner, _ := out[at[0]].(map[string]interface{})
	out[at[0]] = with(inner, at[1:], value)
	return out
}

// code names the images that a manifest in the Go code of the platform holds.
func (p *pullable) code(t *testing.T) {
	files := 0
	for _, root := range []string{"core", "platform", "products"} {
		err := filepath.WalkDir(filepath.Join(realTree, root), func(file string, e fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if e.IsDir() && (e.Name() == "node_modules" || e.Name() == "testdata") {
				return filepath.SkipDir
			}
			if e.IsDir() || !strings.HasSuffix(file, ".go") || strings.HasSuffix(file, "_test.go") {
				return nil
			}
			files++
			f, err := os.Open(file) // #nosec G304 -- a source file of the checkout under test
			if err != nil {
				return err
			}
			defer func() { _ = f.Close() }()
			lines := bufio.NewScanner(f)
			lines.Buffer(nil, 4<<20)
			for lines.Scan() {
				line := strings.TrimSpace(lines.Text())
				if strings.HasPrefix(line, "//") || strings.HasPrefix(line, "#") {
					continue
				}
				where, _ := filepath.Rel(realTree, file)
				for _, im := range codeRef.FindAllStringSubmatch(line, -1) {
					p.named[im[1]] = where // the path behind the registry is the path in the release
				}
				for _, im := range anyRef.FindAllString(line, -1) {
					p.name(t, im, where)
				}
			}
			return lines.Err()
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if files == 0 {
		t.Error("no Go file was read")
	}
}

// TestTheKnativeImagesAreDeclared: the Knative operator starts the serving
// parts from manifests inside its own image, by the version the KnativeServing
// of the chart asks for. The chart declares those images in its annotation, each
// with that version as its tag, so a new version without its images is red.
func TestTheKnativeImagesAreDeclared(t *testing.T) {
	chart := filepath.Join(realTree, "platform", "knative", "chart")
	images, err := annotatedImages(readFile(filepath.Join(chart, "Chart.yaml")))
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		KnativeOverlay struct {
			KnativeServing struct{ Version string }
		}
	}
	if err := yaml.Unmarshal(readFile(filepath.Join(chart, "values.yaml")), &values); err != nil {
		t.Fatal(err)
	}
	version := "v" + values.KnativeOverlay.KnativeServing.Version
	parts := map[string]bool{}
	for _, im := range images {
		r, err := parseRef(im)
		if err != nil {
			t.Fatal(err)
		}
		parts[path.Base(r.Repo)] = true
		if r.Digest == "" || (r.Tag != version && path.Base(r.Repo) != "migrate") {
			t.Errorf("%s is not the image of Knative serving %s by its digest", im, version)
		}
	}
	for _, part := range []string{"activator", "autoscaler", "autoscaler-hpa", "controller", "queue", "webhook", "cleanup", "migrate"} {
		if !parts[part] {
			t.Errorf("the chart does not declare the image %s of Knative serving", part)
		}
	}
}
