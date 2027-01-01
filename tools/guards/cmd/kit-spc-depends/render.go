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
	"sort"
	"strings"

	"github.com/openova-io/openova/tools/guards/internal/fluxvalues"
	"github.com/openova-io/openova/tools/guards/internal/kubeversion"
)

// env holds the tree under judgement, the tree the guard runs from (its own
// image-path and scripts/lib/helm-dep-repos.sh), a scratch folder, the charts
// of the tree by name and the renders already made.
type env struct {
	root, self, work string
	imagePath        string
	helmRepos        string
	charts           map[string]string
	renders          map[string]rendered
	built            map[string]bool
	configMaps       []obj // those of the kit being read, substituted
}

// rendered is what the guard keeps of one render of a chart.
type rendered struct {
	kinds, crds []string
}

// release is one HelmRelease of a kit as one value set substitutes it.
type release struct {
	file, name, namespace, chart string
	deps                         []string // namespace/name of each spec.dependsOn entry
	suspended                    bool
	outside                      bool     // its chart is not a chart of this tree (outsideTree)
	kinds                        []string // namespace/name of each SecretProviderClass it renders
	crds                         []string // group/Kind of each CustomResourceDefinition it installs
}

func (r release) id() string { return r.namespace + "/" + r.name }

// raw is an object a kit file holds that is not a HelmRelease: Flux applies it
// with the kit itself, in the kit's one server-side dry-run.
type raw struct {
	file, group, kind, id string // id is namespace/name, or the name of a cluster object
	defines               string // group/Kind, when the object is a CustomResourceDefinition
}

// setup checks the tools, builds image-path (the substitution of the kit) and
// makes a private copy of Helm's repository list.
func (e *env) setup() error {
	for _, t := range []string{"bash", "go", "helm", "yq"} {
		if _, err := exec.LookPath(t); err != nil {
			return fmt.Errorf("%s is not on PATH: %v", t, err)
		}
	}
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
	if err := os.WriteFile(e.helmRepos, repos, 0o600); err != nil {
		return err
	}
	charts, err := chartDirs(e.root)
	if err != nil {
		return err
	}
	e.charts, e.renders, e.built = charts, map[string]rendered{}, map[string]bool{}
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

// readKit substitutes and renders every HelmRelease of the files a kit lists,
// and reads every other object of those files (the raw objects). A kit entry
// that is not a file, a release whose chart is neither a chart of this tree nor
// in outsideTree, a release defined twice and a chart that does not render are
// errors: a verdict that misses them is not the kit's.
func (e *env) readKit(kit string, vars []string) ([]release, []raw, error) {
	path := filepath.Join(e.root, kit)
	b, err := e.cmd(nil, "", nil, "yq", "-o=json", "-I=0", ".resources", path)
	if err != nil {
		return nil, nil, fmt.Errorf("the kit %s cannot be read: %v", kit, err)
	}
	var files []string
	if err := json.Unmarshal(b, &files); err != nil || len(files) == 0 {
		return nil, nil, fmt.Errorf("%s lists no resource", kit)
	}
	var vargs []string
	for _, v := range vars {
		vargs = append(vargs, "-vars", v)
	}
	// The ConfigMaps of the kit first: a release may read its values from one
	// (fluxvalues). A path that is not a file is refused by the loop below.
	e.configMaps = nil
	for _, f := range files {
		full := filepath.Clean(filepath.Join(filepath.Dir(path), f))
		b, err := os.ReadFile(full) // #nosec G304 -- a file of the kit
		if err != nil || !bytes.Contains(b, []byte("kind: ConfigMap")) {
			continue
		}
		cms, err := e.substituted(full, `select(.kind == "ConfigMap")`, vargs)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %v", f, err)
		}
		e.configMaps = append(e.configMaps, cms...)
	}
	seen := map[string]string{}
	var out []release
	var raws []raw
	for _, f := range files {
		full := filepath.Clean(filepath.Join(filepath.Dir(path), f))
		rel, err := filepath.Rel(e.root, full)
		if err != nil || strings.HasPrefix(rel, "..") {
			return nil, nil, fmt.Errorf("%s: the entry %s is outside the tree", kit, f)
		}
		if st, err := os.Stat(full); err != nil || !st.Mode().IsRegular() {
			return nil, nil, fmt.Errorf("%s: the entry %s is not a file (a folder or a remote is not read here)", kit, f)
		}
		hrs, err := e.substituted(full, `select(.kind == "HelmRelease")`, vargs)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %v", rel, err)
		}
		for _, hr := range hrs {
			r, err := e.release(rel, hr)
			if err != nil {
				return nil, nil, err
			}
			if other, dup := seen[r.id()]; dup {
				return nil, nil, fmt.Errorf("%s: the HelmRelease %s is also defined in %s", rel, r.id(), other)
			}
			seen[r.id()] = rel
			out = append(out, r)
		}
		others, err := e.substituted(full, `select(.kind != "HelmRelease")`, vargs)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %v", rel, err)
		}
		for _, o := range others {
			raws = append(raws, rawObject(rel, o))
		}
	}
	return out, raws, nil
}

