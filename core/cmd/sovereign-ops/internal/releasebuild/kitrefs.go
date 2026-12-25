package releasebuild

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"sort"
	"strings"
)

const refsUsage = "usage: release-refs --tree <folder> [--values <file>[+<file>]] (repeatable)"

// KitRefs is the subcommand release-refs: the kit of a source folder read
// with release-build's own reader (readKit, the value sets of the build),
// with no registry, no helm and no git. It fails, naming each, on every
// problem release-build finds in the kit before it asks a registry (a chart
// that no registry holds by digest, a reference it cannot read or place),
// and on every image and Crossplane package of the kit's plain manifests and
// image overrides with neither tag nor digest: release-build would ask a
// registry for it under the tag latest. An image whose name an image override
// of the kit names is listed as the override, so a tag that only such an
// override gives counts. --tree is a folder that holds clusters/_template
// and the value sets (a source tree, or the fixture source of the hand-over
// scenario, tests/hermetic/handover/handover.sh).
func KitRefs(_ context.Context, args []string, stderr io.Writer) ([]string, error) {
	fs := flag.NewFlagSet("release-refs", flag.ContinueOnError)
	fs.SetOutput(stderr)
	tree := fs.String("tree", "", "the folder that holds clusters/_template and the value sets (required)")
	var sets multiFlag
	fs.Var(&sets, "values", "a value set: files of the folder joined by + (repeatable; default the sets of release-build)")
	if err := fs.Parse(args); err != nil || *tree == "" || fs.NArg() != 0 {
		return nil, errors.New(refsUsage)
	}
	if len(sets) == 0 {
		sets = defaultValueSets
	}
	vars, err := readValueSets(*tree, sets)
	if err != nil {
		return nil, err
	}
	m, err := newMapper(vars[0]["REGISTRY_PROXY_PROJECTS_JSON"])
	if err != nil {
		return nil, err
	}
	kit, err := readKit(*tree, vars)
	if err != nil {
		return nil, err
	}
	problems := append([]string(nil), kit.problems...)
	n := 0
	check := func(list []found, pathOf func(ref) (string, error)) {
		seen := map[string]bool{}
		for _, f := range list {
			if seen[f.where+"\x00"+f.value] {
				continue
			}
			seen[f.where+"\x00"+f.value] = true
			n++
			if _, _, err := place(f.value, pathOf); err != nil {
				problems = append(problems, f.where+": "+err.Error())
			} else if !pinned(f.value) {
				problems = append(problems, fmt.Sprintf("%s: %s has neither tag nor digest, so the build would ask a registry for it under the tag latest", f.where, f.value))
			}
		}
	}
	check(kit.images, m.path)
	check(kit.xpkgs, xpkgPathOf(vars[0]))
	if len(problems) > 0 {
		sort.Strings(problems)
		return nil, fmt.Errorf("%d references of the kit release-build cannot take:\n  %s", len(problems), strings.Join(problems, "\n  "))
	}
	return append([]string{fmt.Sprintf("%d slots, each with an OCI chart and a version", len(kit.slots)),
		fmt.Sprintf("%d references of the kit's own manifests and image overrides, each with a tag or a digest", n)}, kit.notListed...), nil
}

// pinned tells whether a reference names a tag or a digest; parseRef reads
// one with neither as the tag latest.
func pinned(s string) bool {
	if strings.Contains(s, "@") {
		return true
	}
	return strings.LastIndex(s, ":") > strings.LastIndex(s, "/")
}
