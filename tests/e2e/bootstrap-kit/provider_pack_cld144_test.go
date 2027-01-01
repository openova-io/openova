package bootstrapkit

// CLD-144: the overlays of the provider packs and the Flux Kustomization
// provider-pack. The slots of one cloud only are each split in the kit folder:
// the source part <slot>-source.yaml, listed by the kit (slot 50) or by the
// folder sources/ of the pack's overlay (slots 55 to 55f), and the release part
// <slot>.yaml, listed only by the overlay of its pack as
// ../../bootstrap-kit/<slot>.yaml. CLD-175: a pack also holds its
// Compositions (contract C6), each compositions/<name>.yaml with one
// Composition named <contract>-<implementation> as its file, listed by
// compositions/kustomization.yaml, the folder of provider-compositions
// (SOV-643); and an overlay lists the values documents of its pack, each values/<name>.yaml with one ConfigMap named as its
// file in flux-system that a HelmRelease of the kit reads through an optional
// valuesFrom entry (the pack's document for slot 64). The overlays
// are built as kustomize-controller v1.8.5 builds them (fluxcd/pkg/kustomize
// v1.27.2, kustomize api v0.21.1: LoadRestrictionsNone, spec.components
// appended to the folder's kustomization.yaml, one generated for a folder
// without one).

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"testing/fstest"

	"gopkg.in/yaml.v3"
	"sigs.k8s.io/kustomize/api/krusty"
	"sigs.k8s.io/kustomize/api/types"
	"sigs.k8s.io/kustomize/kyaml/filesys"
)

const (
	ppTree      = "clusters/_template"
	ppKit       = ppTree + "/bootstrap-kit"
	ppProviders = ppTree + "/providers"
	ppPack      = ppTree + "/root/base-primary/provider-pack.yaml"
)

var (
	ppSlotFile        = regexp.MustCompile(`^([0-9]+[a-z]?)-[^/]+\.yaml$`)
	ppCompositionFile = regexp.MustCompile(`^([a-z0-9]+(?:-[a-z0-9]+)*)\.yaml$`)
	ppValuesFile      = regexp.MustCompile(`^values/([a-z0-9]+(?:-[a-z0-9]+)*)\.yaml$`)
)

// ppRead reads every file below clusters/_template of the repository.
func ppRead(t *testing.T) fstest.MapFS {
	t.Helper()
	root, out := repoRoot(t), fstest.MapFS{}
	err := filepath.WalkDir(filepath.Join(root, ppTree), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(filepath.Clean(p))
		rel, _ := filepath.Rel(root, p)
		out[filepath.ToSlash(rel)] = &fstest.MapFile{Data: b}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// ppMem is the files of m in a file system in memory, below /repo.
func ppMem(t *testing.T, m fstest.MapFS) filesys.FileSystem {
	t.Helper()
	mem := filesys.MakeFsInMemory()
	for name, f := range m {
		if err := mem.WriteFile("/repo/"+name, f.Data); err != nil {
			t.Fatal(err)
		}
	}
	return mem
}

// ppPackSpec reads the path and the components of provider-pack.yaml.
func ppPackSpec(t *testing.T) (string, []string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(repoRoot(t), filepath.FromSlash(ppPack)))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Spec struct {
			Path       string   `yaml:"path"`
			Components []string `yaml:"components"`
		} `yaml:"spec"`
	}
	if err := yaml.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	return doc.Spec.Path, doc.Spec.Components
}

// ppKeyPath is the path of provider-pack once Flux has substituted the kit
// key PROVIDER_OVERLAY_PATH with value ("" when the key is unset or empty).
func ppKeyPath(t *testing.T, spec, value string) string {
	t.Helper()
	m := regexp.MustCompile(`^\$\{PROVIDER_OVERLAY_PATH:=([^}]+)\}$`).FindStringSubmatch(spec)
	if m == nil {
		t.Fatalf("the path of provider-pack is %q: not ${PROVIDER_OVERLAY_PATH:=<default>}", spec)
	}
	if value == "" {
		return m[1]
	}
	return value
}

// ppFluxBuild builds dir (a path of the repository such as
// ./clusters/_template/providers/hetzner) as kustomize-controller does.
func ppFluxBuild(mem filesys.FileSystem, dir string, components []string, restrict types.LoadRestrictions) ([]map[string]any, error) {
	abs := path.Join("/repo", path.Clean(dir))
	if !mem.IsDir(abs) {
		return nil, fmt.Errorf("kustomization path not found: %s", abs)
	}
	k := path.Join(abs, "kustomization.yaml")
	var text []byte
	if mem.Exists(k) {
		b, err := mem.ReadFile(k)
		if err != nil {
			return nil, err
		}
		text = b
	} else {
		files := ppScan(mem, abs, abs)
		text = []byte("apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n")
		for _, f := range files {
			text = append(text, "  - "+f+"\n"...)
		}
	}
	if len(components) > 0 {
		text = append(text, "\ncomponents:\n"...)
		for _, c := range components {
			text = append(text, "  - "+c+"\n"...)
		}
	}
	if err := mem.WriteFile(k, text); err != nil {
		return nil, err
	}
	opts := krusty.MakeDefaultOptions()
	opts.LoadRestrictions = restrict
	opts.PluginConfig = types.DisabledPluginConfig()
	m, err := krusty.MakeKustomizer(opts).Run(mem, abs)
	if err != nil {
		return nil, err
	}
	out, err := m.AsYaml()
	if err != nil {
		return nil, err
	}
	return ppDocs(out)
}

func ppDocs(b []byte) ([]map[string]any, error) {
	var docs []map[string]any
	dec := yaml.NewDecoder(bytes.NewReader(b))
	for {
		var d map[string]any
		if err := dec.Decode(&d); err != nil {
			if errors.Is(err, io.EOF) {
				return docs, nil
			}
			return nil, err
		}
		if d != nil {
			docs = append(docs, d)
		}
	}
}

func ppGet(d map[string]any, keys ...string) any {
	var cur any = d
	for _, k := range keys {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = m[k]
	}
	return cur
}

// ppSwitched are the releases of an overlay that a commit of the Sovereign
// turns on: the node autoscaler runs only beside a node pool with bounds, and
// the commit that adds the first one writes its key (ADR-0068).
var ppSwitched = map[string]any{"55f-bp-cluster-autoscaler-aws.yaml": "${REGION_NODE_AUTOSCALER:=false}"}

