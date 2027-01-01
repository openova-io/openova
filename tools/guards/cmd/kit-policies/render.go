package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/openova-io/openova/tools/guards/internal/fluxvalues"
	"github.com/openova-io/openova/tools/guards/internal/kubeversion"
)

// kitDir is the folder of the kit under the root of a tree.
const kitDir = "clusters/_template/bootstrap-kit"

// afterWindow is laid over the value set, so the render is a Sovereign's after
// the hand-over: the hand-over sets SOVEREIGN_CONSUME to local, which closes the
// bootstrap window of the policy chart (kit slot 27a); and the test fixtures of
// the console's QA matrix (slot 13, qaFixtures) are off, their default
// (qa_fixtures_enabled of infra/providers/_contract/contract.json): they are
// not the kit's workloads, and tests/fixtures/variables/today.env switches them on.
const afterWindow = "SOVEREIGN_CONSUME=local\nQA_FIXTURES_ENABLED=false\n"

// env holds the tree under judgement, the tree the guard runs from (its own
// image-path and scripts/lib/helm-dep-repos.sh), a scratch folder and the tools.
type env struct {
	root, self, work string
	vars             []string
	kyverno          string
	imagePath        string
	helmRepos        string
	configMaps       []obj    // those of the kit, substituted
	duplicates       []string // mappings of a render that hold a key twice
	types            []string // values a chart does not take in the type Flux delivers (valuetypes.go)
	switchedOff      []string // patches this value set switches off (targetsSelect)
}

// release is one HelmRelease of the kit and the objects its render holds.
type release struct {
	file, name, namespace, chart, target string
	helm                                 string // the name Helm keeps the release under
	objects                              []obj
}

// setup checks the tools and builds image-path, the substitution of the kit.
func (e *env) setup() error {
	for _, t := range []string{"bash", "go", "helm", "yq", "kubectl", e.kyverno} {
		if _, err := exec.LookPath(t); err != nil {
			return fmt.Errorf("%s is not on PATH: %v", t, err)
		}
	}
	if err := e.checkKyverno(); err != nil {
		return err
	}
	window := filepath.Join(e.work, "after-window.env")
	if err := os.WriteFile(window, []byte(afterWindow), 0o600); err != nil {
		return err
	}
	e.vars = append(e.vars, window)
	e.imagePath = filepath.Join(e.work, "image-path")
	if _, err := e.cmd(nil, filepath.Join(e.self, "tools", "guards"), nil, "go", "build", "-o", e.imagePath, "./cmd/image-path"); err != nil {
		return fmt.Errorf("the substitution of the kit (tools/guards/cmd/image-path) cannot be built: %v", err)
	}
	// A private copy of Helm's repository list, so the repositories a dependency
	// build adds are never written into the host's list.
	e.helmRepos = filepath.Join(e.work, "repositories.yaml")
	repos := []byte("apiVersion: \"\"\nrepositories: []\n")
	if b, err := e.cmd(nil, "", nil, "helm", "env", "HELM_REPOSITORY_CONFIG"); err == nil {
		if host, err := os.ReadFile(strings.TrimSpace(string(b))); err == nil && len(host) > 0 {
			repos = host
		}
	}
	return os.WriteFile(e.helmRepos, repos, 0o600)
}

var cliVersion = regexp.MustCompile(`(?m)^Version:\s*v?(\S+)`)

// checkKyverno: the CLI must be the version of the engine, the appVersion of
// platform/kyverno/chart of the tree under judgement.
func (e *env) checkKyverno() error {
	b, err := os.ReadFile(filepath.Join(e.root, "platform", "kyverno", "chart", "Chart.yaml"))
	if err != nil {
		return fmt.Errorf("the engine chart cannot be read: %v", err)
	}
	m := regexp.MustCompile(`(?m)^appVersion:\s*"?v?([^"\s]+)"?`).FindSubmatch(b)
	if m == nil {
		return fmt.Errorf("platform/kyverno/chart/Chart.yaml names no appVersion")
	}
	got, err := e.cmd(nil, "", nil, e.kyverno, "version")
	if err != nil {
		return err
	}
	v := cliVersion.FindSubmatch(got)
	if v == nil || string(v[1]) != string(m[1]) {
		return fmt.Errorf("the Kyverno CLI %s is not the engine's version v%s (platform/kyverno/chart appVersion): another version judges differently", e.kyverno, m[1])
	}
	return nil
}