// readOverlay reads the releases of a pack's overlay, the files its
// kustomization lists, without rendering them. A folder it lists holds the
// chart sources and is not read: a release there would be missed, and an edge
// to it is then a finding.
func (e *env) readOverlay(overlay string, vars []string) ([]release, error) {
	if overlay == "" {
		return nil, nil
	}
	path := filepath.Join(e.root, overlay)
	b, err := e.cmd(nil, "", nil, "yq", "-o=json", "-I=0", ".resources // []", path)
	if err != nil {
		return nil, fmt.Errorf("the overlay %s cannot be read: %v", overlay, err)
	}
	var files []string
	if err := json.Unmarshal(b, &files); err != nil {
		return nil, fmt.Errorf("the overlay %s: its resources are no list of names: %v", overlay, err)
	}
	var vargs []string
	for _, v := range vars {
		vargs = append(vargs, "-vars", v)
	}
	var out []release
	for _, f := range files {
		full := filepath.Clean(filepath.Join(filepath.Dir(path), f))
		rel, err := filepath.Rel(e.root, full)
		if err != nil || strings.HasPrefix(rel, "..") {
			return nil, fmt.Errorf("%s: the entry %s is outside the tree", overlay, f)
		}
		st, err := os.Stat(full)
		if err != nil {
			return nil, fmt.Errorf("%s: the entry %s: %v", overlay, f, err)
		}
		if st.IsDir() {
			continue
		}
		hrs, err := e.substituted(full, `select(.kind == "HelmRelease")`, vargs)
		if err != nil {
			return nil, fmt.Errorf("%s: %v", rel, err)
		}
		for _, hr := range hrs {
			r, err := edges(rel, hr)
			if err != nil {
				return nil, err
			}
			out = append(out, r)
		}
	}
	return out, nil
}

// substituted reads the documents of a kit file that a yq selection keeps, as
// Flux's post-build step substitutes them.
func (e *env) substituted(full, selection string, vargs []string) ([]obj, error) {
	text, err := e.cmd(nil, "", nil, "yq", selection+` | ... comments=""`, full)
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(text)) == 0 {
		return nil, nil
	}
	sub, err := e.cmd(text, "", nil, e.imagePath, append([]string{"subst"}, vargs...)...)
	if err != nil {
		return nil, err
	}
	return e.objects(sub)
}

// rawObject reads the kind and the name of one raw object of a kit file.
func rawObject(file string, o obj) raw {
	r := raw{file: file, group: group(str(o["apiVersion"])), kind: str(o["kind"]), id: str(dig(o, "metadata", "name"))}
	if ns := str(dig(o, "metadata", "namespace")); ns != "" {
		r.id = ns + "/" + r.id
	}
	if d := crdOf(o); d != "" {
		r.defines = d
	}
	return r
}

// crdOf is group/Kind of the kind a CustomResourceDefinition defines, or ""
// when the object is not one.
func crdOf(o obj) string {
	if str(o["kind"]) != "CustomResourceDefinition" || group(str(o["apiVersion"])) != "apiextensions.k8s.io" {
		return ""
	}
	return str(dig(o, "spec", "group")) + "/" + str(dig(o, "spec", "names", "kind"))
}

// edges reads the name, the chart, the dependencies and the suspension of one
// substituted HelmRelease.
func edges(file string, hr obj) (release, error) {
	r := release{file: file, name: str(dig(hr, "metadata", "name")), namespace: str(dig(hr, "metadata", "namespace")),
		chart: str(dig(hr, "spec", "chart", "spec", "chart"))}
	if r.namespace == "" {
		r.namespace = "default"
	}
	if r.name == "" {
		return r, fmt.Errorf("%s: a HelmRelease has no metadata.name", file)
	}
	for _, d := range list(dig(hr, "spec", "dependsOn")) {
		name, ns := str(dig(d, "name")), str(dig(d, "namespace"))
		if name == "" {
			return r, fmt.Errorf("%s: an entry of spec.dependsOn of %s has no name", file, r.id())
		}
		if ns == "" {
			ns = r.namespace
		}
		r.deps = append(r.deps, ns+"/"+name)
	}
	r.suspended = dig(hr, "spec", "suspend") == true
	return r, nil
}

// release reads one substituted HelmRelease and, unless it is suspended,
// renders its chart.
func (e *env) release(file string, hr obj) (release, error) {
	r, err := edges(file, hr)
	if err != nil || r.suspended {
		return r, err
	}
	dir := e.charts[r.chart]
	if dir == "" {
		if _, listed := outsideTree[r.id()]; listed {
			r.outside = true
			return r, nil
		}
		return r, fmt.Errorf("%s: the chart %q of %s is not a chart of this tree (platform/*/chart, products/*/chart, products/*/*/chart), and outsideTree in main.go does not name the release", file, r.chart, r.id())
	}
	got, err := e.render(file, r, hr, dir)
	if err != nil {
		return r, err
	}
	r.kinds, r.crds = got.kinds, got.crds
	return r, nil
}