// TestProviderPack_OverlaysBuildAsFlux: each overlay builds with the load
// option and the component of provider-pack into exactly the HelmReleases and
// values documents of its pack; without the load option an overlay that names a
// kit file fails.
func TestProviderPack_OverlaysBuildAsFlux(t *testing.T) {
	tree := ppRead(t)
	_, components := ppPackSpec(t)
	want := map[string][]string{
		"aws":          {"ConfigMap flux-system/provider-values-bp-machine-operations", "ConfigMap flux-system/provider-values-bp-system-upgrade-controller", "HelmRelease flux-system/bp-aws-ebs-csi", "HelmRelease flux-system/bp-cluster-autoscaler-aws", "HelmRepository flux-system/bp-aws-ebs-csi", "HelmRepository flux-system/bp-cluster-autoscaler-aws"},
		"given-server": {"ConfigMap flux-system/provider-values-bp-system-upgrade-controller", "HelmRelease flux-system/lvm-localpv", "HelmRepository flux-system/bp-lvm-localpv"},
		"hetzner":      {"ConfigMap flux-system/provider-values-bp-system-upgrade-controller", "HelmRelease flux-system/bp-cluster-autoscaler-hcloud", "HelmRelease flux-system/bp-hcloud-ccm", "HelmRelease flux-system/bp-hcloud-csi", "HelmRepository flux-system/bp-hcloud-ccm", "HelmRepository flux-system/bp-hcloud-csi"},
		"huawei":       {"ConfigMap flux-system/provider-values-bp-machine-operations", "ConfigMap flux-system/provider-values-bp-system-upgrade-controller", "HelmRelease flux-system/bp-huawei-cloud-controller", "HelmRelease flux-system/bp-huawei-evs-csi", "HelmRepository flux-system/bp-huawei-cloud-controller", "HelmRepository flux-system/bp-huawei-evs-csi"},
		"local":        {"ConfigMap flux-system/provider-values-bp-machine-operations", "ConfigMap flux-system/provider-values-vm-migration"},
	}
	for pack, ids := range want {
		docs, err := ppFluxBuild(ppMem(t, tree), "./"+ppProviders+"/"+pack, components, types.LoadRestrictionsNone)
		if err != nil {
			t.Errorf("%s: %v", pack, err)
			continue
		}
		var got []string
		for _, d := range docs {
			got = append(got, fmt.Sprintf("%v %v/%v", d["kind"], ppGet(d, "metadata", "namespace"), ppGet(d, "metadata", "name")))
		}
		sort.Strings(got)
		if strings.Join(got, "|") != strings.Join(ids, "|") {
			t.Errorf("%s builds %v; want %v", pack, got, ids)
		}
		if !strings.Contains(strings.Join(ids, "|"), "HelmRelease ") {
			continue
		}
		if _, err := ppFluxBuild(ppMem(t, tree), "./"+ppProviders+"/"+pack, components, types.LoadRestrictionsRootOnly); err == nil || !strings.Contains(err.Error(), "is not in or below") {
			t.Errorf("%s with the default load restriction: %v; want the build refused", pack, err)
		}
	}
}

// TestProviderPack_FailsClosed: the path provider-pack takes from the kit key
// builds nothing unless it names an overlay. An empty key names the folder
// of its default, which does not exist; a path that is not an overlay has no
// component overlay-check, or is that component. The parent of the overlays
// fails before the component is read: several packs hold the ConfigMap
// provider-values-bp-system-upgrade-controller.
func TestProviderPack_FailsClosed(t *testing.T) {
	tree := ppRead(t)
	spec, components := ppPackSpec(t)
	cases := map[string]struct{ value, want string }{
		"the key empty or unset":      {"", "PROVIDER_OVERLAY_PATH-is-empty"},
		"the kit":                     {"./" + ppKit, "overlay-check"},
		"the parent of the overlays":  {"./" + ppProviders, "already registered id: ConfigMap.v1.[noGrp]/provider-values-bp-system-upgrade-controller"},
		"a root folder of an overlay": {"./" + ppProviders + "/hetzner/root/primary", "overlay-check"},
		"the kit of the local pack":   {"./" + ppProviders + "/local/kit", "overlay-check"},
		"the mark of an overlay":      {"./" + ppProviders + "/hetzner/overlay-check", "overlay-check"},
		"a pack that does not exist":  {"./" + ppProviders + "/nowhere", "not found"},
	}
	for name, c := range cases {
		docs, err := ppFluxBuild(ppMem(t, tree), ppKeyPath(t, spec, c.value), components, types.LoadRestrictionsNone)
		if err == nil || !strings.Contains(err.Error(), c.want) || len(docs) != 0 {
			t.Errorf("%s: %d objects, err %v; want no object and an error naming %q", name, len(docs), err, c.want)
		}
	}
	for _, pack := range []string{"given-server", "hetzner", "huawei", "local"} {
		if _, err := ppFluxBuild(ppMem(t, tree), ppKeyPath(t, spec, "./"+ppProviders+"/"+pack), components, types.LoadRestrictionsNone); err != nil {
			t.Errorf("the overlay %s: %v", pack, err)
		}
	}
}

// ppReadDocs reads the YAML documents of a file of fsys.
func ppReadDocs(fsys fs.FS, name string) ([]map[string]any, error) {
	b, err := fs.ReadFile(fsys, name)
	if err != nil {
		return nil, err
	}
	return ppDocs(b)
}

// ppList returns the resources of the kustomization.yaml of dir, and its
// top-level fields.
func ppList(fsys fs.FS, dir string) ([]string, []string, error) {
	docs, err := ppReadDocs(fsys, dir+"/kustomization.yaml")
	if err != nil {
		return nil, nil, err
	}
	if len(docs) != 1 {
		return nil, nil, fmt.Errorf("%s/kustomization.yaml holds %d documents", dir, len(docs))
	}
	var fields, list []string
	for k := range docs[0] {
		fields = append(fields, k)
	}
	sort.Strings(fields)
	res, _ := docs[0]["resources"].([]any)
	for _, r := range res {
		list = append(list, fmt.Sprint(r))
	}
	return list, fields, nil
}

