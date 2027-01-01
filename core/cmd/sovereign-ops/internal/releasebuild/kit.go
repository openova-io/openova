package releasebuild

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/openova-io/openova/core/controllers/pkg/release"
	"sigs.k8s.io/yaml"
)

// providerPacks packs the tree of every provider pack (infra/providers/<name>
// with a pack.yaml, a name not starting with _) as an artifact of lay, and
// lists the artifact and the OpenTofu providers of its tofu-providers.txt.
// Each source of the pack's spec.tofuProviders must have its line there. The
// artifact holds the pack as PackTree writes it.
func providerPacks(tree string, v map[string]string, version string, lay *layout, note map[string]string) ([]release.Artifact, error) {
	packs, err := providerPackDirs(tree)
	if err != nil {
		return nil, err
	}
	work, err := os.MkdirTemp("", "release-build-packs-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(work) }()
	var out []release.Artifact
	for _, dir := range packs {
		name := filepath.Base(dir)
		raw, err := os.ReadFile(filepath.Join(dir, "pack.yaml")) // #nosec G304 -- a pack.yaml of the extracted source tree
		if err != nil {
			return nil, err
		}
		var pack struct {
			Spec struct {
				TofuProviders []struct {
					Source string `json:"source"`
				} `json:"tofuProviders"`
			} `json:"spec"`
		}
		if err := yaml.Unmarshal(raw, &pack); err != nil {
			return nil, fmt.Errorf("infra/providers/%s/pack.yaml: %w", name, err)
		}
		listed, err := tofuProviders(filepath.Join(dir, "tofu-providers.txt"), v["REGISTRY_PATH_TOFU_PROVIDERS"])
		if err != nil {
			return nil, fmt.Errorf("infra/providers/%s/tofu-providers.txt: %w", name, err)
		}
		for _, tp := range pack.Spec.TofuProviders {
			a, ok := listed[tp.Source]
			if !ok {
				return nil, fmt.Errorf("infra/providers/%s: the provider %s of pack.yaml has no line in tofu-providers.txt", name, tp.Source)
			}
			out = append(out, a)
		}
		packed := filepath.Join(work, name)
		if err := PackTree(dir, packed); err != nil {
			return nil, err
		}
		digest, err := lay.artifact(packed, v["REGISTRY_PATH_PROVIDER_PACKS"]+"/"+name, version, note)
		if err != nil {
			return nil, err
		}
		out = append(out, release.Artifact{Path: v["REGISTRY_PATH_PROVIDER_PACKS"] + "/" + name, Digest: digest, Kind: release.KindProviderPack, Tags: []string{version}})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("the tree holds no provider pack (infra/providers/*/pack.yaml)")
	}
	return out, nil
}

// providerPackDirs returns the folder of every provider pack of the tree,
// infra/providers/<name> with a pack.yaml, sorted; a name starting with _ is
// no pack.
func providerPackDirs(tree string) ([]string, error) {
	files, err := filepath.Glob(filepath.Join(tree, "infra", "providers", "*", "pack.yaml"))
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	var out []string
	for _, f := range files {
		if dir := filepath.Dir(f); !strings.HasPrefix(filepath.Base(dir), "_") {
			out = append(out, dir)
		}
	}
	return out, nil
}

// tofuProviders reads a pack's tofu-providers.txt (tofuProviderLines).
func tofuProviders(file, base string) (map[string]release.Artifact, error) {
	raw, err := os.ReadFile(file) // #nosec G304 -- a list of the extracted source tree
	if err != nil {
		return nil, err
	}
	return tofuProviderLines(string(raw), base)
}

// tofuProviderLines reads the lines "<source> <version> <digest>" of a list of
// OpenTofu provider packages, keyed by source. The lines of their platforms are
// read by noZipLines alone.
func tofuProviderLines(text, base string) (map[string]release.Artifact, error) {
	out := map[string]release.Artifact{}
	for _, line := range strings.Split(text, "\n") {
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "  linux/") {
			continue
		}
		f := strings.Fields(line)
		parts := []string{}
		if len(f) == 3 {
			parts = strings.Split(f[0], "/")
		}
		if len(parts) != 3 || !digestRe.MatchString(f[2]) {
			return nil, fmt.Errorf("%q is not <host>/<namespace>/<type> <version> <digest>", line)
		}
		out[f[0]] = release.Artifact{Path: base + "/" + parts[1] + "/" + parts[2], Digest: f[2], Kind: release.KindTofuProvider, Tags: []string{f[1]}}
	}
	return out, nil
}

