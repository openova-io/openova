package releasebuild

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/controllers/pkg/imageorigin"
	"github.com/openova-io/openova/core/controllers/pkg/release"
	"sigs.k8s.io/yaml"
)

const (
	// tofuOriginHost and tofuOriginPath are where the workflow
	// mirror-tofu-providers publishes each listed package, and where the
	// cutover copies it from. Never the registry of an installation, a proxy
	// project or a cache: those may hold what the origin lacks, or the reverse.
	tofuOriginHost = "ghcr.io"
	tofuOriginPath = "openova-io/tofu-providers"
	// tofuPlatform is the one platform the lists hold: the workflow packs each
	// digest from the linux_amd64 zip alone, so no other platform is asked for.
	tofuPlatform = "linux/amd64"
	// tofuList is the ConfigMap the cutover copies the packages by.
	tofuList = kitDir + "/infrastructure/providers/base/opentofu-providers.yaml"
)

// listedPackage is one OpenTofu provider package and every list that names it.
type listedPackage struct {
	source string
	origin ref
	lists  []string
}

func (p listedPackage) String() string {
	return fmt.Sprintf("the OpenTofu provider %s %s %s (%s), listed in %s", p.source, p.origin.Tag, tofuPlatform, p.origin.Digest, strings.Join(p.lists, ", "))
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
	packs, err := providerPackDirs(tree)
	if err != nil {
		return nil, err
	}
	for _, dir := range packs {
		list := "infra/providers/" + filepath.Base(dir) + "/tofu-providers.txt"
		arts, err := tofuProviders(filepath.Join(dir, "tofu-providers.txt"), tofuOriginPath)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", list, err)
		}
		add(list, arts)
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

// askTofuOrigin asks the origin for each package by its digest. absent names
// each one the origin answered it does not hold, unread each one whose
// question got no such answer: neither is ever a package that is there.
func askTofuOrigin(ctx context.Context, d deps, packages []listedPackage) (absent, unread []string) {
	for _, p := range packages {
		_, err := d.resolve(ctx, p.origin)
		switch {
		case errors.Is(err, imageorigin.ErrNotHeld):
			absent = append(absent, p.String()+": the origin does not hold it: "+err.Error()+"; the workflow mirror-tofu-providers publishes it")
		case err != nil:
			unread = append(unread, p.String()+": not read at the origin, so not known to be there: "+err.Error())
		}
	}
	return absent, unread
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
	absent, unread := askTofuOrigin(ctx, d, packages)
	if bad := append(append([]string(nil), absent...), unread...); len(bad) > 0 {
		err := fmt.Errorf("%d of %d listed OpenTofu provider packages are not known to be at their origin:\n  %s", len(bad), len(packages), strings.Join(bad, "\n  "))
		if len(absent) == 0 {
			return nil, ops.Transient(err)
		}
		return nil, err
	}
	out := []string{fmt.Sprintf("the origin %s/%s holds all %d listed OpenTofu provider packages", tofuOriginHost, tofuOriginPath, len(packages))}
	for _, p := range packages {
		out = append(out, p.String())
	}
	return out, nil
}
