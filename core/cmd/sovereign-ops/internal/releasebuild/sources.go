package releasebuild

import (
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"sigs.k8s.io/yaml"
)

// kitDir is the kit in the source tree; the kit artifact holds its content.
const kitDir = "clusters/_template"

// slot is one HelmRelease of the kit: its chart pin, the HelmRepository it
// names (namespace/name, or kind:namespace/name for another source kind),
// and its values, one map per value set.
type slot struct {
	where, releaseName, namespace, source string
	chart                                 ref
	values                                []map[string]interface{}
}

// found is one reference and where it was read.
type found struct{ value, where string }

// kitSources is what the kit names: its slots, the images of its plain
// manifests and image overrides, its Crossplane packages, and the slots whose
// chart a release cannot list.
type kitSources struct {
	slots         []*slot
	images, xpkgs []found
	problems      []string
	repos         map[string]string
	overridden    map[string]bool
	plain         []found
	bySlot        map[string]*slot
	valueSet      int
}

type header struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   struct{ Name, Namespace string }
}

type imageOverride struct{ Name, NewName, NewTag, Digest string }

func (o imageOverride) ref() string {
	s := o.Name
	if o.NewName != "" {
		s = o.NewName
	}
	if o.Digest != "" {
		return s + "@" + o.Digest
	}
	if o.NewTag != "" {
		return s + ":" + o.NewTag
	}
	return s
}

// files returns the regular files under dir of tree whose name matches keep,
// as slash paths relative to tree, sorted.
func files(tree, dir string, keep func(name string) bool) ([]string, error) {
	var out []string
	err := filepath.WalkDir(filepath.Join(tree, dir), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !keep(d.Name()) {
			return err
		}
		rel, err := filepath.Rel(tree, p)
		out = append(out, filepath.ToSlash(rel))
		return err
	})
	sort.Strings(out)
	return out, err
}

// readKit reads every YAML file of the kit, substituted with each value set.
// The slots are read with the first set; their values and the images with
// every set.
func readKit(tree string, sets []map[string]string) (*kitSources, error) {
	names, err := files(tree, kitDir, func(n string) bool { return strings.HasSuffix(n, ".yaml") || strings.HasSuffix(n, ".yml") })
	if err != nil || len(names) == 0 {
		return nil, fmt.Errorf("%s holds no YAML file (%v)", kitDir, err)
	}
	k := &kitSources{repos: map[string]string{}, overridden: map[string]bool{}, bySlot: map[string]*slot{}}
	for si, vars := range sets {
		k.valueSet = si
		for _, name := range names {
			b, err := os.ReadFile(filepath.Join(tree, name)) // #nosec G304 -- a file of the extracted source tree
			if err != nil {
				return nil, err
			}
			text, err := substitute(stripCommentLines(string(b)), vars)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
			for di, doc := range splitDocs([]byte(text)) {
				if err := k.read(name, doc); err != nil {
					return nil, fmt.Errorf("%s document %d: %w", name, di+1, err)
				}
			}
		}
	}
	var kept []*slot
	for _, s := range k.slots {
		url := k.repos[s.source]
		switch {
		case !strings.HasPrefix(url, "oci://"):
			k.problems = append(k.problems, fmt.Sprintf("%s: its chart source %s is not an OCI HelmRepository of the kit, so no registry holds its chart by digest", s.where, s.source))
		case s.chart.Repo == "" || s.chart.Tag == "":
			k.problems = append(k.problems, s.where+": spec.chart.spec names no chart and version")
		default:
			host, p, _ := strings.Cut(strings.TrimSuffix(strings.TrimPrefix(url, "oci://"), "/"), "/")
			s.chart.Host, s.chart.Repo = host, strings.TrimPrefix(p+"/"+s.chart.Repo, "/")
			kept = append(kept, s)
		}
	}
	k.slots = kept
	// An image of a plain manifest whose name an image override names is
	// rewritten by that override, which is listed instead.
	for _, f := range k.plain {
		name := strings.SplitN(f.value, "@", 2)[0]
		if i := strings.LastIndex(name, ":"); i > strings.LastIndex(name, "/") {
			name = name[:i]
		}
		if !k.overridden[name] {
			k.images = append(k.images, f)
		}
	}
	return k, nil
}

