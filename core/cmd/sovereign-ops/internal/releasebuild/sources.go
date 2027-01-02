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
// its values, one map per value set, the layers and the required targetPaths
// of its valuesFrom, and the renderings with the documents of those layers
// that the kit holds and with the patches of its release (the HelmRelease's
// namespace/name). dependsOn are the releases it waits for; states are its
// values with the switches of the kit's gate turned (capabilities.go), nil
// where it is not behind that gate.
type slot struct {
	where, releaseName, namespace, source string
	release                               string
	chart                                 ref
	values                                []map[string]interface{}
	layers                                []layer
	targets                               []target
	layered                               []layered
	dependsOn                             []string
	states                                *switchStates
}

// found is one reference and where it was read. on are the switches that start
// the image; empty, it belongs to the base.
type found struct {
	value, where string
	on           []string
}

// kitSources is what the kit names: its slots, the images of its plain
// manifests and image overrides, its Crossplane packages, the slots whose
// chart a release cannot list, and the data of its ConfigMaps, per value set
// and per namespace/name, one entry per document.
type kitSources struct {
	slots         []*slot
	images, xpkgs []found
	problems      []string
	layerProblems []string
	repos         map[string]string
	// overridden is the reference an image override gives, by the name it replaces.
	overridden map[string]string
	plain      []found
	// onNodes are the images that DaemonSets of the plain manifests run.
	onNodes    []found
	bySlot     map[string]*slot
	valueSet   int
	configMaps []map[string][]map[string]string
	// packDocs counts the ConfigMaps of each provider pack, by layerKey and
	// pack: a file under clusters/_template/providers/<pack>/ belongs to that
	// pack, which only a Sovereign of that pack applies.
	packDocs map[string]map[string]int
	// patchFiles are the files a kustomization.yaml of the kit names as patches,
	// patches their HelmRelease documents by where; notListed names each release
	// of unlisted that the kit holds.
	patchFiles map[string]bool
	patches    map[string]*patch
	notListed  []string
}

