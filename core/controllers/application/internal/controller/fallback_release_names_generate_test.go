package controller

// NET-227 — the generator of the frozen input and of the golden file that
// prove that stripping the retired tier prefix from the cluster identifiers of
// the Blueprint data renames no release (fallback_release_names_golden_test.go
// holds the proof).
//
// An Application created without placement targets (the signup funnel, the
// console dialog, the MCP tool) takes its per-region releases from the
// Blueprint data. The generator renders, for every platform/*/blueprint.yaml
// and products/*/blueprint.yaml that has a topology, every supported topology
// on an Environment of one and of two regions, through the production chain
// (topologyOverrideFromPlacement, ResolveTopology, FanoutHRs with regionFor),
// and writes one line per release: `<file> <topology> regions=<n>
// <name>@<region>:<role>`, or `no release: <why>`.
//
// It was run ONCE, on the merge base of NET-227 with the merge base's own
// code: this file uses only what that commit already has, so it is copied
// into a checkout of it and run there. From the root of such a checkout:
//
//	cp <this file> core/controllers/application/internal/controller/
//	git archive HEAD -- ':(glob)platform/*/blueprint.yaml' ':(glob)products/*/blueprint.yaml' | tar -x -C <dir>
//	cd core/controllers && FALLBACK_NAMES_EXTRACT_FROM=<dir> FALLBACK_NAMES_COMMIT=$(git rev-parse HEAD) \
//	  go test ./application/internal/controller/ -run '^TestFallbackReleaseNamesWrite$' -count=1
//
// and the two files it writes under testdata/ are copied back. The input (one
// line per Blueprint file with a topology: its file, metadata.name and
// spec.topology; the first line names the commit) is the generator's whole
// input; the golden file is its output.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	topo "github.com/openova-io/openova/core/controllers/application/internal/render"
	bpv1alpha1 "github.com/openova-io/openova/core/controllers/pkg/apis/blueprint/v1alpha1"
	"github.com/openova-io/openova/core/controllers/pkg/regions"
)

const (
	fallbackNamesRepoRoot = "../../../../../"
	fallbackNamesInput    = "testdata/fallback-release-names.input.jsonl"
	fallbackNamesGolden   = "testdata/fallback-release-names.golden"
)

// fallbackBlueprint is one line of the frozen input: a Blueprint file with a
// topology.
type fallbackBlueprint struct {
	File      string                 `json:"file"`
	Blueprint string                 `json:"blueprint"`
	Topology  map[string]interface{} `json:"topology"`
}

func (b fallbackBlueprint) object() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"metadata": map[string]interface{}{"name": b.Blueprint},
		"spec":     map[string]interface{}{"topology": b.Topology},
	}}
}

// readBlueprintFiles reads every platform/*/blueprint.yaml and
// products/*/blueprint.yaml under root that has a topology.
func readBlueprintFiles(t *testing.T, root string) []fallbackBlueprint {
	t.Helper()
	var files []string
	for _, g := range []string{"platform/*/blueprint.yaml", "products/*/blueprint.yaml"} {
		m, err := filepath.Glob(filepath.Join(root, g))
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, m...)
	}
	sort.Strings(files)
	var out []fallbackBlueprint
	for _, f := range files {
		data, err := os.ReadFile(filepath.Clean(f))
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		var doc map[string]interface{}
		if err := yaml.Unmarshal(data, &doc); err != nil {
			t.Fatalf("%s is not YAML: %v", f, err)
		}
		u := &unstructured.Unstructured{Object: doc}
		raw, found, _ := unstructured.NestedMap(u.Object, "spec", "topology")
		if !found || parseBlueprintTopology(u) == nil {
			continue
		}
		rel, err := filepath.Rel(root, f)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, fallbackBlueprint{File: filepath.ToSlash(rel), Blueprint: u.GetName(), Topology: raw})
	}
	return out
}

// readFrozenInput reads the frozen input: its first line is a comment naming
// the commit, every other line one Blueprint.
func readFrozenInput(t *testing.T) []fallbackBlueprint {
	t.Helper()
	data, err := os.ReadFile(fallbackNamesInput)
	if err != nil {
		t.Fatalf("read %s: %v", fallbackNamesInput, err)
	}
	var out []fallbackBlueprint
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		var b fallbackBlueprint
		if err := json.Unmarshal([]byte(line), &b); err != nil {
			t.Fatalf("%s: %v", fallbackNamesInput, err)
		}
		out = append(out, b)
	}
	if len(out) == 0 {
		t.Fatalf("%s holds no Blueprint", fallbackNamesInput)
	}
	return out
}

