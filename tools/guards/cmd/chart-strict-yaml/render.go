package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"

	"github.com/openova-io/openova/tools/guards/internal/fluxvalues"
	"github.com/openova-io/openova/tools/guards/internal/kitunits"
	"github.com/openova-io/openova/tools/guards/internal/kubeversion"
	"github.com/openova-io/openova/tools/guards/internal/publishedcharts"
)

type obj = map[string]any

const (
	primaryVars   = "tests/fixtures/variables/two-region-primary.env"
	secondaryVars = "tests/fixtures/variables/two-region-secondary.env"
	renderInputs  = "scripts/netpol-render-inputs.json"
	// ownZone is what the provisioner writes when an installation answers for its
	// own zone (wildcard_cert_issuer of core/cmd/sovereign-ops/internal/firstboot/testdata):
	// the name servers' chart creates and signs the zone for an issuer of this name.
	ownZone = "WILDCARD_CERT_ISSUER=letsencrypt-dns01-staging-own-zone\n"
	gateway = "gateway.networking.k8s.io/v1/"
)

var issuerLine = regexp.MustCompile(`(?m)^WILDCARD_CERT_ISSUER=\S+`)

// clusterFlags are those of the smoke render of blueprint-release.yaml and of the
// kit's own render checks: the kinds a Sovereign serves. The run adds its Kubernetes.
var clusterFlags = []string{"--include-crds", "--skip-schema-validation",
	"--api-versions", "postgresql.cnpg.io/v1", "--api-versions", "cilium.io/v2", "--api-versions", "secrets-store.csi.x-k8s.io/v1",
	"--api-versions", gateway + "GatewayClass," + gateway + "Gateway," + gateway + "HTTPRoute," + gateway + "GRPCRoute," +
		gateway + "TLSRoute," + gateway + "ReferenceGrant," + gateway + "BackendTLSPolicy"}

// outsideTree are the kit releases whose chart is an upstream one that no
// release of this repository publishes.
var outsideTree = map[string]bool{"flux-system/local-path": true}

// render is one chart at one set of values, and what came of it.
type render struct {
	chart, dir, release, namespace string
	flags                          []string // the values: -f and --set
	defaults                       bool
	sets                           []string // the names of the value sets that come to this render
	found                          []finding
	failed                         error
}

// env holds the tree under judgement, the tree the guard runs from and a scratch folder.
type env struct{ root, self, work string }

// cmd runs a tool and returns its standard output; an error carries the last
// line of its error output that says something.
func (e *env) cmd(stdin []byte, dir string, extra []string, name string, args ...string) ([]byte, error) {
	c := exec.Command(name, args...) // #nosec G204 -- the guard's own tools
	c.Dir, c.Env, c.Stdin = dir, append(os.Environ(), extra...), bytes.NewReader(stdin)
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &errb
	if err := c.Run(); err != nil {
		text, _, _ := strings.Cut(errb.String(), "Use --debug flag")
		lines := strings.Split(strings.TrimSpace(text), "\n")
		return nil, fmt.Errorf("%s: %w: %s", filepath.Base(name), err, lines[len(lines)-1])
	}
	return out.Bytes(), nil
}

// objects reads YAML documents into objects, an empty document left out.
func (e *env) objects(yaml []byte) ([]obj, error) {
	b, err := e.cmd(yaml, "", nil, "yq", "-o=json", "-I=0", ".", "-")
	if err != nil {
		return nil, err
	}
	var out []obj
	for d := json.NewDecoder(bytes.NewReader(b)); ; {
		var o obj
		if err := d.Decode(&o); errors.Is(err, io.EOF) {
			return out, nil
		} else if err != nil {
			return nil, err
		}
		if o != nil {
			out = append(out, o)
		}
	}
}

// plan lists every render: the chart's own value sets, then those of the kits.
// Value sets that come to the same render share it.
func (e *env) plan() ([]*render, error) {
	folders, err := publishedcharts.Folders(e.root)
	if err != nil {
		return nil, err
	}
	if len(folders) == 0 {
		return nil, errors.New("the tree publishes no chart")
	}
	inputs := map[string]struct {
		Set     []string `json:"set"`
		Release string   `json:"release"` // the values are those of this kit release: rendered with the kit
	}{}
	b, err := os.ReadFile(filepath.Join(e.root, renderInputs)) // #nosec G304 -- a file of the tree
	if err == nil {
		err = json.Unmarshal(b, &inputs)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%s: %w", renderInputs, err)
	}
	names := make([]string, 0, len(folders))
	for name := range folders {
		names = append(names, name)
	}
	sort.Strings(names)
	var out []*render
	for _, name := range names {
		dir := filepath.Join(e.root, folders[name])
		add := func(set string, flags ...string) {
			out = append(out, &render{chart: name, dir: dir, release: "smoke-" + name, namespace: "default",
				flags: flags, defaults: len(flags) == 0, sets: []string{set}})
		}
		add("defaults")
		if in := inputs[folders[name]]; len(in.Set) > 0 && in.Release == "" {
			var flags []string
			for _, s := range in.Set {
				flags = append(flags, "--set", s)
			}
			add(renderInputs, flags...)
		}
		for _, pattern := range []string{"ci/*-values.yaml", "values-*.yaml"} {
			files, err := filepath.Glob(filepath.Join(dir, pattern))
			if err != nil {
				return nil, err
			}
			for _, f := range files {
				add(strings.TrimPrefix(f, dir+"/"), "-f", f)
			}
		}
	}
	kits, err := e.kits(folders)
	return append(out, kits...), err
}