// cmd runs a tool in dir with stdin and extra environment, and returns its
// standard output. A failure carries the first line of its error output.
func (e *env) cmd(stdin []byte, dir string, extra []string, name string, args ...string) ([]byte, error) {
	c := exec.Command(name, args...) // #nosec G204 -- the guard's own tools
	c.Dir = dir
	c.Env = append(os.Environ(), extra...)
	if stdin != nil {
		c.Stdin = bytes.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &errb
	if err := c.Run(); err != nil {
		return out.Bytes(), fmt.Errorf("%s %s: %v: %s", filepath.Base(name), strings.Join(args, " "), err, firstLine(errb.String()))
	}
	return out.Bytes(), nil
}

func firstLine(s string) string {
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "WARNING") {
			return l
		}
	}
	return "(no error output)"
}

// objects reads YAML documents through yq into JSON objects; an empty
// document is skipped, any other document that is not an object is an error.
func (e *env) objects(yaml []byte) ([]obj, error) {
	b, err := e.cmd(yaml, "", nil, "yq", "-o=json", "-I=0", ".", "-")
	if err != nil {
		return nil, err
	}
	var out []obj
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 1<<20), 256<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line == "null" {
			continue
		}
		var o obj
		if err := json.Unmarshal([]byte(line), &o); err != nil {
			return nil, fmt.Errorf("a document is not an object: %v", err)
		}
		out = append(out, o)
	}
	return out, sc.Err()
}

