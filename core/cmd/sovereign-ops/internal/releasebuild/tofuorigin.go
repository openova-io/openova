package releasebuild

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/controllers/pkg/imageorigin"
	"github.com/openova-io/openova/core/controllers/pkg/release"
	"sigs.k8s.io/yaml"
)

const (
	// tofuOriginHost and tofuOriginPath are where the workflow
	// mirror-tofu-providers publishes each listed package under its version, and
	// where tofu init asks for it before the cutover. tofuDigestPath is where it
	// publishes the same package by its digest, and where every version of the
	// copy reads it, also that of an installation of an earlier release
	// (closure, placesOf). Never the registry of an installation, a proxy
	// project or a cache: those may hold what the origin lacks, or the reverse.
	tofuOriginHost = "ghcr.io"
	tofuOriginPath = "openova-io/tofu-providers-2"
	tofuDigestPath = "openova-io/tofu-providers"
	// tofuList is the ConfigMap the cutover copies the packages by.
	tofuList = kitDir + "/infrastructure/providers/base/opentofu-providers.yaml"
)

// listedPackage is one OpenTofu provider package and every list that names it.
type listedPackage struct {
	source string
	origin ref
	lists  []string
	// none gives, by platform and pack, the reason that pack's list has for a
	// platform its authors publish no zip for (noZipLines).
	none map[string]map[string]string
}

func (p listedPackage) String() string {
	return fmt.Sprintf("the OpenTofu provider %s %s (%s), listed in %s", p.source, p.origin.Tag, p.origin.Digest, strings.Join(p.lists, ", "))
}

// noZipLines reads the lines "  <platform> none <reason>" of a pack's list, each
// below the line of its package: reason by source and platform.
func noZipLines(text string) (map[string]map[string]string, error) {
	out := map[string]map[string]string{}
	source := ""
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Fields(line)
		switch {
		case len(f) == 3 && !strings.HasPrefix(line, " "):
			source = f[0]
		case len(f) > 2 && f[1] == "none" && strings.HasPrefix(line, "  linux/"):
			if source == "" {
				return nil, fmt.Errorf("%q stands above every package", line)
			}
			if out[source] == nil {
				out[source] = map[string]string{}
			}
			out[source][f[0]] = strings.Join(f[2:], " ")
		}
	}
	return out, nil
}

// listedPackages reads the tofu-providers.txt of every provider pack of the
// tree and the kit's list, and returns each package once, sorted. A tree
// without the kit's list has the packs' lists alone; no list at all, or a list
// of the kit that names nothing, is an error.
func listedPackages(tree string) ([]listedPackage, error) {
	by := map[string]*listedPackage{}
	add := func(list string, arts map[string]release.Artifact) {
		for source, a := range arts {
			r := ref{Host: tofuOriginHost, Repo: a.Path, Tag: a.Tags[0], Digest: a.Digest}
			key := source + " " + r.String()
			if by[key] == nil {
				by[key] = &listedPackage{source: source, origin: r}
			}
			by[key].lists = append(by[key].lists, list)
		}
	}
	addNone := func(pack string, none map[string]map[string]string, arts map[string]release.Artifact) {
		for source, reasons := range none {
			a := arts[source]
			p := by[source+" "+ref{Host: tofuOriginHost, Repo: a.Path, Tag: a.Tags[0], Digest: a.Digest}.String()]
			if p.none == nil {
				p.none = map[string]map[string]string{}
			}
			for platform, why := range reasons {
				if p.none[platform] == nil {
					p.none[platform] = map[string]string{}
				}
				p.none[platform][pack] = why
			}
		}
	}
	packs, err := providerPackDirs(tree)
	if err != nil {
		return nil, err
	}
	for _, dir := range packs {
		list := "infra/providers/" + filepath.Base(dir) + "/tofu-providers.txt"
		text, err := os.ReadFile(filepath.Join(dir, "tofu-providers.txt")) // #nosec G304 -- a list of the extracted source tree
		if err != nil {
			return nil, err
		}
		arts, err := tofuProviderLines(string(text), tofuOriginPath)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", list, err)
		}
		none, err := noZipLines(string(text))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", list, err)
		}
		add(list, arts)
		addNone(filepath.Base(dir), none, arts)
	}
	raw, err := os.ReadFile(filepath.Join(tree, filepath.FromSlash(tofuList))) // #nosec G304 -- a file of the extracted source tree
	switch {
	case err == nil:
		var cm struct {
			Data struct {
				Providers string `json:"providers"`
			} `json:"data"`
		}
		if err := yaml.Unmarshal(raw, &cm); err != nil {
			return nil, fmt.Errorf("%s: %w", tofuList, err)
		}
		arts, err := tofuProviderLines(cm.Data.Providers, tofuOriginPath)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", tofuList, err)
		}
		if len(arts) == 0 {
			return nil, fmt.Errorf("%s names no package in data.providers", tofuList)
		}
		add(path.Base(tofuList), arts)
	case !errors.Is(err, os.ErrNotExist):
		return nil, err
	}
	if len(by) == 0 {
		return nil, errors.New("the tree lists no OpenTofu provider package")
	}
	out := make([]listedPackage, 0, len(by))
	for _, p := range by {
		sort.Strings(p.lists)
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return out, nil
}