// ppOverlayProblems holds the rules of the overlays on a repository tree.
func ppOverlayProblems(fsys fs.FS) []string {
	var problems []string
	bad := func(format string, a ...any) { problems = append(problems, fmt.Sprintf(format, a...)) }
	kitList, _, err := ppList(fsys, ppKit)
	if err != nil {
		return []string{err.Error()}
	}
	inKit := map[string]bool{}
	for _, f := range kitList {
		inKit[f] = true
	}
	listedBy := map[string][]string{}
	packs, _ := fs.Glob(fsys, ppProviders+"/*/kustomization.yaml")
	for _, k := range packs {
		dir := path.Dir(k)
		pack := path.Base(dir)
		list, fields, err := ppList(fsys, dir)
		if err != nil {
			bad("%v", err)
			continue
		}
		if strings.Join(fields, ",") != "apiVersion,kind,resources" {
			bad("the overlay %s has the fields %v: an overlay lists resources and nothing else", pack, fields)
		}
		mark, err := ppReadDocs(fsys, dir+"/overlay-check/kustomization.yaml")
		if err != nil || len(mark) != 1 || mark[0]["kind"] != "Component" || len(mark[0]) != 3 || fmt.Sprint(mark[0]["resources"]) != "[]" {
			bad("the overlay %s holds no overlay-check/kustomization.yaml that is a Component adding nothing (%v)", pack, err)
		}
		listed := map[string]int{}
		inOverlay := map[string]bool{}
		for _, e := range list {
			inOverlay[strings.TrimPrefix(e, "../../bootstrap-kit/")] = true
		}
		// sources/ lists the source parts of the slots that only this pack
		// runs and that the kit does not list (the slots 55 to 55f),
		// so no other cloud's render holds them and every bootstrap-kit
		// entry of the overlay stays a release part.
		var sources []string
		if inOverlay["sources"] {
			srcList, srcFields, err := ppList(fsys, dir+"/sources")
			if err != nil {
				bad("%v", err)
			} else if strings.Join(srcFields, ",") != "apiVersion,kind,resources" {
				bad("the overlay %s has sources/ with the fields %v: it lists resources and nothing else", pack, srcFields)
			}
			for _, e := range srcList {
				file := strings.TrimPrefix(e, "../../../bootstrap-kit/")
				if file == e || strings.Contains(file, "/") || !ppSlotFile.MatchString(file) || !strings.HasSuffix(file, "-source.yaml") {
					bad("the overlay %s lists %q in sources: an entry of sources is the source part of a slot file, ../../../bootstrap-kit/<slot>-source.yaml", pack, e)
					continue
				}
				inOverlay[file] = true
				sources = append(sources, file)
			}
		}
		// variables/ is applied in front of the kit; it may list a slot of the
		// pack that the kit itself needs, with both its parts.
		front, _, err := ppList(fsys, dir+"/variables")
		if err != nil {
			bad("%v", err)
		}
		var frontReleases []string
		for _, e := range front {
			file, slot := strings.CutPrefix(e, "../../../bootstrap-kit/")
			if !slot {
				continue
			}
			inOverlay[file] = true
			if strings.HasSuffix(file, "-source.yaml") {
				sources = append(sources, file)
			} else {
				frontReleases = append(frontReleases, file)
			}
		}
		for _, file := range frontReleases {
			listedBy[file] = append(listedBy[file], pack)
			problems = append(problems, ppReleasePart(fsys, pack, file, inKit, inOverlay)...)
		}
		for _, file := range sources {
			listedBy[file] = append(listedBy[file], pack)
			if inKit[file] {
				bad("%s %s: the kit lists it too", pack, file)
			}
			if !inOverlay[strings.TrimSuffix(file, "-source.yaml")+".yaml"] {
				bad("%s %s: the overlay does not list its release part", pack, file)
			}
		}
		for _, e := range list {
			if e == "sources" {
				continue
			}
			if m := ppValuesFile.FindStringSubmatch(e); m != nil {
				listed[e]++
				problems = append(problems, ppValues(fsys, pack, dir+"/"+e, m[1])...)
				continue
			}
			file := strings.TrimPrefix(e, "../../bootstrap-kit/")
			if file == e || strings.Contains(file, "/") || !ppSlotFile.MatchString(file) || strings.HasSuffix(file, "-source.yaml") {
				bad("the overlay %s lists %q: an entry is the release part of a slot file, ../../bootstrap-kit/<slot>.yaml, or a values document of the pack, values/<name>.yaml, or sources, the folder of the source parts of releases the overlay lists (a Composition is listed by compositions/kustomization.yaml: its kind is not there at first boot)", pack, e)
				continue
			}
			listedBy[file] = append(listedBy[file], pack)
			problems = append(problems, ppReleasePart(fsys, pack, file, inKit, inOverlay)...)
		}
		// compositions/ is the folder of the Kustomization provider-compositions.
		comps, compFields, err := ppList(fsys, dir+"/compositions")
		if err != nil {
			bad("%v", err)
		} else if strings.Join(compFields, ",") != "apiVersion,kind,resources" {
			bad("the pack %s has compositions/ with the fields %v: it lists resources and nothing else", pack, compFields)
		}
		for _, e := range comps {
			m := ppCompositionFile.FindStringSubmatch(e)
			if m == nil {
				bad("the pack %s lists %q in compositions: an entry is a Composition of the pack, <contract>-<implementation>.yaml", pack, e)
				continue
			}
			listed["compositions/"+e]++
			problems = append(problems, ppComposition(fsys, pack, dir+"/compositions/"+e, m[1])...)
		}
		for _, sub := range []string{"compositions", "values"} {
			files, _ := fs.ReadDir(fsys, dir+"/"+sub)
			for _, f := range files {
				if sub == "compositions" && f.Name() == "kustomization.yaml" {
					continue
				}
				if e := sub + "/" + f.Name(); listed[e] != 1 {
					bad("the overlay %s lists %s %d times: each file of %s/ is listed once", pack, e, listed[e], sub)
				}
			}
		}
	}
	files, _ := fs.Glob(fsys, ppKit+"/*.yaml")
	for _, f := range files {
		name := path.Base(f)
		if !ppSlotFile.MatchString(name) {
			continue
		}
		docs, err := ppReadDocs(fsys, f)
		if err != nil {
			bad("%s: %v", f, err)
			continue
		}
		releases := 0
		for _, d := range docs {
			if d["kind"] == "HelmRelease" || d["kind"] == "Kustomization" {
				releases++
			}
		}
		if strings.HasSuffix(name, "-source.yaml") {
			if releases > 0 {
				bad("%s holds a release: a source part holds the chart source of its slot only", name)
			}
			if _, err := fs.Stat(fsys, ppKit+"/"+strings.TrimSuffix(name, "-source.yaml")+".yaml"); err != nil {
				bad("%s is the source part of no slot file", name)
			}
			if n := len(listedBy[name]); inKit[name] || n > 0 {
				if inKit[name] {
					n++
				}
				if n != 1 {
					bad("%s is listed %d times (the kit's list %t, overlays %v): a source part is listed by the kit or by the one overlay that lists its release", name, n, inKit[name], listedBy[name])
				}
			}
			continue
		}
		n := len(listedBy[name])
		if inKit[name] {
			n++
		}
		if releases > 0 && n != 1 {
			bad("%s is listed %d times (the kit's list %t, overlays %v): a slot file is listed by the kit or by exactly one overlay", name, n, inKit[name], listedBy[name])
		}
	}
	sort.Strings(problems)
	return problems
}

// ppComposition holds the rules of one Composition of the pack
// (contract C6): the file is one Composition of a compose.openova.io type in
// Pipeline mode, named as the file, whose labels compose.openova.io/contract
// and compose.openova.io/implementation make that name.
func ppComposition(fsys fs.FS, pack, file, stem string) []string {
	var problems []string
	bad := func(format string, a ...any) {
		problems = append(problems, fmt.Sprintf(pack+" "+file+": "+format, a...))
	}
	docs, err := ppReadDocs(fsys, file)
	if err != nil || len(docs) != 1 || docs[0]["apiVersion"] != "apiextensions.crossplane.io/v1" || docs[0]["kind"] != "Composition" {
		bad("a Composition file holds one apiextensions.crossplane.io/v1 Composition and nothing else (%d documents, %v)", len(docs), err)
		return problems
	}
	c := docs[0]
	if name := ppGet(c, "metadata", "name"); name != stem {
		bad("the Composition is named %v: a Composition is named as its file, %s", name, stem)
	}
	contract, _ := ppGet(c, "metadata", "labels", "compose.openova.io/contract").(string)
	impl, _ := ppGet(c, "metadata", "labels", "compose.openova.io/implementation").(string)
	if contract == "" || impl == "" || contract+"-"+impl != stem {
		bad("the labels compose.openova.io/contract %q and compose.openova.io/implementation %q do not make the name %s", contract, impl, stem)
	}
	if api, _ := ppGet(c, "spec", "compositeTypeRef", "apiVersion").(string); !strings.HasPrefix(api, "compose.openova.io/") {
		bad("spec.compositeTypeRef.apiVersion is %q: a Composition of a pack composes a compose.openova.io type", api)
	}
	if mode := ppGet(c, "spec", "mode"); mode != "Pipeline" {
		bad("spec.mode is %v: a Composition of a pack runs in mode Pipeline", mode)
	}
	return problems
}

// ppOutsideKit is the values documents of the packs that the release of a
// Blueprint outside the kit reads, by that Blueprint. The sovereign-admin
// installs the Blueprint, and its own release reads the document through an
// optional valuesFrom entry. While the kit installs no release of the
// Blueprint, no release of the kit reads the document.
var ppOutsideKit = map[string]string{
	"provider-values-vm-migration": "bp-vm-migration",
}