// renderKit renders every HelmRelease of the kit. A kit entry that is not a
// file, a release whose chart has no folder and a chart that does not render
// are errors: a render that misses them is not the kit.
func (e *env) renderKit() ([]release, error) {
	dir := filepath.Join(e.root, kitDir)
	b, err := e.cmd(nil, "", nil, "yq", "-o=json", "-I=0", ".resources", filepath.Join(dir, "kustomization.yaml"))
	if err != nil {
		return nil, fmt.Errorf("the kit %s cannot be read: %v", kitDir, err)
	}
	var files []string
	if err := json.Unmarshal(b, &files); err != nil || len(files) == 0 {
		return nil, fmt.Errorf("%s/kustomization.yaml lists no resource", kitDir)
	}
	charts, err := chartDirs(e.root)
	if err != nil {
		return nil, err
	}
	var vargs []string
	for _, v := range e.vars {
		vargs = append(vargs, "-vars", v)
	}
	e.configMaps = nil
	for _, f := range files {
		if err := e.readConfigMaps(filepath.Join(dir, f), vargs); err != nil {
			return nil, fmt.Errorf("%s: %v", f, err)
		}
	}
	var out []release
	for _, f := range files {
		path := filepath.Join(dir, f)
		if st, err := os.Stat(path); err != nil || !st.Mode().IsRegular() {
			return nil, fmt.Errorf("%s: not a file of the kit (a folder or a remote is not read here)", f)
		}
		text, err := e.cmd(nil, "", nil, "yq", `select(.kind == "HelmRelease") | ... comments=""`, path)
		if err != nil {
			return nil, fmt.Errorf("%s: %v", f, err)
		}
		if len(bytes.TrimSpace(text)) == 0 {
			continue
		}
		hrs, written, err := e.substitute(text, vargs)
		if err != nil {
			return nil, fmt.Errorf("%s: %v", f, err)
		}
		for i, hr := range hrs {
			if err := e.judgeTypes(f, written[i], hr, charts); err != nil {
				return nil, err
			}
			if dig(hr, "spec", "suspend") == true {
				continue
			}
			r, err := e.render(f, hr, charts)
			if err != nil {
				return nil, err
			}
			out = append(out, r)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("the kit %s holds no HelmRelease", kitDir)
	}
	return out, nil
}

// readConfigMaps keeps the ConfigMaps of a kit file, substituted: a release may
// read its values from one (fluxvalues). A path that is not a file is refused by
// the caller's loop over the releases.
func (e *env) readConfigMaps(path string, vargs []string) error {
	b, err := os.ReadFile(path) // #nosec G304 -- a file of the kit
	if err != nil || !bytes.Contains(b, []byte("kind: ConfigMap")) {
		return nil
	}
	text, err := e.cmd(nil, "", nil, "yq", `select(.kind == "ConfigMap") | ... comments=""`, path)
	if err != nil || len(bytes.TrimSpace(text)) == 0 {
		return err
	}
	sub, err := e.cmd(text, "", nil, e.imagePath, append([]string{"subst"}, vargs...)...)
	if err != nil {
		return err
	}
	cms, err := e.objects(sub)
	e.configMaps = append(e.configMaps, cms...)
	return err
}

var chartName = regexp.MustCompile(`(?m)^name:\s*(\S+)\s*$`)

// chartDirs maps the name of each chart of platform/ and products/ to its folder.
func chartDirs(root string) (map[string]string, error) {
	out := map[string]string{}
	for _, pattern := range []string{"platform/*/chart/Chart.yaml", "products/*/chart/Chart.yaml", "products/*/*/chart/Chart.yaml"} {
		matches, err := filepath.Glob(filepath.Join(root, pattern))
		if err != nil {
			return nil, err
		}
		for _, m := range matches {
			b, err := os.ReadFile(m) // #nosec G304 -- a chart of the tree
			if err != nil {
				return nil, err
			}
			if n := chartName.FindSubmatch(b); n != nil {
				if _, seen := out[string(n[1])]; !seen {
					out[string(n[1])] = filepath.Dir(m)
				}
			}
		}
	}
	return out, nil
}

// template returns the release of a HelmRelease and the text Helm renders for it.
func (e *env) template(file string, hr obj, charts map[string]string) (release, []byte, error) {
	r := release{file: file, name: str(dig(hr, "metadata", "name")), namespace: str(dig(hr, "metadata", "namespace")),
		chart: str(dig(hr, "spec", "chart", "spec", "chart"))}
	if r.namespace == "" {
		r.namespace = "default"
	}
	r.target = str(dig(hr, "spec", "targetNamespace"))
	if r.target == "" {
		r.target = r.namespace
	}
	name := str(dig(hr, "spec", "releaseName"))
	if name == "" {
		name = r.name
		if t := str(dig(hr, "spec", "targetNamespace")); t != "" {
			name = t + "-" + r.name
		}
	}
	r.helm = name
	dir := charts[r.chart]
	if dir == "" {
		return r, nil, fmt.Errorf("%s: no chart folder for %q", file, r.chart)
	}
	if err := e.dependencies(dir); err != nil {
		return r, nil, fmt.Errorf("%s: the dependencies of %s cannot be built: %v", file, r.chart, err)
	}
	merged, err := fluxvalues.Of(hr, e.configMaps, e.objects)
	if err != nil {
		return r, nil, fmt.Errorf("%s: %s: %v", file, r.chart, err)
	}
	values, err := json.Marshal(merged)
	if err != nil {
		return r, nil, err
	}
	vfile := filepath.Join(e.work, "values.json")
	if err := os.WriteFile(vfile, values, 0o600); err != nil {
		return r, nil, err
	}
	kube, err := kubeversion.Of(e.root)
	if err != nil {
		return r, nil, err
	}
	// The flags of the kit render, scripts/check-freshprov-image-registry.sh render_chart
	// (its RENDER_CLUSTER: the Kubernetes of a Sovereign and the seven Gateway API kinds
	// bp-cilium needs at v1, NET-310).
	text, err := e.cmd(nil, dir, nil, "helm", "template", name, ".", "--namespace", r.target, "-f", vfile,
		"--api-versions", "postgresql.cnpg.io/v1", "--api-versions", "cilium.io/v2",
		"--kube-version", kube, "--api-versions", "gateway.networking.k8s.io/v1/GatewayClass,gateway.networking.k8s.io/v1/Gateway,gateway.networking.k8s.io/v1/HTTPRoute,gateway.networking.k8s.io/v1/GRPCRoute,gateway.networking.k8s.io/v1/TLSRoute,gateway.networking.k8s.io/v1/ReferenceGrant,gateway.networking.k8s.io/v1/BackendTLSPolicy", "--skip-schema-validation")
	if err != nil {
		return r, nil, fmt.Errorf("%s: chart %s does not render: %v", file, r.chart, err)
	}
	return r, text, nil
}

// render renders one HelmRelease as Flux installs it.
func (e *env) render(file string, hr obj, charts map[string]string) (release, error) {
	r, text, err := e.template(file, hr, charts)
	if err != nil {
		return r, err
	}
	dup, err := e.duplicateKeys(file, r.chart, text)
	if err != nil {
		return r, fmt.Errorf("%s: the render of %s: %v", file, r.chart, err)
	}
	e.duplicates = append(e.duplicates, dup...)
	objects, err := e.objects(text)
	if err != nil {
		return r, fmt.Errorf("%s: the render of %s: %v", file, r.chart, err)
	}
	testsOn := dig(hr, "spec", "test", "enable") == true
	filtered := testFiltered(hr)
	var manifest, hooks []obj
	for _, o := range objects {
		hook := str(dig(o, "metadata", "annotations", "helm.sh/hook"))
		switch {
		case hook == "":
			manifest = append(manifest, o)
		case testOnly(hook) && (!testsOn || filtered(str(dig(o, "metadata", "name")))):
		default:
			hooks = append(hooks, o)
		}
	}
	if manifest, err = e.postRender(hr, manifest); err != nil {
		return r, fmt.Errorf("%s: the postRenderers of %s/%s: %v", file, r.namespace, r.name, err)
	}
	for _, o := range manifest {
		setLabel(o, "helm.toolkit.fluxcd.io/name", r.name)
		setLabel(o, "helm.toolkit.fluxcd.io/namespace", r.namespace)
	}
	r.objects = append(manifest, hooks...)
	for _, o := range r.objects {
		if str(dig(o, "metadata", "namespace")) == "" && !clusterScoped[str(o["kind"])] {
			meta, _ := o["metadata"].(obj)
			if meta == nil {
				meta = obj{}
				o["metadata"] = meta
			}
			meta["namespace"] = r.target
		}
	}
	return r, nil
}

// testFiltered reports whether the release's spec.test.filters leave the test
// hook of a name out. helm-controller hands them to Helm's ReleaseTesting as
// !name (exclude true) and name, and Helm skips a hook an exclude filter names
// and, when a filter without exclude names any hook, every hook it does not
// name, so the Pod is never created (slot 08 excludes openbao-server-test this
// way, SEC-162).
func testFiltered(hr obj) func(name string) bool {
	exclude, include := map[string]bool{}, map[string]bool{}
	for _, f := range list(dig(hr, "spec", "test", "filters")) {
		if dig(f, "exclude") == true {
			exclude[str(dig(f, "name"))] = true
		} else {
			include[str(dig(f, "name"))] = true
		}
	}
	return func(name string) bool {
		return exclude[name] || (len(include) > 0 && !include[name])
	}
}

// testOnly: every event of the hook is a test event.
func testOnly(hook string) bool {
	for _, ev := range strings.Split(hook, ",") {
		switch strings.TrimSpace(ev) {
		case "test", "test-success", "test-failure":
		default:
			return false
		}
	}
	return true
}

func setLabel(o obj, k, v string) {
	meta, _ := o["metadata"].(obj)
	if meta == nil {
		meta = obj{}
		o["metadata"] = meta
	}
	labels, _ := meta["labels"].(obj)
	if labels == nil {
		labels = obj{}
		meta["labels"] = labels
	}
	labels[k] = v
}

// dependencies builds the dependencies of a chart that declares some and has
// none under charts/; when the build fails for a repository Helm does not know,
// it adds the repositories the chart names (add_dep_repos of
// scripts/lib/helm-dep-repos.sh, in the private list) and builds once more.
// A chart that has some under charts/ gets each file:// library it lacks there
// packaged from its folder (packLibraries).
func (e *env) dependencies(dir string) error {
	b, err := os.ReadFile(filepath.Join(dir, "Chart.yaml")) // #nosec G304 -- a chart of the tree
	if err != nil {
		return err
	}
	if !regexp.MustCompile(`(?m)^dependencies:`).Match(b) {
		return nil
	}
	for _, p := range []string{"charts/*.tgz", "charts/*/Chart.yaml"} {
		if m, _ := filepath.Glob(filepath.Join(dir, p)); len(m) > 0 {
			return e.packLibraries(dir, b)
		}
	}
	extra := []string{"HELM_REPOSITORY_CONFIG=" + e.helmRepos}
	if _, err := e.cmd(nil, dir, extra, filepath.Join(e.self, "scripts", "helm-dep.sh"), "build"); err == nil {
		return nil
	}
	lib := filepath.Join(e.self, "scripts", "lib", "helm-dep-repos.sh")
	if _, err := e.cmd(nil, dir, extra, "bash", "-c", `. "$1" && add_dep_repos .`, "add-dep-repos", lib); err != nil {
		return err
	}
	_, err = e.cmd(nil, dir, extra, filepath.Join(e.self, "scripts", "helm-dep.sh"), "build")
	return err
}

// packLibraries packages into charts/ each file:// dependency that charts/
// does not hold. A chart that vendors its upstream chart in the tree and takes a
// library by its path (bp-keycloak: charts/keycloak-<version>.tgz and
// platform/secrets-lib, SEC-221) has a charts/ that is not empty and still
// lacks the library; the source build packages it from its folder, and so does
// the guard, so the render is the one a Sovereign installs.
func (e *env) packLibraries(dir string, chartYAML []byte) error {
	for _, lib := range missingLibraries(dir, chartYAML) {
		if _, err := e.cmd(nil, dir, nil, "helm", "package", lib, "-d", filepath.Join(dir, "charts")); err != nil {
			return err
		}
	}
	return nil
}

// missingLibraries returns the folder of each file:// dependency of the chart
// in dir that charts/ holds neither as charts/<name>-*.tgz nor as
// charts/<name>/Chart.yaml, in the order of Chart.yaml.
func missingLibraries(dir string, chartYAML []byte) []string {
	var out []string
	in, indent, name, repo := false, -1, "", ""
	flush := func() {
		if name != "" && strings.HasPrefix(repo, "file://") {
			tgz, _ := filepath.Glob(filepath.Join(dir, "charts", name+"-*.tgz"))
			if _, err := os.Stat(filepath.Join(dir, "charts", name, "Chart.yaml")); len(tgz) == 0 && err != nil {
				out = append(out, filepath.Join(dir, filepath.FromSlash(strings.TrimPrefix(repo, "file://"))))
			}
		}
		name, repo = "", ""
	}
	for _, l := range strings.Split(string(chartYAML), "\n") {
		if strings.HasPrefix(l, "dependencies:") {
			in = true
			continue
		}
		t := strings.TrimSpace(l)
		if !in || t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		lead := len(l) - len(strings.TrimLeft(l, " "))
		if lead == 0 && !strings.HasPrefix(l, "-") {
			break
		}
		if strings.HasPrefix(t, "- ") {
			if indent < 0 {
				indent = lead
			}
			if lead == indent {
				flush()
			}
			t = strings.TrimSpace(t[2:])
		}
		if k, v, ok := strings.Cut(t, ":"); ok {
			if i := strings.Index(v, " #"); i >= 0 {
				v = v[:i]
			}
			v = strings.Trim(strings.TrimSpace(v), `"'`)
			switch k {
			case "name":
				name = v
			case "repository":
				repo = v
			}
		}
	}
	flush()
	return out
}

// postRender applies the postRenderers of the release in their order, as
// helm-controller does: one kustomization over the release manifest each.
// Only kustomize patches and images are read; any other field stops the guard.
// A patch that selects its objects by a target must select at least one
// (targetsSelect).
func (e *env) postRender(hr obj, objects []obj) ([]obj, error) {
	for i, pr := range list(dig(hr, "spec", "postRenderers")) {
		k, ok := dig(pr, "kustomize").(obj)
		if !ok {
			return nil, fmt.Errorf("postRenderer %d is not a kustomize post-renderer", i)
		}
		kust := obj{}
		for field, v := range k {
			if field != "patches" && field != "images" {
				return nil, fmt.Errorf("postRenderer %d sets kustomize.%s, which the guard does not apply", i, field)
			}
			kust[field] = v
		}
		release := str(dig(hr, "metadata", "name"))
		if err := e.targetsSelect(release, i, objects, list(kust["patches"])); err != nil {
			return nil, err
		}
		var err error
		if objects, err = e.kustomize(fmt.Sprintf("post-%d", i), objects, kust); err != nil {
			return nil, err
		}
	}
	return objects, nil
}

// targetProbe is the annotation targetsSelect patches onto what a target
// selects.
const targetProbe = "kit-policies.openova.io/target-probe"

// targetsSelect holds that every patch of postRenderer i that carries a target
// selects at least one object. Kustomize applies a patch whose target matches
// nothing as a no-op, so after an upstream rename the release would install
// without the change and nothing would say so. A patch without a target names
// its object by its own kind and name, and kustomize refuses it when no object
// has them. Each target is probed the way kustomize selects: the patches before
// it, which may add the label or the annotation it selects by, then an
// annotation added to every object the target selects.
//
// A slot may switch a patch by the value set: an earlier patch of the release
// writes an annotation from a variable, and the target asks for one value of
// it. Where the value set writes another value, the target is probed a second
// time on the objects as they are with the switch on (switchOn). It must select
// an object then: only the switch itself may be the reason that it selects
// none. Such a patch is reported as SWITCHED OFF.
func (e *env) targetsSelect(release string, i int, objects []obj, patches []any) error {
	for j, p := range patches {
		raw := dig(p, "target")
		if raw == nil {
			continue
		}
		t, err := json.Marshal(raw)
		if err != nil {
			return err
		}
		if _, ok := raw.(obj); !ok {
			return fmt.Errorf("postRenderer %d, patch %d: its target %s is not a selector", i, j, t)
		}
		probe := obj{"target": raw, "patch": fmt.Sprintf(`[{"op": "add", "path": "/metadata/annotations", "value": {%q: "selected"}}]`, targetProbe)}
		name := fmt.Sprintf("post-%d-target-%d", i, j)
		selected, err := e.selects(name, objects, append(append([]any{}, patches[:j]...), probe))
		if err != nil {
			return err
		}
		if selected {
			continue
		}
		patched, err := e.kustomize(name, objects, obj{"patches": patches[:j]})
		if err != nil {
			return err
		}
		if switchOn(objects, patched, str(dig(raw, "annotationSelector"))) {
			if selected, err = e.selects(name, patched, []any{probe}); err != nil {
				return err
			}
		}
		if !selected {
			return fmt.Errorf("postRenderer %d, patch %d: its target %s selects no rendered object, so kustomize would skip the patch", i, j, t)
		}
		e.switchedOff = append(e.switchedOff, fmt.Sprintf("release %s, postRenderer %d, patch %d: this value set gives the annotation of its target %s another value", release, i, j, t))
	}
	return nil
}

// selects says whether the last of patches, a probe, reaches an object.
func (e *env) selects(name string, objects []obj, patches []any) (bool, error) {
	built, err := e.kustomize(name, objects, obj{"patches": patches})
	if err != nil {
		return false, err
	}
	for _, o := range built {
		if str(dig(o, "metadata", "annotations", targetProbe)) == "selected" {
			return true, nil
		}
	}
	return false, nil
}

// switchOn gives the annotation a selector "key=value" names that value on
// every object of patched that carries the key with another one, and says
// whether there was any. The key must come from a patch of the release: an
// annotation the chart itself renders is no switch.
func switchOn(rendered, patched []obj, selector string) bool {
	k, value, ok := strings.Cut(selector, "=")
	if !ok || strings.ContainsAny(k, "!, ") || strings.ContainsAny(value, "=, ") {
		return false
	}
	for _, o := range rendered {
		if dig(o, "metadata", "annotations", k) != nil {
			return false
		}
	}
	on := false
	for _, o := range patched {
		if a, ok := dig(o, "metadata", "annotations").(obj); ok && a[k] != nil {
			a[k] = value
			on = true
		}
	}
	return on
}

// kustomize builds the objects with the patches and images of kust, in a
// directory of its own under the work directory, and returns the result.
func (e *env) kustomize(name string, objects []obj, kust obj) ([]obj, error) {
	dir := filepath.Join(e.work, name)
	if err := os.RemoveAll(dir); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	full := obj{"apiVersion": "kustomize.config.k8s.io/v1beta1", "kind": "Kustomization"}
	for field, v := range kust {
		full[field] = v
	}
	var names []any
	for n, o := range objects {
		b, err := json.Marshal(o)
		if err != nil {
			return nil, err
		}
		file := fmt.Sprintf("r%05d.json", n)
		if err := os.WriteFile(filepath.Join(dir, file), b, 0o600); err != nil {
			return nil, err
		}
		names = append(names, file)
	}
	full["resources"] = names
	b, err := json.Marshal(full)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "kustomization.yaml"), b, 0o600); err != nil {
		return nil, err
	}
	built, err := e.cmd(nil, "", nil, "kubectl", "kustomize", dir)
	if err != nil {
		return nil, err
	}
	return e.objects(built)
}