// read takes one document of the kit file name.
func (k *kitSources) read(name string, doc []byte) error {
	var h header
	if err := yaml.Unmarshal(doc, &h); err != nil {
		return err
	}
	where := fmt.Sprintf("%s (%s %s)", name, h.Kind, h.Metadata.Name)
	group, _, _ := strings.Cut(h.APIVersion, "/")
	switch {
	case group == "source.toolkit.fluxcd.io" && h.Kind == "HelmRepository":
		var o struct{ Spec struct{ URL string } }
		err := yaml.Unmarshal(doc, &o)
		k.repos[h.Metadata.Namespace+"/"+h.Metadata.Name] = o.Spec.URL
		return err
	case group == "helm.toolkit.fluxcd.io" && h.Kind == "HelmRelease":
		var o struct {
			Spec struct {
				ReleaseName, TargetNamespace string
				Chart                        struct {
					Spec struct {
						Chart, Version string
						SourceRef      struct{ Kind, Name, Namespace string }
					}
				}
				Values map[string]interface{}
			}
		}
		if err := yaml.Unmarshal(doc, &o); err != nil {
			return err
		}
		key := name + "/" + h.Metadata.Namespace + "/" + h.Metadata.Name
		s, ok := k.bySlot[key]
		if !ok && k.valueSet > 0 {
			return fmt.Errorf("%s is in the kit only with value set %d", where, k.valueSet+1)
		}
		if !ok {
			c := o.Spec.Chart.Spec
			s = &slot{where: where, releaseName: o.Spec.ReleaseName, namespace: o.Spec.TargetNamespace, chart: ref{Repo: c.Chart, Tag: c.Version}}
			if s.releaseName == "" {
				s.releaseName = h.Metadata.Name
			}
			if s.namespace == "" {
				s.namespace = h.Metadata.Namespace
			}
			if c.SourceRef.Namespace == "" {
				c.SourceRef.Namespace = h.Metadata.Namespace
			}
			if s.source = c.SourceRef.Namespace + "/" + c.SourceRef.Name; c.SourceRef.Kind != "HelmRepository" {
				s.source = c.SourceRef.Kind + ":" + s.source
			}
			k.bySlot[key] = s
			k.slots = append(k.slots, s)
		}
		s.values = append(s.values, o.Spec.Values)
	case group == "kustomize.toolkit.fluxcd.io" && h.Kind == "Kustomization", group == "kustomize.config.k8s.io":
		var o struct {
			Images []imageOverride                  // kustomization.yaml
			Spec   struct{ Images []imageOverride } // the Flux Kustomization
		}
		if err := yaml.Unmarshal(doc, &o); err != nil {
			return err
		}
		for _, im := range append(o.Images, o.Spec.Images...) {
			k.overridden[im.Name] = true
			k.images = append(k.images, found{im.ref(), where})
		}
	case group == "pkg.crossplane.io" && (h.Kind == "Provider" || h.Kind == "Function" || h.Kind == "Configuration"):
		var o struct{ Spec struct{ Package string } }
		err := yaml.Unmarshal(doc, &o)
		k.xpkgs = append(k.xpkgs, found{o.Spec.Package, where})
		return err
	default:
		ims, err := imagesIn(doc)
		for _, im := range ims {
			k.plain = append(k.plain, found{im, where})
		}
		return err
	}
	return nil
}

// catalog are the Blueprints of the catalog, the files scripts/generate-catalog.py reads.
var catalog = []string{"platform/*/blueprint.yaml", "products/*/blueprint.yaml"}

func inCatalog(p string) bool {
	a, _ := path.Match(catalog[0], p)
	b, _ := path.Match(catalog[1], p)
	return a || b
}

// blueprintCharts returns the chart of every Blueprint of the catalog, at
// <REGISTRY_HOST>/<REGISTRY_PATH_CHARTS>/<chart>:<spec.version>; the chart is
// spec.manifests.chart, else metadata.name (as scripts/generate-catalog.py).
func blueprintCharts(tree, host, chartsPath string) ([]found, error) {
	var names []string
	for _, g := range catalog {
		m, err := filepath.Glob(filepath.Join(tree, filepath.FromSlash(g)))
		if err != nil {
			return nil, err
		}
		names = append(names, m...)
	}
	sort.Strings(names)
	var out []found
	for _, file := range names {
		name, _ := filepath.Rel(tree, file)
		name = filepath.ToSlash(name)
		raw, err := os.ReadFile(file) // #nosec G304 -- a file of the extracted source tree
		if err != nil {
			return nil, err
		}
		var bp struct {
			Metadata struct{ Name string }
			Spec     struct {
				Version   string
				Manifests struct{ Chart string }
			}
		}
		if err := yaml.Unmarshal(raw, &bp); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		chart := bp.Spec.Manifests.Chart
		if chart == "" {
			chart = bp.Metadata.Name
		}
		if chart == "" || bp.Spec.Version == "" {
			return nil, fmt.Errorf("%s names no chart or no spec.version", name)
		}
		out = append(out, found{host + "/" + chartsPath + "/" + chart + ":" + bp.Spec.Version, name})
	}
	return out, nil
}