// kits lists the renders of the kit releases of published charts.
func (e *env) kits(folders map[string]string) ([]*render, error) {
	imagePath := filepath.Join(e.work, "image-path")
	if _, err := e.cmd(nil, filepath.Join(e.self, "tools", "guards"), nil, "go", "build", "-o", imagePath, "./cmd/image-path"); err != nil {
		return nil, fmt.Errorf("the substitution of the kit: %w", err)
	}
	zone := filepath.Join(e.work, "own-zone.env")
	if err := os.WriteFile(zone, []byte(ownZone), 0o600); err != nil {
		return nil, err
	}
	// The files of two regions name an own-zone issuer, so the provider's zone is
	// the issuer of the base values, laid over them.
	base, err := os.ReadFile(filepath.Join(e.root, kitunits.BaseVars))
	if err != nil {
		return nil, err
	}
	issuer := issuerLine.Find(base)
	if issuer == nil || bytes.HasSuffix(issuer, []byte("-own-zone")) {
		return nil, fmt.Errorf("%s names no issuer of the provider's zone", kitunits.BaseVars)
	}
	provider := filepath.Join(e.work, "provider-zone.env")
	if err := os.WriteFile(provider, append(issuer, '\n'), 0o600); err != nil {
		return nil, err
	}
	regions := []struct {
		name string
		vars []string
	}{{"one region", nil}, {"primary of two regions", []string{filepath.Join(e.root, primaryVars)}},
		{"secondary of two regions", []string{filepath.Join(e.root, secondaryVars)}}}
	units, err := kitunits.Plan(e.root, e.work)
	if err != nil {
		return nil, err
	}
	var out []*render
	same, text := map[string]*render{}, map[string][]byte{}
	for _, u := range units {
		if u.Role != "primary" { // the regions are laid over the base values here
			continue
		}
		if text[u.Kit] == nil {
			if text[u.Kit], err = e.kitText(u.Kit); err != nil {
				return nil, fmt.Errorf("the kit %s: %w", u.Kit, err)
			}
		}
		for _, region := range regions {
			for _, own := range []bool{false, true} {
				vars := append(append([]string{u.Vars[0]}, region.vars...), u.Vars[1:]...)
				set := strings.TrimSuffix(u.Kit, "/kustomization.yaml") + ", pack " + u.Pack + ", " + region.name
				if own {
					vars, set = append(vars, zone), set+", own zone"
				} else {
					vars = append(vars, provider)
				}
				args := []string{"subst"}
				for _, v := range vars {
					args = append(args, "-vars", v)
				}
				b, err := e.cmd(text[u.Kit], "", nil, imagePath, args...)
				if err != nil {
					return nil, fmt.Errorf("%s: %w", set, err)
				}
				objects, err := e.objects(b)
				if err != nil {
					return nil, fmt.Errorf("%s: %w", set, err)
				}
				for _, hr := range objects {
					if hr["kind"] != "HelmRelease" || dig(hr, "spec", "suspend") == true {
						continue
					}
					r, values, err := e.release(hr, objects, folders)
					if err != nil {
						return nil, fmt.Errorf("%s: %w", set, err)
					}
					if r == nil {
						continue
					}
					key := strings.Join([]string{r.dir, r.release, r.namespace, string(values)}, "\x00")
					if first := same[key]; first != nil {
						first.sets = append(first.sets, set)
						continue
					}
					file := filepath.Join(e.work, fmt.Sprintf("values-%d.json", len(out)))
					if err := os.WriteFile(file, values, 0o600); err != nil {
						return nil, err
					}
					r.flags, r.sets = []string{"-f", file}, []string{set}
					same[key], out = r, append(out, r)
				}
			}
		}
	}
	return out, nil
}

// kitText is every HelmRelease and ConfigMap of the files a kit lists, before substitution.
func (e *env) kitText(kit string) ([]byte, error) {
	path := filepath.Join(e.root, kit)
	b, err := e.cmd(nil, "", nil, "yq", "-o=json", "-I=0", ".resources", path)
	if err != nil {
		return nil, err
	}
	var files []string
	if err := json.Unmarshal(b, &files); err != nil || len(files) == 0 {
		return nil, errors.New("it lists no resource")
	}
	args := []string{`select(.kind == "HelmRelease" or .kind == "ConfigMap") | ... comments=""`}
	for _, f := range files {
		args = append(args, filepath.Join(filepath.Dir(path), f))
	}
	return e.cmd(nil, "", nil, "yq", args...)
}