func fallbackRegions(n int) []string {
	if n == 1 {
		return []string{testRegionA}
	}
	return []string{testRegionA, testRegionB}
}

// fallbackRegionName is the region of a release as the golden file writes it:
// its position in the Environment (r1, r2), not the test's region id.
func fallbackRegionName(region string) string {
	switch region {
	case testRegionA:
		return "r1"
	case testRegionB:
		return "r2"
	}
	return "r?" + region
}

// fallbackGroup is the key of one rendering: Blueprint file, topology and the
// number of regions of the Environment.
func fallbackGroup(file string, choice bpv1alpha1.BcpTopology, n int) string {
	return fmt.Sprintf("%s\t%s\tregions=%d", file, choice, n)
}

// renderFallbackReleases renders one Blueprint the way the controller renders
// an Application created without targets, and returns its lines per group:
// `<name>@<region>:<role>` for each release, or `no release: <why>`.
func renderFallbackReleases(b fallbackBlueprint) map[string][]string {
	out := map[string][]string{}
	bpTopo := parseBlueprintTopology(b.object())
	if bpTopo == nil {
		return out
	}
	app := strings.TrimPrefix(b.Blueprint, "bp-")
	for _, n := range []int{1, 2} {
		regs := fallbackRegions(n)
		r := &Reconciler{Cfg: Config{Regions: regions.New(regs...)}}
		for _, choice := range bpTopo.Supported {
			g := fallbackGroup(b.File, choice, n)
			appTopo := topologyOverrideFromPlacement(string(choice), bpTopo)
			c, v, err := topo.ResolveTopology(appTopo, bpTopo, n)
			switch {
			case err != nil:
				out[g] = []string{"no release: topology not resolved"}
				continue
			case v == nil || v.Placement == nil || len(v.Placement.Clusters) == 0:
				out[g] = []string{"no release: no clusters"}
				continue
			}
			hrs, ferr := topo.FanoutHRs(topo.FanoutInputs{
				AppName: app, AppNamespace: "acme", Topology: c, Variant: v,
				Chart: b.Blueprint, RegionFor: r.regionFor(nil, regs),
			})
			if ferr != nil {
				out[g] = []string{"no release: fan-out refused"}
				continue
			}
			var lines []string
			for _, h := range hrs {
				l := h.GetLabels()
				lines = append(lines, fmt.Sprintf("%s@%s:%s", h.GetName(), fallbackRegionName(l[topo.LabelRegion]), l[topo.LabelRole]))
			}
			sort.Strings(lines)
			out[g] = lines
		}
	}
	return out
}

// TestFallbackReleaseNamesWrite is the generator of the frozen input and the
// golden file (see the head of this file). It does nothing unless
// FALLBACK_NAMES_EXTRACT_FROM names a directory holding the Blueprint files of
// the commit FALLBACK_NAMES_COMMIT names.
func TestFallbackReleaseNamesWrite(t *testing.T) {
	dir, commit := os.Getenv("FALLBACK_NAMES_EXTRACT_FROM"), os.Getenv("FALLBACK_NAMES_COMMIT")
	if dir == "" {
		t.Skip("FALLBACK_NAMES_EXTRACT_FROM is not set: the generator does not run")
	}
	if commit == "" {
		t.Fatal("FALLBACK_NAMES_COMMIT must name the commit the Blueprint files and this code come from")
	}
	bps := readBlueprintFiles(t, dir)
	in := []string{fmt.Sprintf("# spec.topology of every Blueprint file with a topology at commit %s, rendered by the code of that commit (NET-227); generator: fallback_release_names_generate_test.go", commit)}
	var golden []string
	for _, b := range bps {
		js, err := json.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		in = append(in, string(js))
		for g, lines := range renderFallbackReleases(b) {
			for _, l := range lines {
				golden = append(golden, g+"\t"+l)
			}
		}
	}
	sort.Strings(golden)
	if err := os.MkdirAll(filepath.Dir(fallbackNamesInput), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fallbackNamesInput, []byte(strings.Join(in, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fallbackNamesGolden, []byte(strings.Join(golden, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Logf("wrote %d Blueprints to %s and %d lines to %s", len(bps), fallbackNamesInput, len(golden), fallbackNamesGolden)
}