// ppValues holds the rules of one values entry of the overlay pack: the file
// is one v1 ConfigMap named as the file in flux-system, and a HelmRelease of
// the kit in flux-system reads it through a valuesFrom entry that is optional,
// so a pack that writes no such document leaves the release as it is. A
// document of ppOutsideKit is read by its Blueprint instead, unless the kit
// installs a release of that Blueprint.
func ppValues(fsys fs.FS, pack, file, stem string) []string {
	var problems []string
	bad := func(format string, a ...any) {
		problems = append(problems, fmt.Sprintf(pack+" "+file+": "+format, a...))
	}
	docs, err := ppReadDocs(fsys, file)
	if err != nil || len(docs) != 1 || docs[0]["apiVersion"] != "v1" || docs[0]["kind"] != "ConfigMap" {
		bad("a values file holds one v1 ConfigMap and nothing else (%d documents, %v)", len(docs), err)
		return problems
	}
	ns, name := ppGet(docs[0], "metadata", "namespace"), ppGet(docs[0], "metadata", "name")
	if ns != "flux-system" || name != stem {
		bad("the ConfigMap is %v/%v: a values document is named as its file in flux-system, flux-system/%s", ns, name, stem)
	}
	blueprint, installed := ppOutsideKit[stem], false
	files, _ := fs.Glob(fsys, ppKit+"/*.yaml")
	for _, f := range files {
		kitDocs, _ := ppReadDocs(fsys, f)
		for _, d := range kitDocs {
			if d["kind"] != "HelmRelease" || ppGet(d, "metadata", "namespace") != "flux-system" {
				continue
			}
			installed = installed || (blueprint != "" && ppGet(d, "metadata", "name") == blueprint)
			from, _ := ppGet(d, "spec", "valuesFrom").([]any)
			for _, e := range from {
				v, _ := e.(map[string]any)
				if v["kind"] == "ConfigMap" && v["name"] == stem && v["optional"] == true {
					return problems
				}
			}
		}
	}
	if blueprint != "" && !installed {
		return problems
	}
	bad("no HelmRelease of the kit reads the ConfigMap %s through an optional valuesFrom entry: a values document of a pack is read by a release of the kit", stem)
	return problems
}

// ppReleasePart holds the rules of one release part of the overlay pack. No
// release part carries the annotation kustomize.toolkit.fluxcd.io/prune
// (CLD-147): every region applies its overlay since the migration of CLD-145,
// so Flux removes a release when its overlay stops listing it.
func ppReleasePart(fsys fs.FS, pack, file string, inKit, inOverlay map[string]bool) []string {
	var problems []string
	bad := func(format string, a ...any) {
		problems = append(problems, fmt.Sprintf(pack+" "+file+": "+format, a...))
	}
	if inKit[file] {
		bad("the kit lists it too")
	}
	docs, err := ppReadDocs(fsys, ppKit+"/"+file)
	if err != nil || len(docs) != 1 || docs[0]["kind"] != "HelmRelease" {
		bad("a release part is one HelmRelease and nothing else (%d documents, %v)", len(docs), err)
		return problems
	}
	hr := docs[0]
	slot := ppSlotFile.FindStringSubmatch(file)[1]
	if ppGet(hr, "metadata", "labels", "catalyst.openova.io/slot") != slot || ppGet(hr, "metadata", "labels", "catalyst.openova.io/ring") != "provider" {
		bad("the labels slot %q and ring provider are not kept", slot)
	}
	annotations, _ := ppGet(hr, "metadata", "annotations").(map[string]any)
	if prune, set := annotations["kustomize.toolkit.fluxcd.io/prune"]; set {
		bad("the annotation kustomize.toolkit.fluxcd.io/prune is %v: Flux removes a release of an overlay when its overlay stops listing it", prune)
	}
	if spec, _ := hr["spec"].(map[string]any); spec != nil {
		if s, ok := spec["suspend"]; ok {
			bad("spec.suspend is %v: a release of an overlay is always on", s)
		}
	}
	for _, key := range []string{"enabled", "defaultStorageClass"} {
		values, _ := ppGet(hr, "spec", "values").(map[string]any)
		if v, ok := values[key]; ok && v != true && (key != "enabled" || v != ppSwitched[file]) {
			bad("spec.values.%s is %v: a release of an overlay is always on", key, v)
		}
	}
	source := strings.TrimSuffix(file, ".yaml") + "-source.yaml"
	if !inKit[source] && !inOverlay[source] {
		bad("the kit does not list its source part %s, nor does the overlay", source)
	}
	repo := fmt.Sprint(ppGet(hr, "spec", "chart", "spec", "sourceRef", "name"))
	found := false
	if src, err := ppReadDocs(fsys, ppKit+"/"+source); err == nil {
		for _, d := range src {
			found = found || (d["kind"] == "HelmRepository" && ppGet(d, "metadata", "name") == repo)
		}
	}
	if !found {
		bad("its source part %s holds no HelmRepository %s", source, repo)
	}
	return problems
}

