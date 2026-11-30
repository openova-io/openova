package controller

// NET-227 — stripping the retired tier prefix from the cluster identifiers of
// the Blueprint data renames no release: a release keeps the name it HAS.
//
// The proof runs Reconcile with the fake Git server of the other tests, for
// every platform/*/blueprint.yaml and products/*/blueprint.yaml with a
// topology, every topology it supports, on an Environment of one and of two
// regions, as an Application created without placement targets (the signup
// funnel, the console dialog, the MCP tool):
//
//	A. TestFallbackReleaseNames_ExistingReleasesKeepTheirNames: the
//	   Application is first reconciled against the Blueprint data of the
//	   merge base (the frozen input), which must leave in the region files
//	   exactly the releases of the golden file — the releases the merge base
//	   renders (fallback_release_names_generate_test.go) — and record them in
//	   status.perCluster[]. Then the Blueprint takes the data of the tree and
//	   the Application is reconciled again: every name, region and role must
//	   equal the golden lines, with one exception that is a RULE, not a list:
//	   a region the old data named under several tiers (mgmt-A, dmz-A,
//	   rtz-A) keeps exactly its -rtz- release.
//	B. TestFallbackReleaseNames_FirstInstallIsRtz: nothing seeded, the data
//	   of the tree; every release is named `<app>-rtz-<letter>`.
//	C. TestStoredOldFormClustersKeepTheirDeclaredRoles: a list of clusters an
//	   Application stored before NET-227 (spec.placement.clusters in the old
//	   form, `[rtz-A, rtz-B]`) keeps the role the old data declared for each.

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	topo "github.com/openova-io/openova/core/controllers/application/internal/render"
	bpv1alpha1 "github.com/openova-io/openova/core/controllers/pkg/apis/blueprint/v1alpha1"
	"github.com/openova-io/openova/core/controllers/pkg/regions"
)

// releaseToken splits a release name `<app>-<tier>-<letter>` into its tier
// and region letter; ok is false for any other shape (a hashed long name).
func releaseToken(app, line string) (tier, letter string, ok bool) {
	name := line
	if i := strings.Index(name, "@"); i >= 0 {
		name = name[:i]
	}
	rest := strings.TrimPrefix(name, app+"-")
	if rest == name {
		return "", "", false
	}
	parts := strings.Split(rest, "-")
	if len(parts) != 2 || len(parts[1]) != 1 {
		return "", "", false
	}
	return parts[0], parts[1], true
}

// expectedFromGolden applies the one rule of the comparison: when the golden
// lines of a group name one region under several tiers, only the -rtz- lines
// of that group are expected; otherwise every golden line is. A group the
// golden file renders no release for (`no release: <why>`) expects none.
func expectedFromGolden(app string, lines []string) []string {
	if len(lines) == 1 && strings.HasPrefix(lines[0], "no release: ") {
		return nil
	}
	tiers := map[string]map[string]bool{}
	for _, l := range lines {
		if tier, letter, ok := releaseToken(app, l); ok {
			if tiers[letter] == nil {
				tiers[letter] = map[string]bool{}
			}
			tiers[letter][tier] = true
		}
	}
	several := false
	for _, ts := range tiers {
		if len(ts) > 1 {
			several = true
		}
	}
	if !several {
		return lines
	}
	var out []string
	for _, l := range lines {
		if tier, _, ok := releaseToken(app, l); ok && tier == "rtz" {
			out = append(out, l)
		}
	}
	return out
}

func readGolden(t *testing.T) map[string][]string {
	t.Helper()
	data, err := os.ReadFile(fallbackNamesGolden)
	if err != nil {
		t.Fatalf("read %s: %v", fallbackNamesGolden, err)
	}
	out := map[string][]string{}
	for _, line := range strings.Split(strings.TrimRight(string(data), "\n"), "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 4 {
			t.Fatalf("%s: line %q is not <file> <topology> regions=<n> <release>", fallbackNamesGolden, line)
		}
		g := strings.Join(f[:3], "\t")
		out[g] = append(out[g], f[3])
	}
	return out
}

