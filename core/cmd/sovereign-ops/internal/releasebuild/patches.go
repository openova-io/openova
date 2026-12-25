package releasebuild

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"

	"sigs.k8s.io/yaml"
)

// unlisted are the HelmReleases of the kit, by file and name, whose chart no
// registry holds and release.yaml therefore does not list, each with the one
// source it may have and the reason. The build names each in its output. Every
// other release whose chart source is no OCI HelmRepository fails the build.
var unlisted = map[string]struct{ source, reason string }{
	kitDir + "/providers/local/kit/local-path.yaml (HelmRelease local-path)": {
		"GitRepository:flux-system/local-path-provisioner",
		"the storage class of the local pack, the hermetic environment of a CI runner: its chart is a folder of the upstream Git repository at a tag, " +
			"which upstream publishes to no registry, so neither the chart nor its images are in release.yaml, and no Sovereign on a cloud applies it",
	},
}

// patch is a HelmRelease document that a kustomization.yaml of the kit names
// under patches: no release of its own, but values that Kustomize merges over
// the inline values of the release of that name; one values map per value set.
type patch struct {
	where, release string
	values         []map[string]interface{}
}

// patchFiles are the files that a kustomization.yaml among names lists as
// patches by path, without a target (a target may give the patch to an object
// of another name).
func patchFiles(tree string, names []string) (map[string]bool, error) {
	out := map[string]bool{}
	for _, name := range names {
		if b := path.Base(name); b != "kustomization.yaml" && b != "kustomization.yml" {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(tree, name)) // #nosec G304 -- a file of the extracted source tree
		if err != nil {
			return nil, err
		}
		var o struct {
			Patches []struct {
				Path   string
				Target map[string]interface{}
			}
		}
		if err := yaml.Unmarshal(raw, &o); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		for _, p := range o.Patches {
			if p.Path != "" && p.Target == nil {
				out[path.Join(path.Dir(name), p.Path)] = true
			}
		}
	}
	return out, nil
}

// readPatch takes one HelmRelease document of a patch file.
func (k *kitSources) readPatch(where, release string, doc []byte) error {
	var o struct{ Spec map[string]interface{} }
	if err := yaml.Unmarshal(doc, &o); err != nil {
		return err
	}
	for field := range o.Spec {
		if field != "values" {
			return fmt.Errorf("%s: the patch sets spec.%s of the release: the build reads only the spec.values of a patch", where, field)
		}
	}
	values, ok := o.Spec["values"].(map[string]interface{})
	if !ok {
		return fmt.Errorf("%s: the patch holds no spec.values", where)
	}
	p := k.patches[where]
	if p == nil {
		p = &patch{where: where, release: release}
		k.patches[where] = p
	}
	p.values = append(p.values, values)
	return nil
}

// resolvePatches gives every slot, for each patch of its release, one more
// rendering per rendering it has, with the patch's values over it: a patch can
// turn on a part of the chart, and so an image. A patch of no slot is a
// problem.
func (k *kitSources) resolvePatches() {
	wheres := make([]string, 0, len(k.patches))
	for where := range k.patches {
		wheres = append(wheres, where)
	}
	sort.Strings(wheres)
	add := map[*slot][]layered{}
	for _, where := range wheres {
		p, used := k.patches[where], false
		for _, s := range k.slots {
			if s.release != p.release {
				continue
			}
			used = true
			for si, values := range s.values {
				add[s] = append(add[s], layered{si, "the patch " + where, mergeValues(values, p.values[si])})
			}
			for _, l := range s.layered {
				add[s] = append(add[s], layered{l.set, l.from + " and the patch " + where, mergeValues(l.values, p.values[l.set])})
			}
		}
		if !used {
			k.problems = append(k.problems, fmt.Sprintf("%s: it patches the release %s, which no slot of the kit is", where, p.release))
		}
	}
	for s, l := range add {
		s.layered = append(s.layered, l...)
	}
}