// packOf is the provider pack whose folder holds the kit file name, or "".
func packOf(name string) string {
	rest, ok := strings.CutPrefix(name, kitDir+"/providers/")
	pack, _, inFolder := strings.Cut(rest, "/")
	if !ok || !inFolder {
		return ""
	}
	return pack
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

// nameOf is an image without its tag and digest, as an image override names it.
func nameOf(image string) string {
	name, _, _ := strings.Cut(image, "@")
	if i := strings.LastIndex(name, ":"); i > strings.LastIndex(name, "/") {
		name = name[:i]
	}
	return name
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
// The slots are read with the first set; their values, the images and the
// documents of their layers with every set. The images k3s itself starts, which
// no file of the kit names, are among its images (k3sImages).
func readKit(tree string, sets []map[string]string) (*kitSources, error) {
	if len(sets) == 0 {
		return nil, fmt.Errorf("the kit is read with no value set: no slot, image or layer of it could be judged")
	}
	names, err := files(tree, kitDir, func(n string) bool { return strings.HasSuffix(n, ".yaml") || strings.HasSuffix(n, ".yml") })
	if err != nil || len(names) == 0 {
		return nil, fmt.Errorf("%s holds no YAML file (%v)", kitDir, err)
	}
	patched, err := patchFiles(tree, names)
	if err != nil {
		return nil, err
	}
	k := &kitSources{repos: map[string]string{}, overridden: map[string]string{}, bySlot: map[string]*slot{}, packDocs: map[string]map[string]int{},
		patchFiles: patched, patches: map[string]*patch{}}
	for si, vars := range sets {
		k.valueSet = si
		k.configMaps = append(k.configMaps, map[string][]map[string]string{})
		for _, name := range names {
			b, err := os.ReadFile(filepath.Join(tree, name)) // #nosec G304 -- a file of the extracted source tree
			if err != nil {
				return nil, err
			}
			for di, doc := range splitDocs([]byte(stripCommentLines(string(b)))) {
				if !substitutionDisabled(doc) {
					text, err := substitute(string(doc), vars)
					if err != nil {
						return nil, fmt.Errorf("%s document %d: %w", name, di+1, err)
					}
					doc = []byte(text)
				}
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
		case unlisted[s.where].source != "" && unlisted[s.where].source == s.source:
			k.notListed = append(k.notListed, "not listed: "+s.where+": "+unlisted[s.where].reason)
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
	k.resolveLayers()
	k.resolvePatches()
	k.resolveTargets(sets)
	// An image of a plain manifest whose name an image override names is
	// rewritten by that override, which is listed instead.
	for _, f := range k.plain {
		if k.overridden[nameOf(f.value)] == "" {
			k.images = append(k.images, f)
		}
	}
	for i, f := range k.onNodes {
		if to := k.overridden[nameOf(f.value)]; to != "" {
			k.onNodes[i].value = to
		}
	}
	own, problems, err := k3sImages(tree)
	if err != nil {
		return nil, err
	}
	k.images, k.problems = append(k.images, own...), append(k.problems, problems...)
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
	case group == "helm.toolkit.fluxcd.io" && h.Kind == "HelmRelease" && k.patchFiles[name]:
		return k.readPatch(where, h.Metadata.Namespace+"/"+h.Metadata.Name, doc)
	case group == "helm.toolkit.fluxcd.io" && h.Kind == "HelmRelease":
		var o struct {
			Spec struct {
				ReleaseName, TargetNamespace string
				DependsOn                    []struct{ Name, Namespace string }
				Chart                        struct {
					Spec struct {
						Chart, Version string
						SourceRef      struct{ Kind, Name, Namespace string }
					}
				}
				Values     map[string]interface{}
				ValuesFrom []struct {
					Kind, Name, ValuesKey, TargetPath string
					Optional                          bool
				}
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
			s = &slot{where: where, release: h.Metadata.Namespace + "/" + h.Metadata.Name, releaseName: o.Spec.ReleaseName, namespace: o.Spec.TargetNamespace, chart: ref{Repo: c.Chart, Tag: c.Version}}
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
			for _, d := range o.Spec.DependsOn {
				if d.Namespace == "" {
					d.Namespace = h.Metadata.Namespace
				}
				s.dependsOn = append(s.dependsOn, d.Namespace+"/"+d.Name)
			}
			// A valuesFrom entry names an object of the HelmRelease's own namespace.
			for _, v := range o.Spec.ValuesFrom {
				if v.TargetPath != "" {
					if v.Optional {
						continue
					}
					t, err := parseTarget(v.TargetPath)
					if err != nil {
						k.problems = append(k.problems, where+": "+err.Error())
						continue
					}
					if v.Kind+" "+h.Metadata.Namespace+"/"+v.Name == variablesMap {
						t.variable = v.ValuesKey
					}
					s.targets = append(s.targets, t)
					continue
				}
				if v.ValuesKey == "" {
					v.ValuesKey = "values.yaml"
				}
				s.layers = append(s.layers, layer{v.Kind, h.Metadata.Namespace, v.Name, v.ValuesKey})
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
			k.overridden[im.Name] = im.ref()
			k.images = append(k.images, found{value: im.ref(), where: where})
		}
	case group == "pkg.crossplane.io" && (h.Kind == "Provider" || h.Kind == "Function" || h.Kind == "Configuration"):
		var o struct{ Spec struct{ Package string } }
		err := yaml.Unmarshal(doc, &o)
		k.xpkgs = append(k.xpkgs, found{value: o.Spec.Package, where: where})
		return err
	default:
		// The text values of a ConfigMap: the documents a slot's valuesFrom may read.
		var o struct{ Data map[string]interface{} }
		if h.APIVersion == "v1" && h.Kind == "ConfigMap" && yaml.Unmarshal(doc, &o) == nil {
			data := map[string]string{}
			for key, v := range o.Data {
				if text, ok := v.(string); ok {
					data[key] = text
				}
			}
			key := layerKey(h.Metadata.Namespace, h.Metadata.Name)
			switch pack := packOf(name); {
			case pack == "":
				k.configMaps[k.valueSet][key] = append(k.configMaps[k.valueSet][key], data)
			case k.valueSet == 0:
				if k.packDocs[key] == nil {
					k.packDocs[key] = map[string]int{}
				}
				k.packDocs[key][pack]++
			}
		}
		ims, err := imagesIn(doc)
		for _, im := range ims {
			k.plain = append(k.plain, found{value: im, where: where})
		}
		if err != nil {
			return err
		}
		nodes, err := nodeImages(doc)
		for _, im := range nodes {
			k.onNodes = append(k.onNodes, found{value: im, where: where})
		}
		return err
	}
	return nil
}

// catalog are the Blueprints of the catalog, the files scripts/generate-catalog.py reads.
var catalog = []string{"platform/*/blueprint.yaml", "products/*/blueprint.yaml"}

// ownChart is a Blueprint's own chart folder in spec.manifests.chart.
const ownChart = "./chart"

func inCatalog(p string) bool {
	a, _ := path.Match(catalog[0], p)
	b, _ := path.Match(catalog[1], p)
	return a || b
}

// blueprintCharts returns the chart of every Blueprint of the catalog, at
// <REGISTRY_HOST>/<REGISTRY_PATH_CHARTS>/<chart>:<spec.version>; the chart is
// spec.manifests.chart, else metadata.name (as scripts/generate-catalog.py).
// A Blueprint may name the folder of its chart beside its blueprint.yaml,
// ownChart, instead: blueprint-release.yaml publishes that chart under the
// name in its Chart.yaml, which is the Blueprint's. Any other path stays as
// written, and no registry holds it. The charts of the register follow
// (external.go).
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
	declared := map[string]bool{}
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
		if chart == "" || chart == ownChart {
			chart = bp.Metadata.Name
		}
		if chart == "" || bp.Spec.Version == "" {
			return nil, fmt.Errorf("%s names no chart or no spec.version", name)
		}
		declared[chart], declared[bp.Metadata.Name] = true, true
		out = append(out, found{value: host + "/" + chartsPath + "/" + chart + ":" + bp.Spec.Version, where: name})
	}
	return withExternals(tree, host, chartsPath, out, declared)
}