// TestProviderPack_OverlayRules: the overlays of this repository keep every
// rule, the values documents of the packs included; the moved drivers are on
// by value; and each rule fails on a tree changed the wrong way.
func TestProviderPack_OverlayRules(t *testing.T) {
	tree := ppRead(t)
	if p := ppOverlayProblems(tree); len(p) != 0 {
		t.Errorf("the overlays of this repository: %q", p)
	}
	for _, f := range []string{"55a-bp-hcloud-csi.yaml", "55b-bp-huawei-evs-csi.yaml", "55d-bp-aws-ebs-csi.yaml", "55f-bp-lvm-localpv.yaml"} {
		docs, err := ppReadDocs(tree, ppKit+"/"+f)
		if err != nil || len(docs) != 1 {
			t.Fatalf("%s: %v", f, err)
		}
		values, _ := ppGet(docs[0], "spec", "values").(map[string]any)
		if values["enabled"] != true || values["defaultStorageClass"] != true {
			t.Errorf("%s: enabled %v, defaultStorageClass %v; want the storage driver on and the default class", f, values["enabled"], values["defaultStorageClass"])
		}
	}
	edit := func(file, from, to string) func(fstest.MapFS) {
		return func(m fstest.MapFS) {
			m[file] = &fstest.MapFile{Data: []byte(strings.Replace(string(m[file].Data), from, to, 1))}
		}
	}
	hz, hw := ppProviders+"/hetzner/kustomization.yaml", ppProviders+"/huawei/kustomization.yaml"
	aws, awsSrc := ppProviders+"/aws/kustomization.yaml", ppProviders+"/aws/sources/kustomization.yaml"
	hwc, lc := ppProviders+"/huawei/compositions/nodepool-native.yaml", ppProviders+"/local/compositions/nodepool-native.yaml"
	hwv, lv := ppProviders+"/huawei/values/provider-values-bp-machine-operations.yaml", ppProviders+"/local/values/provider-values-bp-machine-operations.yaml"
	hwl, lcl := ppProviders+"/huawei/compositions/kustomization.yaml", ppProviders+"/local/compositions/kustomization.yaml"
	reader := ppKit + "/64-bp-machine-operations.yaml"
	cases := map[string]struct {
		change func(fstest.MapFS)
		want   string
	}{
		"an extra entry the kit lists":            {edit(hz, "resources:\n", "resources:\n  - ../../bootstrap-kit/01-cilium.yaml\n"), "01-cilium.yaml: the kit lists it too"},
		"an extra entry of a root":                {edit(hz, "resources:\n", "resources:\n  - root/primary\n"), `lists "root/primary"`},
		"an extra entry of the kit":               {edit(hz, "resources:\n", "resources:\n  - ../../bootstrap-kit\n"), `lists "../../bootstrap-kit"`},
		"a source part the kit lists too":         {edit(hw, "resources:\n", "resources:\n  - ../../bootstrap-kit/50-cluster-autoscaler-source.yaml\n"), `lists "../../bootstrap-kit/50-cluster-autoscaler-source.yaml": an entry is the release part of a slot file`},
		"a source part beside the releases":       {edit(aws, "  - sources\n", "  - ../../bootstrap-kit/55d-bp-aws-ebs-csi-source.yaml\n"), `lists "../../bootstrap-kit/55d-bp-aws-ebs-csi-source.yaml": an entry is the release part of a slot file`},
		"a source part without its release":       {edit(aws, "  - ../../bootstrap-kit/55d-bp-aws-ebs-csi.yaml\n", ""), "aws 55d-bp-aws-ebs-csi-source.yaml: the overlay does not list its release part"},
		"an overlay source part not listed":       {edit(awsSrc, "  - ../../../bootstrap-kit/55d-bp-aws-ebs-csi-source.yaml\n", ""), "the kit does not list its source part 55d-bp-aws-ebs-csi-source.yaml, nor does the overlay"},
		"a release part in sources":               {edit(awsSrc, "resources:\n", "resources:\n  - ../../../bootstrap-kit/55e-bp-aws-cloud-controller.yaml\n"), `lists "../../../bootstrap-kit/55e-bp-aws-cloud-controller.yaml" in sources`},
		"a source part in sources the kit lists":  {edit(awsSrc, "resources:\n", "resources:\n  - ../../../bootstrap-kit/50-cluster-autoscaler-source.yaml\n"), "aws 50-cluster-autoscaler-source.yaml: the kit lists it too"},
		"a field beside resources":                {edit(hz, "resources:\n", "namePrefix: x-\nresources:\n"), "an overlay lists resources and nothing else"},
		"a release listed nowhere":                {edit(hw, "  - ../../bootstrap-kit/55b-bp-huawei-evs-csi.yaml\n", ""), "55b-bp-huawei-evs-csi.yaml is listed 0 times"},
		"a release listed twice":                  {edit(hw, "resources:\n", "resources:\n  - ../../bootstrap-kit/55a-bp-hcloud-csi.yaml\n"), "55a-bp-hcloud-csi.yaml is listed 2 times"},
		"a release the kit lists too":             {edit(ppKit+"/kustomization.yaml", "  - 50-cluster-autoscaler-source.yaml\n", "  - 50-cluster-autoscaler-source.yaml\n  - 55a-bp-hcloud-csi.yaml\n"), "55a-bp-hcloud-csi.yaml: the kit lists it too"},
		"a suspended release":                     {edit(ppKit+"/55-bp-hcloud-ccm.yaml", "  interval: 15m\n", "  suspend: ${HCLOUD_HR_SUSPEND:=false}\n  interval: 15m\n"), "spec.suspend is ${HCLOUD_HR_SUSPEND:=false}"},
		"a driver turned off":                     {edit(ppKit+"/55a-bp-hcloud-csi.yaml", "    enabled: true\n", "    enabled: false\n"), "spec.values.enabled is false"},
		"a prune annotation on a moved release":   {edit(ppKit+"/50-cluster-autoscaler.yaml", "  labels:\n", "  annotations:\n    kustomize.toolkit.fluxcd.io/prune: disabled\n  labels:\n"), "50-cluster-autoscaler.yaml: the annotation kustomize.toolkit.fluxcd.io/prune is disabled: Flux removes a release of an overlay when its overlay stops listing it"},
		"a prune annotation of another value":     {edit(ppKit+"/55-bp-hcloud-ccm.yaml", "  labels:\n", "  annotations:\n    kustomize.toolkit.fluxcd.io/prune: enabled\n  labels:\n"), "55-bp-hcloud-ccm.yaml: the annotation kustomize.toolkit.fluxcd.io/prune is enabled"},
		"a prune annotation the kit never needed": {edit(ppKit+"/55c-bp-huawei-cloud-controller.yaml", "  labels:\n", "  annotations:\n    kustomize.toolkit.fluxcd.io/prune: disabled\n  labels:\n"), "55c-bp-huawei-cloud-controller.yaml: the annotation kustomize.toolkit.fluxcd.io/prune is disabled"},
		"the ring label lost":                     {edit(ppKit+"/55b-bp-huawei-evs-csi.yaml", "    catalyst.openova.io/ring: provider\n", ""), "ring provider are not kept"},
		"a source part not listed":                {edit(ppKit+"/kustomization.yaml", "  - 50-cluster-autoscaler-source.yaml\n", ""), "the kit does not list its source part 50-cluster-autoscaler-source.yaml"},
		"a release in a source part":              {edit(ppKit+"/50-cluster-autoscaler-source.yaml", "kind: HelmRepository\n", "kind: HelmRelease\n"), "holds a release"},
		"an overlay without its mark":             {func(m fstest.MapFS) { delete(m, ppProviders+"/local/overlay-check/kustomization.yaml") }, "the overlay local holds no overlay-check"},
		"a Composition not listed":                {edit(hwl, "  - nodepool-native.yaml\n", ""), "lists compositions/nodepool-native.yaml 0 times"},
		"a Composition listed twice":              {edit(lcl, "resources:\n", "resources:\n  - nodepool-native.yaml\n"), "lists compositions/nodepool-native.yaml 2 times"},
		"a Composition in a sub-folder":           {edit(hwl, "  - nodepool-native.yaml\n", "  - x/nodepool-native.yaml\n"), `lists "x/nodepool-native.yaml" in compositions: an entry is a Composition of the pack`},
		"a Composition beside the releases":       {edit(hw, "resources:\n", "resources:\n  - compositions/nodepool-native.yaml\n"), `lists "compositions/nodepool-native.yaml": an entry is the release part of a slot file`},
		"the Compositions beside the releases":    {edit(hw, "resources:\n", "resources:\n  - compositions\n"), `lists "compositions": an entry is the release part of a slot file`},
		"a field in the list of Compositions":     {edit(lcl, "resources:\n", "namePrefix: x-\nresources:\n"), "the pack local has compositions/ with the fields"},
		"a pack without a list of Compositions":   {func(m fstest.MapFS) { delete(m, hwl) }, "huawei/compositions/kustomization.yaml"},
		"a Composition named otherwise":           {edit(hwc, "  name: nodepool-native\n", "  name: nodepool-huawei\n"), "the Composition is named nodepool-huawei: a Composition is named as its file, nodepool-native"},
		"a Composition without implementation":    {edit(lc, "    compose.openova.io/implementation: native\n", ""), `compose.openova.io/implementation "" do not make the name nodepool-native`},
		"a Composition of another implementation": {edit(hwc, "    compose.openova.io/implementation: native\n", "    compose.openova.io/implementation: managed\n"), `implementation "managed" do not make the name nodepool-native`},
		"a Composition of a foreign type":         {edit(hwc, "    apiVersion: compose.openova.io/v1alpha1\n", "    apiVersion: example.org/v1alpha1\n"), `spec.compositeTypeRef.apiVersion is "example.org/v1alpha1"`},
		"a Composition without a pipeline":        {edit(lc, "  mode: Pipeline\n", "  mode: Resources\n"), "spec.mode is Resources: a Composition of a pack runs in mode Pipeline"},
		"a second document beside it":             {edit(hwc, "apiVersion: apiextensions.crossplane.io/v1\n", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\n---\napiVersion: apiextensions.crossplane.io/v1\n"), "a Composition file holds one apiextensions.crossplane.io/v1 Composition and nothing else (2 documents"},
		"a values document named otherwise":       {edit(hwv, "  name: provider-values-bp-machine-operations\n", "  name: provider-values-other\n"), "the ConfigMap is flux-system/provider-values-other: a values document is named as its file in flux-system, flux-system/provider-values-bp-machine-operations"},
		"a values document in another namespace":  {edit(lv, "  namespace: flux-system\n", "  namespace: default\n"), "local " + lv + ": the ConfigMap is default/provider-values-bp-machine-operations"},
		"a values document not listed":            {edit(hw, "  - values/provider-values-bp-machine-operations.yaml\n", ""), "the overlay huawei lists values/provider-values-bp-machine-operations.yaml 0 times: each file of values/ is listed once"},
		"a values document listed twice":          {edit(ppProviders+"/local/kustomization.yaml", "resources:\n", "resources:\n  - values/provider-values-bp-machine-operations.yaml\n"), "the overlay local lists values/provider-values-bp-machine-operations.yaml 2 times"},
		"a values document in a sub-folder":       {edit(hw, "  - values/provider-values-bp-machine-operations.yaml\n", "  - values/x/provider-values-bp-machine-operations.yaml\n"), `lists "values/x/provider-values-bp-machine-operations.yaml": an entry is the release part of a slot file, ../../bootstrap-kit/<slot>.yaml, or a values document of the pack, values/<name>.yaml`},
		"a values document read by no release":    {edit(reader, "    - kind: ConfigMap\n      name: provider-values-bp-machine-operations\n", "    - kind: ConfigMap\n      name: provider-values-other\n"), "huawei " + hwv + ": no HelmRelease of the kit reads the ConfigMap provider-values-bp-machine-operations through an optional valuesFrom entry"},
		"a values document read without optional": {edit(reader, "      valuesKey: values.yaml\n      optional: true\n", "      valuesKey: values.yaml\n      optional: false\n"), "local " + lv + ": no HelmRelease of the kit reads the ConfigMap provider-values-bp-machine-operations through an optional valuesFrom entry"},
		"a Blueprint's document the kit installs": {edit(reader, "  name: bp-machine-operations\n  namespace: flux-system\n", "  name: bp-vm-migration\n  namespace: flux-system\n"), "local " + ppProviders + "/local/values/provider-values-vm-migration.yaml: no HelmRelease of the kit reads the ConfigMap provider-values-vm-migration through an optional valuesFrom entry"},
		"a values document beside a second one":   {edit(hwv, "apiVersion: v1\n", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\n---\napiVersion: v1\n"), "a values file holds one v1 ConfigMap and nothing else (2 documents"},
	}
	for name, c := range cases {
		changed := fstest.MapFS{}
		for k, v := range tree {
			changed[k] = v
		}
		c.change(changed)
		if p := ppOverlayProblems(changed); !strings.Contains(strings.Join(p, "\n"), c.want) {
			t.Errorf("%s: problems %q; want one naming %q", name, p, c.want)
		}
	}
}

// ppLandingFixed is the block landing of the local pack's document for
// bp-vm-migration without the two values it takes from the pack's Composition
// virtualmachine-native (MIG-124).
var ppLandingFixed = map[string]any{
	"enabled":           true,
	"volumeMode":        "Filesystem",
	"maxDisksPerWorker": 4,
	"firmware":          []any{"bios"},
	"fixedAddress":      false,
	"securityGroupIds":  []any{},
	"rehearsalSubnetId": "",
}

// ppLanding holds the rules of the local pack's document
// provider-values-vm-migration: its values are the block landing and nothing
// else; landing is ppLandingFixed with moduleSource and varFiles, the module
// and the varFiles of the workspace of the Composition virtualmachine-native;
// the document's Blueprint (ppOutsideKit) is a Blueprint of the repository
// whose chart/values.yaml declares every key of landing.
func ppLanding(fsys fs.FS) []string {
	var problems []string
	bad := func(format string, a ...any) { problems = append(problems, fmt.Sprintf(format, a...)) }
	stem := "provider-values-vm-migration"
	var values map[string]any
	docs, err := ppReadDocs(fsys, ppProviders+"/local/values/"+stem+".yaml")
	if err == nil && len(docs) == 1 {
		text, _ := ppGet(docs[0], "data", "values.yaml").(string)
		err = yaml.Unmarshal([]byte(text), &values)
	}
	landing, _ := values["landing"].(map[string]any)
	if err != nil || len(values) != 1 || landing == nil {
		return append(problems, fmt.Sprintf("the values of %s are not the block landing alone (%d keys, %v)", stem, len(values), err))
	}
	want := maps.Clone(ppLandingFixed)
	comp, _ := ppReadDocs(fsys, ppProviders+"/local/compositions/virtualmachine-native.yaml")
	for _, c := range comp {
		steps, _ := ppGet(c, "spec", "pipeline").([]any)
		for _, s := range steps {
			step, _ := s.(map[string]any)
			if w := ppNamed(ppGet(step, "input", "resources"), "workspace"); w != nil {
				want["moduleSource"], want["varFiles"] = ppGet(w, "base", "spec", "forProvider", "module"), ppGet(w, "base", "spec", "forProvider", "varFiles")
			}
		}
	}
	union := maps.Clone(want)
	maps.Copy(union, landing)
	sorted := slices.Sorted(maps.Keys(union))
	for _, k := range sorted {
		if !reflect.DeepEqual(landing[k], want[k]) {
			bad("landing.%s is %v; want %v", k, landing[k], want[k])
		}
	}
	blueprint, chart := ppOutsideKit[stem], ""
	for _, dir := range []string{"products", "platform"} {
		files, _ := fs.Glob(fsys, dir+"/*/blueprint.yaml")
		for _, f := range files {
			if d, err := ppReadDocs(fsys, f); err == nil && len(d) == 1 && d[0]["kind"] == "Blueprint" && ppGet(d[0], "metadata", "name") == blueprint {
				chart = path.Dir(f) + "/chart/values.yaml"
			}
		}
	}
	chartDocs, err := ppReadDocs(fsys, chart)
	if chart == "" || err != nil || len(chartDocs) != 1 {
		return append(problems, fmt.Sprintf("no Blueprint %s of the repository has a chart/values.yaml (%v): the document of %s is read by a Blueprint of the repository", blueprint, err, stem))
	}
	declared, _ := ppGet(chartDocs[0], "landing").(map[string]any)
	for _, k := range sorted {
		if _, ok := declared[k]; !ok {
			bad("the chart of %s declares no landing.%s", blueprint, k)
		}
	}
	return problems
}

// TestProviderPack_LocalLanding: the local pack's landing values keep every
// rule of ppLanding, and each rule fails on a tree changed the wrong way.
func TestProviderPack_LocalLanding(t *testing.T) {
	tree, root := ppRead(t), repoRoot(t)
	for _, glob := range []string{"products/*/blueprint.yaml", "platform/*/blueprint.yaml", "products/*/chart/values.yaml", "platform/*/chart/values.yaml"} {
		files, _ := filepath.Glob(filepath.Join(root, filepath.FromSlash(glob)))
		for _, f := range files {
			b, err := os.ReadFile(filepath.Clean(f))
			if err != nil {
				t.Fatal(err)
			}
			rel, _ := filepath.Rel(root, f)
			tree[filepath.ToSlash(rel)] = &fstest.MapFile{Data: b}
		}
	}
	if p := ppLanding(tree); len(p) != 0 {
		t.Errorf("the landing values of the local pack: %q", p)
	}
	edit := func(file, from, to string) func(fstest.MapFS) {
		return func(m fstest.MapFS) {
			m[file] = &fstest.MapFile{Data: []byte(strings.Replace(string(m[file].Data), from, to, 1))}
		}
	}
	doc, comp := ppProviders+"/local/values/provider-values-vm-migration.yaml", ppProviders+"/local/compositions/virtualmachine-native.yaml"
	cases := map[string]struct {
		change func(fstest.MapFS)
		want   string
	}{
		"no disk on a worker":              {edit(doc, "      maxDisksPerWorker: 4\n", "      maxDisksPerWorker: 0\n"), "landing.maxDisksPerWorker is 0; want 4"},
		"block volumes":                    {edit(doc, "      volumeMode: Filesystem\n", "      volumeMode: Block\n"), "landing.volumeMode is Block; want Filesystem"},
		"a fixed address":                  {edit(doc, "      fixedAddress: false\n", "      fixedAddress: true\n"), "landing.fixedAddress is true; want false"},
		"firmware efi":                     {edit(doc, "      firmware: [bios]\n", "      firmware: [bios, efi]\n"), "landing.firmware is [bios efi]; want [bios]"},
		"landing off":                      {edit(doc, "      enabled: true\n", "      enabled: false\n"), "landing.enabled is false; want true"},
		"a security group":                 {edit(doc, "      securityGroupIds: []\n", "      securityGroupIds: [sg-0001]\n"), "landing.securityGroupIds is [sg-0001]; want []"},
		"a rehearsal subnet":               {edit(doc, "      rehearsalSubnetId: \"\"\n", "      rehearsalSubnetId: subnet-0001\n"), "landing.rehearsalSubnetId is subnet-0001; want "},
		"a key of the chart beside them":   {edit(doc, "      rehearsalSubnetId: \"\"\n", "      rehearsalSubnetId: \"\"\n      rehearsalCidr: 10.9.0.0/24\n"), "landing.rehearsalCidr is 10.9.0.0/24; want <nil>"},
		"a key the chart does not declare": {edit(doc, "      rehearsalSubnetId: \"\"\n", "      rehearsalSubnetId: \"\"\n      retries: 3\n"), "the chart of bp-vm-migration declares no landing.retries"},
		"a value beside landing":           {edit(doc, "    landing:\n", "    worker:\n      pool: x\n    landing:\n"), "the values of provider-values-vm-migration are not the block landing alone (2 keys"},
		"another module":                   {edit(doc, "local/day2/virtualmachine?", "huawei/day2/virtualmachine?"), "landing.moduleSource is git::${GITOPS_REPO_URL}//infra/providers/huawei/day2/virtualmachine"},
		"a variable file lost":             {edit(doc, "        - source: ConfigMapKey\n          format: JSON\n          configMapKeyRef:\n            name: machine-access\n            key: access.auto.tfvars.json\n", ""), "landing.varFiles is ["},
		"the Composition's files changed":  {edit(comp, "key: access.auto.tfvars.json", "key: other.auto.tfvars.json"), "landing.varFiles is ["},
		"the Blueprint renamed":            {edit("products/vm-migration/blueprint.yaml", "  name: bp-vm-migration\n", "  name: bp-vm-landing\n"), "no Blueprint bp-vm-migration of the repository has a chart/values.yaml"},
		"a key the chart dropped":          {edit("products/vm-migration/chart/values.yaml", "  fixedAddress: true", "  fixedRoute: true"), "the chart of bp-vm-migration declares no landing.fixedAddress"},
	}
	for name, c := range cases {
		changed := maps.Clone(tree)
		c.change(changed)
		if p := ppLanding(changed); !strings.Contains(strings.Join(p, "\n"), c.want) {
			t.Errorf("%s: problems %q; want one naming %q", name, p, c.want)
		}
	}
}

// TestProviderPack_OverlaySubstitution: each overlay, built as Flux builds it
// and substituted with the kit keys of the fixture today.env, keeps no
// placeholder (the kit's own substitution test reads the kit only).
func TestProviderPack_OverlaySubstitution(t *testing.T) {
	tree := ppRead(t)
	_, components := ppPackSpec(t)
	b, err := os.ReadFile(filepath.Join(repoRoot(t), "tests", "fixtures", "variables", "today.env"))
	if err != nil {
		t.Fatal(err)
	}
	vars := map[string]string{}
	for _, line := range strings.Split(string(b), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok && !strings.HasPrefix(line, "#") {
			vars[k] = v
		}
	}
	for _, pack := range []string{"given-server", "hetzner", "huawei", "local"} {
		docs, err := ppFluxBuild(ppMem(t, tree), "./"+ppProviders+"/"+pack, components, types.LoadRestrictionsNone)
		if err != nil {
			t.Fatalf("%s: %v", pack, err)
		}
		for _, d := range docs {
			text, err := yaml.Marshal(d)
			if err != nil {
				t.Fatal(err)
			}
			if out := mcSubstitute(t, string(text), vars); strings.Contains(out, "${") {
				t.Errorf("%s %v: a placeholder is left after substitution", pack, ppGet(d, "metadata", "name"))
			}
		}
	}
}

// The files of the OpenBao login of the unit module objectbucket (CLD-221).
const (
	ppRuntime    = ppTree + "/infrastructure/providers/base/provider-opentofu.yaml"
	ppCrossplane = ppKit + "/04-crossplane.yaml"
	ppBaoValues  = "platform/openbao/chart/values.yaml"
	ppBaoConfig  = "platform/openbao/chart/templates/_config.tpl"
	ppOBVars     = "infra/providers/huawei/day2/objectbucket/variables.tf"
	ppOBProvider = "infra/providers/huawei/day2/objectbucket/versions.tf"
)

var (
	ppProducerAud = regexp.MustCompile(`\(dict "name" \(printf "producer-%s" \.name\) "sa" \.sa "ns" \.ns .*"aud" "([^"]*)"\)`)
	ppTokenFile   = regexp.MustCompile(`(?s)variable "openbao_token_file" \{[^}]*?default\s*=\s*"([^"]*)"`)
	ppLoginRole   = regexp.MustCompile(`(?s)auth_login \{\s*path = "auth/kubernetes/login"\s*parameters = \{\s*role = "([^"]*)"\s*jwt  = trimspace\(file\(var\.openbao_token_file\)\)\s*\}`)
)

// ppNamed is the entry of list whose field name is name, or nil.
func ppNamed(list any, name string) map[string]any {
	l, _ := list.([]any)
	for _, e := range l {
		if m, ok := e.(map[string]any); ok && m["name"] == name {
			return m
		}
	}
	return nil
}

// ppTokenWiring lists what breaks the chain by which the vault provider of
// the unit module objectbucket logs in to OpenBao: the service account the
// DeploymentRuntimeConfig names in Crossplane's namespace, the token it
// projects with an audience and a file, the producer of bp-openbao bound to
// that account, its role and its audience, and the file and role the module
// logs in with.
func ppTokenWiring(files map[string][]byte) []string {
	var bad []string
	docs, err := ppDocs(files[ppRuntime])
	if err != nil {
		return []string{fmt.Sprintf("%s: %v", ppRuntime, err)}
	}
	var drc map[string]any
	for _, d := range docs {
		if d["kind"] == "DeploymentRuntimeConfig" && ppGet(d, "metadata", "name") == "provider-opentofu" {
			drc = d
		}
	}
	sa, _ := ppGet(drc, "spec", "serviceAccountTemplate", "metadata", "name").(string)
	pod := ppGet(drc, "spec", "deploymentTemplate", "spec", "template", "spec")
	mount, _ := ppNamed(ppGet(ppNamed(ppGet(map[string]any{"s": pod}, "s", "containers"), "package-runtime"), "volumeMounts"), "openbao-token")["mountPath"].(string)
	var tokens []map[string]any
	if srcs, ok := ppGet(ppNamed(ppGet(map[string]any{"s": pod}, "s", "volumes"), "openbao-token"), "projected", "sources").([]any); ok {
		for _, s := range srcs {
			if tok, ok := ppGet(map[string]any{"s": s}, "s", "serviceAccountToken").(map[string]any); ok {
				tokens = append(tokens, tok)
			}
		}
	}
	if sa == "" || mount == "" || len(tokens) != 1 {
		return []string{fmt.Sprintf("%s: the DeploymentRuntimeConfig provider-opentofu names the service account %q, mounts the volume openbao-token at %q and projects %d tokens; want an account, a mount and one token", ppRuntime, sa, mount, len(tokens))}
	}
	aud, _ := tokens[0]["audience"].(string)
	file, _ := tokens[0]["path"].(string)

	docs, err = ppDocs(files[ppCrossplane])
	if err != nil {
		return []string{fmt.Sprintf("%s: %v", ppCrossplane, err)}
	}
	var ns string
	for _, d := range docs {
		if d["kind"] == "HelmRelease" && ppGet(d, "metadata", "name") == "bp-crossplane" {
			ns, _ = ppGet(d, "spec", "targetNamespace").(string)
		}
	}

	var values map[string]any
	if err := yaml.Unmarshal(files[ppBaoValues], &values); err != nil {
		return []string{fmt.Sprintf("%s: %v", ppBaoValues, err)}
	}
	var producers []string
	var paths []any
	for _, p := range func() []any { l, _ := values["producers"].([]any); return l }() {
		if m, ok := p.(map[string]any); ok && m["serviceAccount"] == sa && m["namespace"] == ns {
			name, _ := m["name"].(string)
			producers = append(producers, name)
			paths, _ = m["paths"].([]any)
		}
	}
	if len(producers) != 1 || fmt.Sprint(paths) != "[+/shared/binding-* +/backup/binding-*]" {
		bad = append(bad, fmt.Sprintf("%s: the producers bound to %s/%s are %q, with the paths %v; want one, that writes +/shared/binding-* and +/backup/binding-*", ppBaoValues, ns, sa, producers, paths))
		producers = append(producers, "")
	}
	if m := ppProducerAud.FindSubmatch(files[ppBaoConfig]); m == nil || string(m[1]) != aud {
		bad = append(bad, fmt.Sprintf("%s: the role of a producer binds the audience %q; the token has %q", ppBaoConfig, m, aud))
	}
	if m := ppTokenFile.FindSubmatch(files[ppOBVars]); m == nil || string(m[1]) != mount+"/"+file {
		bad = append(bad, fmt.Sprintf("%s: the module reads the token from %q; the pod mounts it at %s/%s", ppOBVars, m, mount, file))
	}
	if m := ppLoginRole.FindSubmatch(files[ppOBProvider]); m == nil || string(m[1]) != "producer-"+producers[0] {
		bad = append(bad, fmt.Sprintf("%s: the module logs in with the file openbao_token_file as the role %q; want producer-%s", ppOBProvider, m, producers[0]))
	}
	return bad
}

// TestProviderPack_ObjectBucketTokenWiring: the vault provider of the unit
// module objectbucket logs in with the file and as the role that the
// provider's DeploymentRuntimeConfig and bp-openbao's producer make for it,
// and a change to any one link breaks the chain.
func TestProviderPack_ObjectBucketTokenWiring(t *testing.T) {
	files := map[string][]byte{}
	for _, f := range []string{ppRuntime, ppCrossplane, ppBaoValues, ppBaoConfig, ppOBVars, ppOBProvider} {
		b, err := os.ReadFile(filepath.Join(repoRoot(t), filepath.FromSlash(f)))
		if err != nil {
			t.Fatal(err)
		}
		files[f] = b
	}
	if bad := ppTokenWiring(files); len(bad) != 0 {
		t.Errorf("the login of the module objectbucket is broken:\n%s", strings.Join(bad, "\n"))
	}
	for _, c := range []struct{ file, from, to string }{
		{ppRuntime, "    metadata:\n      name: provider-opentofu\n  deploymentTemplate:", "    metadata:\n      name: provider-opentofu-x\n  deploymentTemplate:"},
		{ppRuntime, "mountPath: /var/run/secrets/openova/openbao\n", "mountPath: /var/run/secrets/openova/bao\n"},
		{ppRuntime, "audience: openbao\n", "audience: vault\n"},
		{ppRuntime, "expirationSeconds: 3600\n                      path: token\n", "expirationSeconds: 3600\n                      path: jwt\n"},
		{ppCrossplane, "targetNamespace: crossplane-system", "targetNamespace: crossplane"},
		{ppBaoValues, "    serviceAccount: provider-opentofu\n    namespace: crossplane-system\n", "    serviceAccount: provider-opentofu\n    namespace: crossplane\n"},
		{ppBaoValues, "  - name: provider-opentofu\n", "  - name: opentofu\n"},
		{ppBaoConfig, `"policies" (list (printf "producer-%s" .name)) "ttl" "15m" "max" "1h" "aud" "openbao"`, `"policies" (list (printf "producer-%s" .name)) "ttl" "15m" "max" "1h" "aud" "vault"`},
		{ppOBVars, `default     = "/var/run/secrets/openova/openbao/token"`, `default     = "/var/run/secrets/openova/openbao/jwt"`},
		{ppOBProvider, `role = "producer-provider-opentofu"`, `role = "producer-opentofu"`},
	} {
		changed := map[string][]byte{}
		for f, b := range files {
			changed[f] = b
		}
		changed[c.file] = bytes.Replace(files[c.file], []byte(c.from), []byte(c.to), 1)
		if bytes.Equal(changed[c.file], files[c.file]) {
			t.Fatalf("%s has no %q to change", c.file, c.from)
		}
		if len(ppTokenWiring(changed)) == 0 {
			t.Errorf("%s with %q for %q: the chain is not broken", c.file, c.to, c.from)
		}
	}
}

// ppScan lists what the generator of kustomize-controller lists for a folder
// without a kustomization.yaml: every YAML file below it, and a sub-folder
// that holds a kustomization.yaml as one entry, not descended into.
func ppScan(mem filesys.FileSystem, base, dir string) []string {
	var out []string
	names, _ := mem.ReadDir(dir)
	sort.Strings(names)
	for _, n := range names {
		p := path.Join(dir, n)
		switch {
		case mem.IsDir(p) && mem.Exists(path.Join(p, "kustomization.yaml")):
			out = append(out, strings.TrimPrefix(p, base+"/"))
		case mem.IsDir(p):
			out = append(out, ppScan(mem, base, p)...)
		case strings.HasSuffix(n, ".yaml"):
			out = append(out, strings.TrimPrefix(p, base+"/"))
		}
	}
	return out
}
