package main

import (
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// lockstepSite is one place a release writes the version of a chart it published.
type lockstepSite struct{ Name, Path string }

// lockstepSites is the one table of the lockstep sites (#5583). The cut writes from it, and
// scripts/check-release-lockstep-writer.py reads it from `release-cut sites`, so the writer and
// its guard cannot name different sites. kit is the folder of the bootstrap-kit slots, blueprint
// the file name of a Blueprint next to its chart, generator the program that writes the three
// catalogue sites seed, catalog-json and catalog-ts from the Blueprints.
var lockstepSites = []lockstepSite{
	{"kit", "clusters/_template/bootstrap-kit"},
	{"blueprint", "blueprint.yaml"},
	{"generator", "scripts/generate-catalog.py"},
	{"seed", "products/catalyst/chart/templates/catalog-seed/blueprints.yaml"},
	{"catalog-json", "products/catalyst/bootstrap/api/internal/catalog/blueprints.json"},
	{"catalog-ts", "products/catalyst/bootstrap/ui/src/shared/constants/catalog.generated.ts"},
}

// site is the path of the named lockstep site; a name the table lacks is a defect of this file.
func site(name string) string {
	for _, s := range lockstepSites {
		if s.Name == name {
			return s.Path
		}
	}
	panic("release-cut: no lockstep site " + name)
}

// kitDir holds the bootstrap-kit slots: a HelmRelease per chart, its pin `version:` inside
// `spec.chart.spec`.
var kitDir = site("kit")

// runSites is the subcommand sites: the table, one `name<TAB>path` a line.
func runSites(stdout io.Writer) int {
	for _, s := range lockstepSites {
		if _, err := fmt.Fprintf(stdout, "%s\t%s\n", s.Name, s.Path); err != nil {
			return 2
		}
	}
	return 0
}

var (
	blueprintKind    = regexp.MustCompile(`(?m)^kind:[ \t]*["']?Blueprint["']?[ \t]*(#.*)?$`)
	blueprintVersion = regexp.MustCompile(`(?m)^  version:(.*)$`)
	chartBlockEnd    = regexp.MustCompile(`^ {0,2}[^ #]`)
)

// treeSites writes the lockstep sites of a released chart in the checkout, as the per-merge
// release wrote them: the pin of its bootstrap-kit slot, the version of its Blueprint, then the
// catalogue seed (scripts/generate-catalog.py). A site at a higher version is never moved back.
type treeSites struct{ run runner }

func (s treeSites) Write(worktree, dir, version string) error {
	name, err := chartName(worktree, dir)
	if err != nil {
		return err
	}
	if err := writeKitPins(worktree, name, version); err != nil {
		return err
	}
	if err := writeBlueprint(worktree, dir, version); err != nil {
		return err
	}
	_, err = s.run(worktree, "python3", site("generator"))
	return err
}

// scalar is a YAML scalar without its quotes and trailing comment.
func scalar(v string) string {
	v, _, _ = strings.Cut(v, " #")
	return strings.Trim(strings.TrimSpace(v), `"'`)
}

// writeKitPins sets the pin of every slot that installs the chart: the `      version:` line of
// the `  chart:` block that holds `      chart: <name>`.
func writeKitPins(worktree, name, version string) error {
	files, err := filepath.Glob(filepath.Join(worktree, kitDir, "*.yaml"))
	if err != nil {
		return err
	}
	sort.Strings(files)
	for _, file := range files {
		text, err := os.ReadFile(filepath.Clean(file))
		if err != nil {
			return err
		}
		out, err := pinSlot(string(text), name, version)
		if err != nil {
			return fmt.Errorf("%s: %w", filepath.Base(file), err)
		}
		if out != string(text) {
			if err := os.WriteFile(file, []byte(out), 0o600); err != nil {
				return err
			}
		}
	}
	return nil
}

// pinSlot is the slot text with the chart's pin at version; the text unchanged when the slot does
// not install the chart or pins it at version or higher.
func pinSlot(text, name, version string) (string, error) {
	lines := strings.Split(text, "\n")
	start, slot := -1, false
	for i, l := range lines {
		if l == "  chart:" {
			start = i
		}
		if strings.TrimSpace(l) != "chart: "+name {
			continue
		}
		if l != "      chart: "+name {
			return "", refuse("bootstrap-kit slot indent drift: %q is not at the six spaces of spec.chart.spec.chart", l)
		}
		if start < 0 {
			return "", refuse("bootstrap-kit slot: chart: %s is outside a `  chart:` block", name)
		}
		slot = true
		at := -1
		for j := start + 1; j < len(lines) && !chartBlockEnd.MatchString(lines[j]); j++ {
			if strings.HasPrefix(lines[j], "      version: ") {
				at = j
				break
			}
		}
		if at < 0 {
			return "", refuse("bootstrap-kit slot of %s has no `      version:` line in its chart block", name)
		}
		current := scalar(strings.TrimPrefix(lines[at], "      version: "))
		if current != version && compareSemver(current, version) < 0 {
			lines[at] = "      version: " + version
		}
	}
	if !slot {
		return text, nil
	}
	return strings.Join(lines, "\n"), nil
}

// writeBlueprint sets spec.version of the Blueprint the chart belongs to: blueprint.yaml in the
// chart's Blueprint folder (the parent of chart/), or in the chart folder.
func writeBlueprint(worktree, dir, version string) error {
	folder := dir
	if path.Base(dir) == "chart" {
		folder = path.Dir(dir)
	}
	for _, p := range []string{folder + "/" + site("blueprint"), dir + "/" + site("blueprint")} {
		file := filepath.Join(worktree, filepath.FromSlash(p))
		text, err := os.ReadFile(filepath.Clean(file))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if !blueprintKind.Match(text) {
			return nil
		}
		m := blueprintVersion.FindSubmatchIndex(text)
		if m == nil {
			return refuse("%s has no `  version:` line", p)
		}
		current := scalar(string(text[m[2]:m[3]]))
		if current == version || compareSemver(current, version) > 0 {
			return nil
		}
		out := append(append(append([]byte(nil), text[:m[2]]...), " "+version...), text[m[3]:]...)
		return os.WriteFile(file, out, 0o600)
	}
	return nil
}