// release reads the chart, the name and the values Flux hands Helm for one
// HelmRelease; nil for a release of an upstream chart (outsideTree).
func (e *env) release(hr obj, kit []obj, folders map[string]string) (*render, []byte, error) {
	name, own := str(dig(hr, "metadata", "name")), str(dig(hr, "metadata", "namespace"))
	r := &render{chart: str(dig(hr, "spec", "chart", "spec", "chart")), release: str(dig(hr, "spec", "releaseName")), namespace: str(dig(hr, "spec", "targetNamespace"))}
	folder, published := folders[r.chart]
	if !published {
		if outsideTree[own+"/"+name] {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("the chart %q of the release %s/%s is no published chart of this tree, and outsideTree does not name the release", r.chart, own, name)
	}
	r.dir = filepath.Join(e.root, folder)
	if r.release == "" {
		r.release = strings.TrimPrefix(r.namespace+"-"+name, "-")
	}
	if r.namespace == "" {
		r.namespace = own
	}
	var maps []obj
	for _, o := range kit {
		if o["kind"] == "ConfigMap" {
			maps = append(maps, o)
		}
	}
	merged, err := fluxvalues.Of(hr, maps, e.objects)
	if err != nil {
		return nil, nil, fmt.Errorf("%s/%s: %w", own, name, err)
	}
	values, err := json.Marshal(merged)
	return r, values, err
}

func dig(o obj, path ...string) any {
	var v any = o
	for _, p := range path {
		m, _ := v.(obj)
		v = m[p]
	}
	return v
}

func str(v any) string { s, _ := v.(string); return s }

// renderAll builds the dependencies of each chart once, then renders and judges,
// as many at a time as the machine has processors.
func (e *env) renderAll(renders []*render) error {
	var dirs []string
	seen := map[string]bool{}
	for _, r := range renders {
		if !seen[r.dir] {
			seen[r.dir], dirs = true, append(dirs, r.dir)
		}
	}
	errs := make([]error, len(dirs))
	each(len(dirs), func(i int) {
		if err := e.dependencies(i, dirs[i]); err != nil {
			errs[i] = fmt.Errorf("the dependencies of %s: %w", strings.TrimPrefix(dirs[i], e.root+"/"), err)
		}
	})
	if err := errors.Join(errs...); err != nil {
		return err
	}
	kube, err := kubeversion.Of(e.root)
	if err != nil {
		return err
	}
	each(len(renders), func(i int) {
		r := renders[i]
		args := append([]string{"template", r.release, ".", "--namespace", r.namespace, "--kube-version", kube}, clusterFlags...)
		text, err := e.cmd(nil, r.dir, nil, "helm", append(args, r.flags...)...)
		if err == nil {
			r.found, err = e.judge(r.chart, r.release, text)
		}
		r.failed = err
	})
	return nil
}

func each(n int, do func(i int)) {
	slots := make(chan struct{}, runtime.NumCPU())
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer func() { <-slots; wg.Done() }()
			do(i)
		}()
	}
	wg.Wait()
}

// dependencies fills charts/ of a chart that declares dependencies: by
// scripts/helm-dep.sh when it holds none, else (upstream charts kept in the tree)
// by packaging the libraries it names by path and lacks. Helm's repository list
// and cache are private to the build: two charts may give one name to two addresses.
func (e *env) dependencies(i int, dir string) error {
	b, err := e.cmd(nil, "", nil, "yq", "-o=json", "-I=0", ".dependencies // []", filepath.Join(dir, "Chart.yaml"))
	if err != nil {
		return err
	}
	var deps []struct{ Name, Repository string }
	if err := json.Unmarshal(b, &deps); err != nil || len(deps) == 0 {
		return err
	}
	held, err := filepath.Glob(filepath.Join(dir, "charts", "*"))
	if err != nil {
		return err
	}
	if len(held) == 0 {
		own := filepath.Join(e.work, fmt.Sprintf("helm-%d", i))
		_, err := e.cmd(nil, dir, []string{"HELM_REPOSITORY_CONFIG=" + own + ".yaml", "HELM_REPOSITORY_CACHE=" + own},
			filepath.Join(e.self, "scripts", "helm-dep.sh"), "build")
		return err
	}
	for _, d := range deps {
		library, local := strings.CutPrefix(d.Repository, "file://")
		packed, _ := filepath.Glob(filepath.Join(dir, "charts", d.Name+"-*.tgz"))
		_, err := os.Stat(filepath.Join(dir, "charts", d.Name))
		if !local || len(packed) > 0 || err == nil {
			continue
		}
		if _, err := e.cmd(nil, dir, nil, "helm", "package", library, "-d", "charts"); err != nil {
			return err
		}
	}
	return nil
}