// tofuAnswer is what the origin says of the listed packages. absent names each
// one it answered it does not hold, or holds without the zip of a platform of
// nodePlatforms that no list explains; unread each one whose question got no
// answer: neither is ever a package that is there. notes names each package
// without a zip for one platform, with its reason and the packs it concerns.
type tofuAnswer struct{ absent, unread, notes []string }

// atDigestPath is where the copy reads the package, by its digest.
func (p listedPackage) atDigestPath() ref {
	r := p.origin
	r.Repo = tofuDigestPath + strings.TrimPrefix(r.Repo, tofuOriginPath)
	r.Tag = strings.Replace(r.Digest, "sha256:", "digest-", 1)
	return r
}

// askTofuOrigin asks the origin for each package by its digest, at the path
// tofu init reads and at the one the copy reads, and for what platforms its
// index holds a zip.
func askTofuOrigin(ctx context.Context, d deps, packages []listedPackage) (a tofuAnswer) {
	for _, p := range packages {
		asked := p.origin
		digest, err := d.resolve(ctx, asked)
		if err == nil {
			asked = p.atDigestPath()
			_, err = d.resolve(ctx, asked)
		}
		var has []string
		if err == nil {
			has, err = d.platforms(ctx, p.origin, digest)
		}
		switch {
		case errors.Is(err, imageorigin.ErrNotHeld):
			a.absent = append(a.absent, p.String()+": the origin does not hold it at "+asked.Host+"/"+asked.Repo+": "+err.Error()+"; the workflow mirror-tofu-providers publishes it")
			continue
		case err != nil:
			a.unread = append(a.unread, p.String()+": not read at the origin, so not known to be there: "+err.Error())
			continue
		}
		for _, platform := range nodePlatforms {
			why := p.none[platform]
			switch held := slices.Contains(has, platform); {
			case held && len(why) > 0:
				a.absent = append(a.absent, fmt.Sprintf("%s: it holds a zip for %s, and the list of %s says there is none", p, platform, packNames(why)))
			case !held && len(why) == 0:
				a.absent = append(a.absent, fmt.Sprintf("%s: it holds no zip for %s, and no list says why; a machine of that kind could not install it", p, platform))
			case !held:
				for _, pack := range slices.Sorted(maps.Keys(why)) {
					a.notes = append(a.notes, fmt.Sprintf("no OpenTofu provider %s %s for %s, which matters on %s: %s", p.source, p.origin.Tag, platform, pack, why[pack]))
				}
			}
		}
	}
	return a
}

func packNames(why map[string]string) string {
	return strings.Join(slices.Sorted(maps.Keys(why)), ", ")
}

// tofuOriginCheck runs release-build --tofu-providers: the question of
// askTofuOrigin alone, before a candidate exists. It writes nothing. When no
// package is absent and some were not read, the error is transient: the
// caller may ask again, and still has no pass.
func tofuOriginCheck(ctx context.Context, tree string, d deps) ([]string, error) {
	packages, err := listedPackages(tree)
	if err != nil {
		return nil, err
	}
	a := askTofuOrigin(ctx, d, packages)
	if bad := append(append([]string(nil), a.absent...), a.unread...); len(bad) > 0 {
		err := fmt.Errorf("the %d listed OpenTofu provider packages are not all known to be at their origin for %s:\n  %s", len(packages), strings.Join(nodePlatforms, " and "), strings.Join(bad, "\n  "))
		if len(a.absent) == 0 {
			return nil, ops.Transient(err)
		}
		return nil, err
	}
	out := []string{fmt.Sprintf("the origin %s/%s holds all %d listed OpenTofu provider packages, and %s/%s holds each by its digest", tofuOriginHost, tofuOriginPath, len(packages), tofuOriginHost, tofuDigestPath)}
	for _, p := range packages {
		out = append(out, p.String())
	}
	return append(out, a.notes...), nil
}