// proofBlueprint is the Blueprint object of a Blueprint file: its name and
// topology, and the chart and source every Blueprint carries.
func proofBlueprint(b fallbackBlueprint) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("catalyst.openova.io/v1")
	u.SetKind("Blueprint")
	u.SetName(b.Blueprint)
	u.SetGeneration(1)
	u.Object["spec"] = map[string]interface{}{
		"version": "1.0.0",
		"card":    map[string]interface{}{"title": b.Blueprint},
		"manifests": map[string]interface{}{
			"chart":  b.Blueprint,
			"source": map[string]interface{}{"kind": "HelmRepository", "ref": "openova-catalog"},
		},
		"topology": runtime.DeepCopyJSONValue(b.Topology),
	}
	u.Object["status"] = map[string]interface{}{"ociDigest": "sha256:net227"}
	return u
}

// proofApp is the Application, the Reconciler and the fake Git server of one
// group: a Sovereign and an Environment of n regions, an Application of the
// Blueprint b that picks the topology choice and no placement targets.
type proofApp struct {
	r   *Reconciler
	fg  *fakeGitea
	app string
}

func newProofApp(t *testing.T, b fallbackBlueprint, choice bpv1alpha1.BcpTopology, n int) proofApp {
	t.Helper()
	app := strings.TrimPrefix(b.Blueprint, "bp-")
	env := makeEnv("acme-prod", "acme", "prod")
	picked := []string{testRegionA}
	if n == 2 {
		env = makeMultiRegionEnv("acme-prod", "acme", "prod")
		if choice != bpv1alpha1.BcpSingleton {
			picked = []string{testRegionA, testRegionB}
		}
	}
	a := makeApp("acme", app, "acme-prod", b.Blueprint, "1.0.0", string(choice), picked, nil)
	fg := newFakeGitea()
	fg.orgsExist["acme"] = true
	r := newReconciler(t, fg, a, env, makeOrg("acme"), proofBlueprint(b))
	r.Cfg.Regions = regions.New(fallbackRegions(n)...)
	// The peer region's observer is refused at once (no listener), so the
	// Serving probe of a second region does not wait for a name lookup.
	r.Cfg.PeerObserverURLTemplate = "http://127.0.0.1:1"
	return proofApp{r: r, fg: fg, app: app}
}

// reconcile runs one Reconcile on the stored Application and returns the
// releases of the fan-out in the region files, `<name>@<region>:<role>`
// sorted (the bare per-region release of a variant without clusters is not a
// fan-out release), or the reconcile error.
func (p proofApp) reconcile(t *testing.T) ([]string, error) {
	t.Helper()
	ctx := context.Background()
	got, err := p.r.Dynamic.Resource(ApplicationGVR).Namespace("acme").Get(ctx, p.app, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("fetch app: %v", err)
	}
	if err := p.r.Reconcile(ctx, got); err != nil {
		return nil, err
	}
	var lines []string
	for _, region := range p.r.Cfg.Regions.IDs() {
		for _, o := range regionFileObjs(t, p.fg, "acme", region, p.app) {
			l := o.GetLabels()
			if o.GetKind() != "HelmRelease" || l[topo.LabelCluster] == "" {
				continue
			}
			lines = append(lines, fmt.Sprintf("%s@%s:%s", o.GetName(), fallbackRegionName(region), l[topo.LabelRole]))
		}
	}
	sort.Strings(lines)
	return lines, nil
}

