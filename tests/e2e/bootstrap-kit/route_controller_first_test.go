package bootstrapkit

// On the third cloud the control plane reaches a pod on a worker only through
// a route that the pack's cloud controller writes. That controller is a
// prerequisite of the pod network, so the first-boot chain applies it in front
// of every consumer of the pod network. It once sat in the pack's overlay,
// behind them, and a fresh environment never came up.

import (
	"fmt"
	"strings"
	"testing"

	"sigs.k8s.io/kustomize/api/types"
)

// rcRelease is the release, and the chart source, that holds the route controller.
const rcRelease = "bp-aws-cloud-controller"

// rcReaches says whether the root child from depends on the child to, directly
// or through others.
func rcReaches(ks map[string]fluxKustomization, from, to string) bool {
	seen := map[string]bool{from: true}
	for todo := []string{from}; len(todo) > 0; todo = todo[1:] {
		for _, d := range ks[todo[0]].dependsOn {
			if d == to {
				return true
			}
			if !seen[d] {
				seen[d] = true
				todo = append(todo, d)
			}
		}
	}
	return false
}

// rcProblems returns what is wrong in the place of the route controller, given
// the graph of the root children and the objects each pack child renders.
func rcProblems(ks map[string]fluxKustomization, objects map[string][]map[string]any) []string {
	var out, holders []string
	for child, docs := range objects {
		for _, d := range docs {
			if d["kind"] == "HelmRelease" && ppGet(d, "metadata", "name") == rcRelease {
				holders = append(holders, child)
				if deps := ppGet(d, "spec", "dependsOn"); deps != nil {
					out = append(out, fmt.Sprintf("the release waits for other releases: %v", deps))
				}
			}
		}
	}
	if len(holders) != 1 {
		return append(out, fmt.Sprintf("the release is rendered by %v, want one root child", holders))
	}
	h := holders[0]
	if !ks[h].wait {
		out = append(out, h+" does not wait until the release is ready")
	}
	if !rcReaches(ks, "bootstrap-kit", h) {
		out = append(out, "bootstrap-kit does not depend on "+h)
	}
	for _, consumer := range []string{"bootstrap-kit", "bootstrap-seed"} {
		if _, ok := ks[consumer]; !ok {
			out = append(out, "no root child "+consumer)
		}
		if rcReaches(ks, h, consumer) {
			out = append(out, h+" depends on "+consumer+", whose pods need the routes")
		}
	}
	source := false
	for _, d := range objects[h] {
		source = source || d["kind"] == "HelmRepository" && ppGet(d, "metadata", "name") == rcRelease
		if api := fmt.Sprint(d["apiVersion"]); api != "v1" && !strings.Contains(api, ".toolkit.fluxcd.io/") {
			out = append(out, fmt.Sprintf("%s also applies a %v of %s, a kind the kit installs: the whole apply is refused until then", h, d["kind"], api))
		}
	}
	if !source {
		out = append(out, h+" does not apply the chart source of the release")
	}
	return out
}

func TestRouteControllerStartsBeforeItsConsumers(t *testing.T) {
	root := repoRoot(t)
	tree := ppRead(t)
	_, components := ppPackSpec(t)
	build := func(dir string, with []string) []map[string]any {
		docs, err := ppFluxBuild(ppMem(t, tree), "./"+ppProviders+"/aws"+dir, with, types.LoadRestrictionsNone)
		if err != nil {
			t.Fatalf("aws%s does not build: %v", dir, err)
		}
		return docs
	}
	objects := map[string][]map[string]any{
		"provider-pack":      build("", components),
		"provider-variables": build("/variables", nil),
	}
	checked := 0
	for _, dir := range rootFolders(t, root) {
		ks := rootKustomizations(t, root, dir)
		if _, kit := ks["bootstrap-kit"]; !kit {
			continue
		}
		checked++
		for _, p := range rcProblems(ks, objects) {
			t.Errorf("%s: %s", dir, p)
		}
	}
	if checked == 0 {
		t.Fatal("no root folder applies the kit")
	}

	// The check can fail: the old order, and each link broken.
	base := rootKustomizations(t, root, "clusters/_template/root/base-primary")
	old := map[string][]map[string]any{"provider-pack": append([]map[string]any(nil), objects["provider-pack"]...)}
	for _, d := range objects["provider-variables"] {
		child := "provider-variables"
		if ppGet(d, "metadata", "name") == rcRelease {
			child = "provider-pack"
		}
		old[child] = append(old[child], d)
	}
	if len(rcProblems(base, old)) == 0 {
		t.Error("the route controller in the overlay behind the kit is not found")
	}
	noWait := cloneKustomizations(base)
	pv := noWait["provider-variables"]
	pv.wait = false
	noWait["provider-variables"] = pv
	if len(rcProblems(noWait, objects)) == 0 {
		t.Error("a provider-variables that does not wait is not found")
	}
	cycle := cloneKustomizations(base)
	pv = cycle["provider-variables"]
	pv.dependsOn = append(append([]string(nil), pv.dependsOn...), "bootstrap-seed")
	cycle["provider-variables"] = pv
	if len(rcProblems(cycle, objects)) == 0 {
		t.Error("a route controller behind the seed job is not found")
	}
}