// writeKit writes the kit artifact of the tree into <out>/kit at the paths of
// the tree: kitDir, every path outside it that the kit names (in.outside),
// and the generated bootstrap-kit/sovereign-release.yaml of kitDir, which it
// adds to the resources of bootstrap-kit/kustomization.yaml; then it packs
// <out>/kit as the kit artifact. A Flux Kustomization of the kit names its
// path from the root of the artifact (./clusters/_template/...), as it named
// it from the root of the repository, so one kit renders the same from both.
//
// The generated ConfigMap also carries REGISTRY_PATH_TOFU_PROVIDERS, the value
// the list of this release names its provider packages under. The kit's Flux
// Kustomizations read it after the Sovereign's variables document, so a
// Sovereign whose document is older reads the mirror at the path the copy of
// this release fills.
func writeKit(in input, lay *layout, v, note map[string]string) (string, error) {
	root := filepath.Join(in.out, "kit")
	var err error
	for _, p := range append([]string{kitDir}, in.outside...) {
		if err == nil {
			err = copyPath(filepath.Join(in.tree, filepath.FromSlash(p)), filepath.Join(root, filepath.FromSlash(p)))
		}
	}
	dst := filepath.Join(root, filepath.FromSlash(kitDir))
	cm := fmt.Sprintf("# Generated by sovereign-ops release-build for release %s (commit %s). Do not edit.\n"+
		"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: sovereign-release\n  namespace: flux-system\ndata:\n"+
		"  RELEASE_RUNNING_VERSION: %q\n  GITOPS_REVISION: %q\n  REGISTRY_PATH_TOFU_PROVIDERS: %q\n",
		in.version, in.commit, in.version, "v"+in.version, v["REGISTRY_PATH_TOFU_PROVIDERS"])
	if err == nil {
		err = os.WriteFile(filepath.Join(dst, "bootstrap-kit", "sovereign-release.yaml"), []byte(cm), 0o600)
	}
	kfile := filepath.Join(dst, "bootstrap-kit", "kustomization.yaml")
	var k map[string]interface{}
	if err == nil {
		var raw []byte
		if raw, err = os.ReadFile(kfile); err == nil { // #nosec G304 -- the kit's kustomization the build copied
			err = yaml.Unmarshal(raw, &k)
		}
	}
	res, ok := k["resources"].([]interface{})
	if err != nil || !ok {
		return "", fmt.Errorf("the kit needs bootstrap-kit/ with a kustomization.yaml that lists resources: %v", err)
	}
	k["resources"] = append(res, "sovereign-release.yaml")
	b, err := yaml.Marshal(k)
	if err == nil {
		err = os.WriteFile(kfile, b, 0o600)
	}
	if err != nil {
		return "", err
	}
	return lay.artifact(root, v["REGISTRY_PATH_RELEASE"]+"/catalyst-kit", in.version, note)
}

// copyPath copies the file or the folder src to dst, each file with its mode.
// A src that does not exist is an error that names it.
func copyPath(src, dst string) error {
	if _, err := os.Stat(src); err != nil {
		return fmt.Errorf("the kit names %s, which the commit does not hold: %w", src, err)
	}
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, lerr := filepath.Rel(src, p)
		b, rerr := os.ReadFile(p) // #nosec G304 -- a file of the extracted source tree
		info, ierr := d.Info()
		to := filepath.Join(dst, rel)
		if err := errors.Join(lerr, rerr, ierr, os.MkdirAll(filepath.Dir(to), 0o750)); err != nil {
			return err
		}
		return os.WriteFile(to, b, info.Mode().Perm()) // #nosec G306 -- the mode the source file has
	})
}

// kitOutside returns the paths outside kitDir that a kustomization.yaml of the
// kit names in resources or components (a file, or a folder and all its files),
// relative to the tree, sorted and once each. An entry that leaves the tree is
// refused; a remote entry (with "://") is refused, since the artifact must hold
// all the kit reads.
func kitOutside(tree string) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	err := filepath.WalkDir(filepath.Join(tree, filepath.FromSlash(kitDir)), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() != "kustomization.yaml" {
			return err
		}
		raw, err := os.ReadFile(p) // #nosec G304 -- a kustomization of the extracted source tree
		if err != nil {
			return err
		}
		var k struct {
			Resources  []string `json:"resources"`
			Components []string `json:"components"`
		}
		if err := yaml.Unmarshal(raw, &k); err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
		dir, _ := filepath.Rel(tree, filepath.Dir(p))
		for _, e := range append(k.Resources, k.Components...) {
			if strings.Contains(e, "://") {
				return fmt.Errorf("%s/kustomization.yaml names the remote %s; the kit artifact must hold what the kit reads", filepath.ToSlash(dir), e)
			}
			rel := path.Clean(path.Join(filepath.ToSlash(dir), e))
			switch {
			case rel == ".." || strings.HasPrefix(rel, "../"):
				return fmt.Errorf("%s/kustomization.yaml names %s, outside the tree", filepath.ToSlash(dir), e)
			case rel == kitDir || strings.HasPrefix(rel, kitDir+"/") || seen[rel]:
				continue
			}
			seen[rel] = true
			out = append(out, rel)
		}
		return nil
	})
	sort.Strings(out)
	return out, err
}

// underAny reports whether p is one of the paths or lies in one of them.
func underAny(p string, paths []string) bool {
	for _, q := range paths {
		if p == q || strings.HasPrefix(p, q+"/") {
			return true
		}
	}
	return false
}

// kitOnlyBuild writes the kit artifact alone (release-build --kit-only): <out>/kit
// and <out>/oci, an OCI layout with <REGISTRY_PATH_RELEASE>/catalyst-kit:<V>.
// It resolves nothing and writes no release.yaml: the local pack and the
// hand-over scenario install the kit of the tree under test this way, and sign
// it with the key of their run.
func kitOnlyBuild(in input, v map[string]string) ([]string, error) {
	lay := &layout{dir: filepath.Join(in.out, "oci")}
	note := map[string]string{"org.opencontainers.image.created": in.created, "org.opencontainers.image.revision": in.version + "@sha1:" + in.commit}
	digest, err := writeKit(in, lay, v, note)
	if err == nil {
		err = lay.close()
	}
	if err != nil {
		return nil, err
	}
	return []string{"commit " + in.commit, "version " + in.version + ", the kit only",
		"kit " + v["REGISTRY_PATH_RELEASE"] + "/catalyst-kit@" + digest, "written to " + in.out}, nil
}