// setTopology gives the stored Blueprint the topology of b.
func (p proofApp) setTopology(t *testing.T, b fallbackBlueprint) {
	t.Helper()
	ctx := context.Background()
	cur, err := p.r.Dynamic.Resource(BlueprintGVR).Get(ctx, b.Blueprint, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("fetch Blueprint %s: %v", b.Blueprint, err)
	}
	if err := unstructured.SetNestedField(cur.Object, runtime.DeepCopyJSONValue(b.Topology), "spec", "topology"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.r.Dynamic.Resource(BlueprintGVR).Update(ctx, cur, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("update Blueprint %s: %v", b.Blueprint, err)
	}
}

func splitGroup(t *testing.T, g string) (string, bpv1alpha1.BcpTopology, int) {
	t.Helper()
	f := strings.Split(g, "\t")
	var n int
	if _, err := fmt.Sscanf(f[2], "regions=%d", &n); err != nil {
		t.Fatalf("group %q: %v", g, err)
	}
	return f[0], bpv1alpha1.BcpTopology(f[1]), n
}

func supports(b fallbackBlueprint, choice bpv1alpha1.BcpTopology) bool {
	bt := parseBlueprintTopology(b.object())
	return bt != nil && isSupportedChoice(choice, bt.Supported)
}

func isSupportedChoice(choice bpv1alpha1.BcpTopology, supported []bpv1alpha1.BcpTopology) bool {
	for _, s := range supported {
		if s == choice {
			return true
		}
	}
	return false
}

func TestFallbackReleaseNames_ExistingReleasesKeepTheirNames(t *testing.T) {
	golden := readGolden(t)
	old, tree := map[string]fallbackBlueprint{}, map[string]fallbackBlueprint{}
	for _, b := range readFrozenInput(t) {
		old[b.File] = b
	}
	for _, b := range readBlueprintFiles(t, fallbackNamesRepoRoot) {
		tree[b.File] = b
	}
	var groups []string
	for g := range golden {
		groups = append(groups, g)
	}
	sort.Strings(groups)
	compared, rows, gone := 0, 0, 0
	differFiles, differRows, differGroups := map[string]bool{}, 0, 0
	for _, g := range groups {
		file, choice, n := splitGroup(t, g)
		ob, okOld := old[file]
		nb, okTree := tree[file]
		if !okOld {
			t.Fatalf("%s: the golden file names %s, the frozen input does not", fallbackNamesGolden, file)
		}
		if !okTree || !supports(nb, choice) {
			gone++ // the Blueprint or the topology was removed: no release left to rename
			continue
		}
		p := newProofApp(t, ob, choice, n)
		seed, err := p.reconcile(t)
		want := expectedFromGolden(p.app, golden[g])
		seedWant := golden[g]
		if len(want) == 0 {
			seedWant = nil
		}
		if err != nil || strings.Join(seed, " ") != strings.Join(seedWant, " ") {
			t.Errorf("%s: the reconcile of the merge base's data is not the golden render:\n  want %v\n  got  %v (err %v)", g, seedWant, seed, err)
			continue
		}
		p.setTopology(t, nb)
		got, err := p.reconcile(t)
		compared++
		rows += len(want)
		if err != nil || strings.Join(got, " ") != strings.Join(want, " ") {
			differFiles[file] = true
			differGroups++
			for _, w := range want {
				if !containsString(got, w) {
					differRows++
				}
			}
			t.Errorf("%s: after the data lost the prefix:\n  want %v\n  got  %v (err %v)", g, want, got, err)
		}
	}
	if compared == 0 {
		t.Fatalf("no group of %s was compared", fallbackNamesGolden)
	}
	if differRows > 0 || len(differFiles) > 0 {
		t.Errorf("%d groups, %d golden rows, in %d Blueprint files are not kept after the data lost the prefix", differGroups, differRows, len(differFiles))
	}
	t.Logf("reconciled %d groups (%d golden rows) of %s; %d groups of removed Blueprints or topologies", compared, rows, fallbackNamesGolden, gone)
}

func TestFallbackReleaseNames_FirstInstallIsRtz(t *testing.T) {
	groups, releases := 0, 0
	for _, b := range readBlueprintFiles(t, fallbackNamesRepoRoot) {
		bt := parseBlueprintTopology(b.object())
		for _, n := range []int{1, 2} {
			for _, choice := range bt.Supported {
				p := newProofApp(t, b, choice, n)
				got, err := p.reconcile(t)
				if err != nil {
					t.Errorf("%s: reconcile: %v", fallbackGroup(b.File, choice, n), err)
					continue
				}
				groups++
				for _, l := range got {
					releases++
					cluster := ""
					name := l[:strings.Index(l, "@")]
					if tier, letter, ok := releaseToken(p.app, l); ok {
						cluster = tier + "-" + letter
					}
					if cluster == "" || !strings.HasPrefix(cluster, "rtz-") || name != p.app+"-"+cluster {
						t.Errorf("%s: %s is not %s-rtz-<letter>", fallbackGroup(b.File, choice, n), l, p.app)
					}
				}
			}
		}
	}
	if releases == 0 {
		t.Fatal("no release was rendered")
	}
	t.Logf("reconciled %d groups with nothing seeded: %d releases, every one <app>-rtz-<letter>", groups, releases)
}

// TestStoredOldFormClustersKeepTheirDeclaredRoles — an Application stored
// before NET-227 with spec.placement.clusters in the old form keeps the role
// the old data declared for each cluster, now that the data names `A`/`B`.
// For every variant of the frozen input with two or more clusters, the stored
// list is that variant's old list; want is the render of the old variant (the
// controller before NET-227: every stored cluster is a key of its roles), got
// the render of the tree's variant narrowed to the stored list.
func TestStoredOldFormClustersKeepTheirDeclaredRoles(t *testing.T) {
	tree := map[string]fallbackBlueprint{}
	for _, b := range readBlueprintFiles(t, fallbackNamesRepoRoot) {
		tree[b.File] = b
	}
	regs := fallbackRegions(2)
	r := &Reconciler{Cfg: Config{Regions: regions.New(regs...)}}
	render := func(b fallbackBlueprint, choice bpv1alpha1.BcpTopology, v *bpv1alpha1.TopologyVariant) string {
		hrs, err := topo.FanoutHRs(topo.FanoutInputs{
			AppName: strings.TrimPrefix(b.Blueprint, "bp-"), AppNamespace: "acme",
			Topology: choice, Variant: v, Chart: b.Blueprint, RegionFor: r.regionFor(nil, regs),
		})
		if err != nil {
			return "fan-out refused"
		}
		var parts []string
		for _, h := range hrs {
			l := h.GetLabels()
			parts = append(parts, fmt.Sprintf("%s@%s:%s", h.GetName(), fallbackRegionName(l[topo.LabelRegion]), l[topo.LabelRole]))
		}
		sort.Strings(parts)
		return strings.Join(parts, " ")
	}
	differ, rows, blueprints := 0, 0, map[string]bool{}
	for _, old := range readFrozenInput(t) {
		now, ok := tree[old.File]
		if !ok {
			continue
		}
		ot, nt := parseBlueprintTopology(old.object()), parseBlueprintTopology(now.object())
		if ot == nil || nt == nil {
			t.Errorf("%s: topology not readable", old.File)
			continue
		}
		for _, choice := range ot.Supported {
			ov, okOld := ot.PerTopology[choice]
			nv, okNew := nt.PerTopology[choice]
			if !okOld || !okNew || ov.Placement == nil || nv.Placement == nil || len(ov.Placement.Clusters) < 2 {
				continue
			}
			rows++
			stored := append([]string(nil), ov.Placement.Clusters...)
			want := render(old, choice, &ov)
			got := render(now, choice, narrowToStoredClusters(&nv, stored))
			if want != got {
				differ++
				blueprints[old.File] = true
				t.Errorf("%s %s stored %v:\n  want %s\n  got  %s", old.File, choice, stored, want, got)
			}
		}
	}
	if rows == 0 {
		t.Fatal("no stored list was rendered")
	}
	if differ > 0 {
		t.Errorf("%d stored lists of %d Blueprints lose a declared role", differ, len(blueprints))
	}
	t.Logf("rendered %d stored old-form lists", rows)
}