// render renders the chart of one HelmRelease as Flux installs it, the chart's
// crds/ folder included (Flux installs it by default), and returns the
// SecretProviderClass objects and the CustomResourceDefinitions it holds. Two
// releases with one chart, name, namespace, values and tests are rendered once.
func (e *env) render(file string, r release, hr obj, dir string) (rendered, error) {
	target := str(dig(hr, "spec", "targetNamespace"))
	name := str(dig(hr, "spec", "releaseName"))
	if name == "" {
		name = r.name
		if target != "" {
			name = target + "-" + r.name
		}
	}
	if target == "" {
		target = r.namespace
	}
	merged, err := fluxvalues.Of(hr, e.configMaps, e.objects)
	if err != nil {
		return rendered{}, fmt.Errorf("%s: %s: %v", file, r.id(), err)
	}
	values, err := json.Marshal(merged)
	if err != nil {
		return rendered{}, err
	}
	test, err := json.Marshal(dig(hr, "spec", "test"))
	if err != nil {
		return rendered{}, err
	}
	// Flux installs the chart's crds/ folder unless spec.install.crds is Skip.
	withCRDs := str(dig(hr, "spec", "install", "crds")) != "Skip"
	key := strings.Join([]string{dir, name, target, string(values), string(test), fmt.Sprint(withCRDs)}, "\x00")
	if got, done := e.renders[key]; done {
		return got, nil
	}
	if !e.built[dir] {
		if err := e.dependencies(dir); err != nil {
			return rendered{}, fmt.Errorf("%s: the dependencies of %s cannot be built: %v", file, r.chart, err)
		}
		e.built[dir] = true
	}
	vfile := filepath.Join(e.work, "values.json")
	if err := os.WriteFile(vfile, values, 0o600); err != nil {
		return rendered{}, err
	}
	kube, err := kubeversion.Of(e.root)
	if err != nil {
		return rendered{}, err
	}
	// The flags of the kit render (scripts/check-freshprov-image-registry.sh
	// render_chart, with its RENDER_CLUSTER: the Kubernetes of a Sovereign and the
	// seven Gateway API kinds bp-cilium needs at v1, NET-310), and the API version
	// of the kind: on a cluster where the driver runs, a template that asks for it
	// renders the object.
	args := []string{"template", name, ".", "--namespace", target, "-f", vfile,
		"--api-versions", "postgresql.cnpg.io/v1", "--api-versions", "cilium.io/v2",
		"--kube-version", kube, "--api-versions", "gateway.networking.k8s.io/v1/GatewayClass,gateway.networking.k8s.io/v1/Gateway,gateway.networking.k8s.io/v1/HTTPRoute,gateway.networking.k8s.io/v1/GRPCRoute,gateway.networking.k8s.io/v1/TLSRoute,gateway.networking.k8s.io/v1/ReferenceGrant,gateway.networking.k8s.io/v1/BackendTLSPolicy",
		"--api-versions", kindGroup + "/v1", "--skip-schema-validation"}
	if withCRDs {
		args = append(args, "--include-crds")
	}
	text, err := e.cmd(nil, dir, nil, "helm", args...)
	if err != nil {
		return rendered{}, fmt.Errorf("%s: chart %s does not render for %s: %v", file, r.chart, r.id(), err)
	}
	objects, err := e.objects(text)
	if err != nil {
		return rendered{}, fmt.Errorf("%s: the render of %s: %v", file, r.chart, err)
	}
	testsOn := dig(hr, "spec", "test", "enable") == true
	filtered := testFiltered(hr)
	var got rendered
	for _, o := range objects {
		hook := str(dig(o, "metadata", "annotations", "helm.sh/hook"))
		if hook != "" && testOnly(hook) && (!testsOn || filtered(str(dig(o, "metadata", "name")))) {
			continue
		}
		if d := crdOf(o); d != "" {
			got.crds = append(got.crds, d)
			continue
		}
		if str(o["kind"]) != kindName || group(str(o["apiVersion"])) != kindGroup {
			continue
		}
		ns := str(dig(o, "metadata", "namespace"))
		if ns == "" {
			ns = target
		}
		got.kinds = append(got.kinds, ns+"/"+str(dig(o, "metadata", "name")))
	}
	sort.Strings(got.kinds)
	sort.Strings(got.crds)
	e.renders[key] = got
	return got, nil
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

// testFiltered reports whether the release's spec.test.filters leave the test
// hook of a name out: helm-controller hands them to Helm as !name (exclude
// true) and name, and Helm skips a hook an exclude filter names and, when a
// filter without exclude names any hook, every hook it does not name.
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