// clusterScoped names the kinds without a namespace that the kit renders; an
// object of any other kind without one gets the release namespace, as Helm
// sets it at install.
var clusterScoped = map[string]bool{
	"APIService": true, "CSIDriver": true, "ClusterIssuer": true, "ClusterPolicy": true, "ClusterRole": true,
	"ClusterRoleBinding": true, "ClusterSecretStore": true, "ClusterExternalSecret": true, "Composition": true,
	"CompositeResourceDefinition": true, "Configuration": true, "CustomResourceDefinition": true,
	"DeletingPolicy": true, "DeploymentRuntimeConfig": true, "Function": true, "GatewayClass": true,
	"GeneratingPolicy": true, "ImageValidatingPolicy": true, "IngressClass": true, "MutatingPolicy": true,
	"MutatingWebhookConfiguration": true, "Namespace": true, "PersistentVolume": true, "PriorityClass": true,
	"Provider": true, "RuntimeClass": true, "StorageClass": true, "ValidatingAdmissionPolicy": true,
	"ValidatingAdmissionPolicyBinding": true, "ValidatingPolicy": true, "ValidatingWebhookConfiguration": true,
	"VolumeSnapshotClass": true, "CiliumClusterwideNetworkPolicy": true, "CiliumLoadBalancerIPPool": true,
	"ClusterPolicyReport": true, "ClusterCleanupPolicy": true,
}
