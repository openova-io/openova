package suite

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// cldG01Kustomization returns a Kustomization of flux-system; ready "" leaves
// out the Ready condition.
func cldG01Kustomization(name, ready string, generation, observed int) kube.Object {
	conds := []any{}
	if ready != "" {
		conds = append(conds, map[string]any{"type": "Ready", "status": ready, "reason": "Reason" + ready})
	}
	return kube.Object{
		"metadata": map[string]any{"name": name, "namespace": "flux-system", "generation": float64(generation)},
		"status":   map[string]any{"observedGeneration": float64(observed), "conditions": conds, "lastAppliedRevision": "main@sha1:abc"},
	}
}

// cldG01Release returns a HelmRelease; suspend nil leaves spec.suspend out,
// owner "" the owner label, ready "" the Ready condition.
func cldG01Release(namespace, name string, suspend any, owner, ready string) kube.Object {
	spec := map[string]any{}
	if suspend != nil {
		spec["suspend"] = suspend
	}
	meta := map[string]any{"name": name, "namespace": namespace}
	if owner != "" {
		meta["labels"] = map[string]any{cldG01Owner: owner}
	}
	conds := []any{}
	if ready != "" {
		conds = append(conds, map[string]any{"type": "Ready", "status": ready, "reason": "Reason" + ready})
	}
	return kube.Object{"metadata": meta, "spec": spec, "status": map[string]any{"conditions": conds}}
}

// TestCLDG01Ready: every combination of the state of the two Kustomizations
// and of a release in flux-system; only both Ready at their current
// generation, with every release provider-pack applied Ready, passes.
func TestCLDG01Ready(t *testing.T) {
	states := map[string]func(name string) []kube.Object{
		"missing":       func(string) []kube.Object { return nil },
		"no condition":  func(n string) []kube.Object { return []kube.Object{cldG01Kustomization(n, "", 2, 2)} },
		"not Ready":     func(n string) []kube.Object { return []kube.Object{cldG01Kustomization(n, "False", 2, 2)} },
		"Ready, behind": func(n string) []kube.Object { return []kube.Object{cldG01Kustomization(n, "True", 3, 2)} },
		"Ready, no gen": func(n string) []kube.Object { return []kube.Object{cldG01Kustomization(n, "True", 0, 0)} },
		"Ready":         func(n string) []kube.Object { return []kube.Object{cldG01Kustomization(n, "True", 2, 2)} },
	}
	releases := map[string]struct {
		hrs  []kube.Object
		pass bool
	}{
		"none":                      {nil, true},
		"overlay release Ready":     {[]kube.Object{cldG01Release("flux-system", "bp-csi", nil, cldG01Overlay, "True")}, true},
		"overlay release failed":    {[]kube.Object{cldG01Release("flux-system", "bp-csi", nil, cldG01Overlay, "False")}, false},
		"overlay release no Ready":  {[]kube.Object{cldG01Release("flux-system", "bp-csi", nil, cldG01Overlay, "")}, false},
		"kit release failed":        {[]kube.Object{cldG01Release("flux-system", "bp-app", nil, "bootstrap-kit", "False")}, true},
		"unlabelled release failed": {[]kube.Object{cldG01Release("flux-system", "bp-app", nil, "", "False")}, true},
	}
	for pack, packObjs := range states {
		for kit, kitObjs := range states {
			for rel, r := range releases {
				ks := append(packObjs(cldG01Overlay), kitObjs("bootstrap-kit")...)
				ks = append(ks, cldG01Kustomization("sovereign-tls", "True", 1, 1))
				ev := Evidence{}
				err := cldG01Ready("region-a", ks, r.hrs, ev)
				want := pack == "Ready" && kit == "Ready" && r.pass
				if (err == nil) != want {
					t.Errorf("provider-pack %s, bootstrap-kit %s, %s: err = %v; want pass %t", pack, kit, rel, err, want)
				}
				for name, state := range map[string]string{cldG01Overlay: pack, "bootstrap-kit": kit} {
					if err != nil && state != "Ready" && !strings.Contains(err.Error(), name) {
						t.Errorf("provider-pack %s, bootstrap-kit %s, %s: %v does not name %s", pack, kit, rel, err, name)
					}
				}
				if err != nil && !r.pass && !strings.Contains(err.Error(), "the release bp-csi that provider-pack applied is not Ready") {
					t.Errorf("provider-pack %s, bootstrap-kit %s, %s: %v does not name the release", pack, kit, rel, err)
				}
			}
		}
	}
}

// TestCLDG01ReleaseInFrontOfTheKit: a release that provider-variables applied
// (the variables/ folder of a pack) is judged as one of provider-pack.
func TestCLDG01ReleaseInFrontOfTheKit(t *testing.T) {
	ks := []kube.Object{cldG01Kustomization(cldG01Overlay, "True", 2, 2), cldG01Kustomization("bootstrap-kit", "True", 2, 2)}
	for ready, want := range map[string]string{"True": "", "False": "the release bp-ccm that provider-variables applied is not Ready", "": "the release bp-ccm that provider-variables applied is not Ready"} {
		err := cldG01Ready("region-a", ks, []kube.Object{cldG01Release("flux-system", "bp-ccm", nil, cldG01Early, ready)}, Evidence{})
		if (err == nil) != (want == "") || (err != nil && !strings.Contains(err.Error(), want)) {
			t.Errorf("Ready=%q: err = %v; want %q", ready, err, want)
		}
	}
}

// TestCLDG01Named: a flag is provider-named only by a whole word, in both
// directions: a pack name or token inside a longer word of the flag does not
// count, nor does a word of the flag inside a longer token.
func TestCLDG01Named(t *testing.T) {
	words := map[string]bool{"alpha": true, "evs": true, "hcloudy": true}
	for flag, want := range map[string]bool{
		"ALPHA_HR_SUSPEND":     true,
		"EVS_HR_SUSPEND":       true,
		"X_EVS":                true,
		"ALPHABET_HR_SUSPEND":  false, // the pack name alpha inside the word alphabet
		"DEVS_HR_SUSPEND":      false, // the token evs inside the word devs
		"HCLOUD_HR_SUSPEND":    false, // the word hcloud inside the token hcloudy
		"SECONDARY_HR_SUSPEND": false,
	} {
		if got := cldG01Named(flag, words); got != want {
			t.Errorf("cldG01Named(%s) = %t; want %t", flag, got, want)
		}
	}
}

// TestCLDG01Suspended: every combination of a release's suspend value and
// what the kit holds for its namespace and name. Only a suspended release
// whose flag is provider-named, or a suspended release of an overlay, fails;
// the evidence says for every suspended release why it is suspended, and the
// six kinds read six different ways.
func TestCLDG01Suspended(t *testing.T) {
	kit := cldG01Kit{
		flags: map[string][]cldG01Flag{
			"flux-system/bp-named":   {{"SECONDARY_HR_SUSPEND", false}, {"ALPHA_HR_SUSPEND", true}},
			"flux-system/bp-role":    {{"SECONDARY_HR_SUSPEND", false}},
			"flux-system/bp-literal": {},
			"flux-system/bp-overlay": {},
		},
		overlay: map[string]string{"flux-system/bp-overlay": "alpha"},
	}
	kinds := map[string]struct {
		namespace, name, why string
		fails                bool
	}{
		"named":           {"flux-system", "bp-named", "by the provider-named flag ALPHA_HR_SUSPEND", true},
		"overlay":         {"flux-system", "bp-overlay", "a release of the overlay of alpha, which is always on", true},
		"role":            {"flux-system", "bp-role", "by the flag SECONDARY_HR_SUSPEND, which names no provider", false},
		"literal":         {"flux-system", "bp-literal", "by a literal of the kit", false},
		"not in the kit":  {"flux-system", "bp-app", "not a release of the kit", false},
		"other namespace": {"org-a", "bp-named", "not a release of the kit", false},
	}
	for kind, k := range kinds {
		for _, suspend := range []any{true, false, nil, "true"} {
			hrs := []kube.Object{cldG01Release(k.namespace, k.name, suspend, "", ""), cldG01Release("flux-system", "bp-other", nil, "", "")}
			ev := Evidence{}
			err := cldG01Suspended("region-a", hrs, kit, ev)
			on := suspend == true
			if want := on && k.fails; (err != nil) != want {
				t.Errorf("%s suspend %v: err = %v; want a failure %t", kind, suspend, err, want)
			}
			got := ev["suspended"].(map[string]string)
			id := k.namespace + "/" + k.name
			if on && got[id] != k.why {
				t.Errorf("%s suspend %v: evidence %q; want %q", kind, suspend, got[id], k.why)
			}
			if !on && len(got) != 0 {
				t.Errorf("%s suspend %v: evidence lists %v", kind, suspend, got)
			}
			if on && k.fails && (err == nil || !strings.Contains(err.Error(), id)) {
				t.Errorf("%s suspend %v: %v does not name %s", kind, suspend, err, id)
			}
		}
	}
	if err := cldG01Suspended("region-a", nil, kit, Evidence{}); err == nil || !strings.Contains(err.Error(), "lists no HelmRelease") {
		t.Errorf("a region with no HelmRelease must fail, got %v", err)
	}
}

// cldG01Repo writes a repository with packs and files below clusters/_template.
func cldG01Repo(t *testing.T, packs map[string]string, tree map[string]string) string {
	t.Helper()
	root := t.TempDir()
	write := func(rel, text string) {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, tokens := range packs {
		write("infra/providers/"+name+"/pack.yaml", "kind: ProviderPack\nspec:\n  leakTokens: "+tokens+"\n")
	}
	for rel, text := range tree {
		write(cldG01Tree+"/"+rel, text)
	}
	return root
}

func cldG01Doc(kind, name, suspend string) string {
	s := "apiVersion: x/v1\nkind: " + kind + "\nmetadata:\n  name: " + name + "\n  namespace: flux-system\n  labels:\n    name: not-this\nspec:\n  interval: 5m\n"
	if suspend != "" {
		s += "  suspend: " + suspend + "\n"
	}
	return s + "  values:\n    suspend: ${ALPHA_IN_VALUES}\n"
}

// TestCLDG01ReadKit reads a fixture: the flags of each release by namespace
// and name, whether each names a provider, and the releases of the overlays.
func TestCLDG01ReadKit(t *testing.T) {
	// ALPHA is provider-named by the pack's name alone: no token of a pack is alpha.
	packs := map[string]string{"alpha": "[alphacloud, hcloudy]", "beta": "[betacloud, evs]"}
	tree := map[string]string{
		"bootstrap-kit/a.yaml": "# a comment\n---\n" + cldG01Doc("HelmRelease", "bp-pack-name", "${ALPHA_HR_SUSPEND:=false}") +
			"---\n" + cldG01Doc("HelmRelease", "bp-token", "${EVS_HR_SUSPEND:=${SECONDARY_HR_SUSPEND:=false}}"),
		"bootstrap-kit/b.yaml": cldG01Doc("HelmRelease", "bp-role", "${SECONDARY_HR_SUSPEND:=false}") +
			"---\n" + cldG01Doc("HelmRelease", "bp-literal", "true") +
			"---\n" + cldG01Doc("HelmRelease", "bp-substring", "${HCLOUD_HR_SUSPEND:=false}") +
			"---\n" + cldG01Doc("CronJob", "not-a-release", "${ALPHA_HR_SUSPEND}"),
		"bootstrap-kit/50-beta-csi.yaml":        cldG01Doc("HelmRelease", "bp-beta-csi", ""),
		"bootstrap-kit/50-beta-csi-source.yaml": "apiVersion: x/v1\nkind: HelmRepository\nmetadata:\n  name: bp-beta-csi\n",
		"bootstrap-kit/notes.txt":               cldG01Doc("HelmRelease", "bp-not-yaml", "${ALPHA_X}"),
		"providers/beta/kustomization.yaml":     "# - ../../bootstrap-kit/b.yaml is a comment\nresources:\n  - ../../bootstrap-kit/50-beta-csi.yaml\n",
		"providers/alpha/kustomization.yaml":    "resources: []\n",
	}
	got, err := cldG01ReadKit(cldG01Repo(t, packs, tree))
	if err != nil {
		t.Fatal(err)
	}
	want := cldG01Kit{
		flags: map[string][]cldG01Flag{
			"flux-system/bp-pack-name": {{"ALPHA_HR_SUSPEND", true}},
			"flux-system/bp-token":     {{"EVS_HR_SUSPEND", true}, {"SECONDARY_HR_SUSPEND", false}},
			"flux-system/bp-role":      {{"SECONDARY_HR_SUSPEND", false}},
			"flux-system/bp-literal":   {},
			"flux-system/bp-substring": {{"HCLOUD_HR_SUSPEND", false}},
			"flux-system/bp-beta-csi":  {},
		},
		overlay: map[string]string{"flux-system/bp-beta-csi": "beta"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("kit = %+v; want %+v", got, want)
	}

	for name, c := range map[string]struct {
		root func() string
		want string
	}{
		"no checkout":           {func() string { return "" }, "no checkout"},
		"no pack":               {func() string { return cldG01Repo(t, nil, tree) }, "holds no provider pack"},
		"a pack without tokens": {func() string { return cldG01Repo(t, map[string]string{"alpha": ""}, tree) }, "no spec.leakTokens"},
		"a kit with no release": {func() string {
			return cldG01Repo(t, packs, map[string]string{"a.yaml": cldG01Doc("CronJob", "x", "")})
		}, "holds no HelmRelease"},
		"a kit that is not there": {func() string { return cldG01Repo(t, packs, nil) }, "no such file"},
		"an overlay entry that is not there": {func() string {
			bad := map[string]string{"bootstrap-kit/a.yaml": tree["bootstrap-kit/a.yaml"], "providers/beta/kustomization.yaml": "resources:\n  - ../../bootstrap-kit/gone.yaml\n"}
			return cldG01Repo(t, packs, bad)
		}, "an entry of the overlay"},
	} {
		if _, err := cldG01ReadKit(c.root()); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v; want one naming %q", name, err, c.want)
		}
	}
}

// cldG01ThisRepo is the root of this repository.
var cldG01ThisRepo = filepath.Join("..", "..", "..", "..", "..")

// TestCLDG01KitOfThisRepository reads the kit and the overlays of this
// repository. Since CLD-143 the one backup release, bp-velero, runs on every
// cloud, and the fork bp-velero-hcs is gone: no release of the kit is turned
// off by a provider-named flag. The one flag of bp-velero names no provider: it
// says that the installation has no store for a backup. The releases of the
// overlays carry no flag and are listed by the overlay of their pack, and a
// release of the region role is not provider-named.
func TestCLDG01KitOfThisRepository(t *testing.T) {
	kit, err := cldG01ReadKit(cldG01ThisRepo)
	if err != nil {
		t.Fatal(err)
	}
	if f, want := kit.flags["flux-system/bp-velero"], []cldG01Flag{{"BACKUP_HR_SUSPEND", false}}; !slices.Equal(f, want) {
		t.Errorf("flux-system/bp-velero: flags %v; want %v", f, want)
	}
	if f, ok := kit.flags["flux-system/bp-velero-hcs"]; ok {
		t.Errorf("flux-system/bp-velero-hcs is still a release of the kit, with the flags %v", f)
	}
	for id, f := range kit.flags {
		for _, x := range f {
			if x.named {
				t.Errorf("%s is suspended by the provider-named flag %s", id, x.name)
			}
		}
	}
	for id, pack := range map[string]string{
		"flux-system/bp-cluster-autoscaler-hcloud": "hetzner",
		"flux-system/bp-hcloud-ccm":                "hetzner",
		"flux-system/bp-hcloud-csi":                "hetzner",
		"flux-system/bp-huawei-evs-csi":            "huawei",
		"flux-system/bp-huawei-cloud-controller":   "huawei",
		"flux-system/bp-aws-ebs-csi":               "aws",
		"flux-system/bp-aws-cloud-controller":      "aws",
		"flux-system/bp-cluster-autoscaler-aws":    "aws",
		"flux-system/lvm-localpv":                  "given-server",
	} {
		if f, ok := kit.flags[id]; !ok || len(f) != 0 {
			t.Errorf("%s: flags %v (present %t); want none", id, f, ok)
		}
		if got := kit.overlay[id]; got != pack {
			t.Errorf("%s is a release of the overlay %q; want %q", id, got, pack)
		}
	}
	if len(kit.overlay) != 9 {
		t.Errorf("the overlays list %d releases: %v; want 9", len(kit.overlay), kit.overlay)
	}
	if f := kit.flags["flux-system/bp-catalyst-platform"]; len(f) == 0 || f[0].name != "SECONDARY_HR_SUSPEND" || f[0].named {
		t.Errorf("bp-catalyst-platform is read with the flags %v; want SECONDARY_HR_SUSPEND, not provider-named", f)
	}
	if len(kit.flags) < 50 {
		t.Errorf("the kit of this repository is read with %d HelmReleases; want 50 or more", len(kit.flags))
	}
}

// cldG01RootApplies returns "" when the root folder dir (absolute or
// relative) applies the Kustomization provider-pack: its resources list names
// provider-pack.yaml (root/base-primary), or a folder that does; and no line
// of its patches outside a comment names provider-pack.
func cldG01RootApplies(dir string, depth int) string {
	file := filepath.Join(dir, "kustomization.yaml")
	entries, err := cldG01Resources(file)
	if err != nil {
		return err.Error()
	}
	b, _ := os.ReadFile(filepath.Clean(file))
	in := false
	for _, line := range strings.Split(string(b), "\n") {
		switch {
		case line == "" || strings.HasPrefix(strings.TrimSpace(line), "#"):
		case line[0] != ' ' && line[0] != '-':
			in = strings.HasPrefix(line, "patches:")
		case in && strings.Contains(line, "name: "+cldG01Overlay):
			return file + " patches the Kustomization provider-pack"
		}
	}
	for _, e := range entries {
		if e == "provider-pack.yaml" {
			return ""
		}
		sub := filepath.Join(dir, filepath.FromSlash(e))
		if st, err := os.Stat(sub); err == nil && st.IsDir() && depth < 4 && cldG01RootApplies(sub, depth+1) == "" {
			return ""
		}
	}
	return file + " lists no provider-pack.yaml and no folder that does"
}

// TestCLDG01EveryRootAppliesTheProviderPack: the Kustomization the check
// asserts is a child of every root of first boot, read from each root's
// resources list (never from a comment), and no root deletes it with a patch.
func TestCLDG01EveryRootAppliesTheProviderPack(t *testing.T) {
	kit := filepath.Join(cldG01ThisRepo, cldG01Tree)
	roots := 0
	for _, pattern := range []string{"root/*/kustomization.yaml", "providers/*/root/*/kustomization.yaml"} {
		files, err := filepath.Glob(filepath.Join(kit, filepath.FromSlash(pattern)))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			roots++
			if why := cldG01RootApplies(filepath.Dir(f), 0); why != "" {
				t.Error(why)
			}
		}
	}
	if roots < 8 {
		t.Errorf("%d root folders; want the 6 of root/ and the 2 of the Hetzner overlay", roots)
	}
	// The same rule on folders of its own: a mention of base-primary in a
	// comment, a deleting patch, or a base without provider-pack.yaml fails.
	fixture := cldG01Repo(t, nil, map[string]string{
		"root/base-primary/kustomization.yaml": "resources:\n  - bootstrap-kit.yaml\n  - provider-pack.yaml\n",
		"root/base-bare/kustomization.yaml":    "resources:\n  - bootstrap-kit.yaml\n# - provider-pack.yaml\n",
		"root/good/kustomization.yaml":         "resources:\n  - ../base-primary\n",
		"root/comment/kustomization.yaml":      "# builds ../base-primary\nresources:\n  - ../base-bare\n",
		"root/patched/kustomization.yaml": "resources:\n  - ../base-primary\npatches:\n" +
			"  - patch: '{$patch: delete, kind: Kustomization, metadata: {name: provider-pack, namespace: flux-system}}'\n",
	})
	for name, want := range map[string]string{"good": "", "comment": "lists no provider-pack.yaml", "patched": "patches the Kustomization provider-pack", "base-bare": "lists no provider-pack.yaml"} {
		got := cldG01RootApplies(filepath.Join(fixture, cldG01Tree, "root", name), 0)
		if (want == "") != (got == "") || !strings.Contains(got, want) {
			t.Errorf("root %s: %q; want %q", name, got, want)
		}
	}
}

// TestCLDG01Check runs the check on two regions: region-a passes, region-b
// has provider-pack not Ready, a failed release of the overlay and a
// suspended release of the overlay.
func TestCLDG01Check(t *testing.T) {
	if _, ok := registry[cldG01ID].(cldG01Check); !ok || cldG01ID != "CLD-G01" {
		t.Fatalf("the registry must hold %s", cldG01ID)
	}
	root := cldG01Repo(t, map[string]string{"alpha": "[alpha]"}, map[string]string{
		"bootstrap-kit/a.yaml": cldG01Doc("HelmRelease", "bp-velero", "${ALPHA_HR_SUSPEND:=false}") +
			"---\n" + cldG01Doc("HelmRelease", "bp-console", "${SECONDARY_HR_SUSPEND:=false}"),
		"bootstrap-kit/50-csi.yaml":          cldG01Doc("HelmRelease", "bp-csi", ""),
		"providers/alpha/kustomization.yaml": "resources:\n  - ../../bootstrap-kit/50-csi.yaml\n",
	})
	lists := map[string]map[string][]kube.Object{
		"region-a": {
			cldG01Ks: {cldG01Kustomization(cldG01Overlay, "True", 1, 1), cldG01Kustomization("bootstrap-kit", "True", 4, 4)},
			cldG01HR: {cldG01Release("flux-system", "bp-velero", false, "bootstrap-kit", "True"), cldG01Release("flux-system", "bp-console", true, "bootstrap-kit", ""),
				cldG01Release("flux-system", "bp-csi", nil, cldG01Overlay, "True")},
		},
		"region-b": {
			cldG01Ks: {cldG01Kustomization(cldG01Overlay, "False", 1, 1), cldG01Kustomization("bootstrap-kit", "True", 4, 4)},
			cldG01HR: {cldG01Release("flux-system", "bp-velero", true, "bootstrap-kit", ""), cldG01Release("flux-system", "bp-console", true, "bootstrap-kit", ""),
				cldG01Release("flux-system", "bp-csi", true, cldG01Overlay, "False")},
		},
	}
	asked := []string{}
	c := cldG01Check{get: func(r kube.Region, _ context.Context, resource, namespace string, _ ...string) ([]kube.Object, error) {
		asked = append(asked, r.ID+" "+resource+" "+namespace)
		l, ok := lists[r.ID][resource]
		if !ok {
			return nil, errors.New("not served")
		}
		return l, nil
	}}
	r := runCheck(t, "cld-g01", c, &CheckContext{RepoRoot: root})
	// Step 1 of region-b names the Kustomization and the failed release of
	// the overlay; its step 2 names both suspended releases a provider turns off.
	want := [][]string{
		{"region region-b: provider-pack is not Ready", "the release bp-csi that provider-pack applied is not Ready"},
		{"region region-b: suspended HelmReleases that a provider turns off: [flux-system/bp-csi is a release of the overlay of alpha flux-system/bp-velero by ALPHA_HR_SUSPEND]"},
	}
	got := failedSteps(r)
	if len(got) != len(want) || len(r.run.Steps) != 4 {
		t.Fatalf("failed steps %q of %d steps; want %d of 4", got, len(r.run.Steps), len(want))
	}
	for i, step := range got {
		for _, w := range want[i] {
			if !strings.Contains(step, w) {
				t.Errorf("failed step %d = %q; want %q", i, step, w)
			}
		}
	}
	var reads []string
	for _, region := range []string{"region-a", "region-b"} {
		reads = append(reads, fmt.Sprintf("%s %s flux-system|%s %s flux-system|%s %s ", region, cldG01Ks, region, cldG01HR, region, cldG01HR))
	}
	if strings.Join(asked, "|") != strings.Join(reads, "|") {
		t.Errorf("reads %q; want %q", asked, reads)
	}
	// Without the checkout every region fails step 2, and step 1 still runs.
	r = runCheck(t, "cld-g01", c, &CheckContext{})
	if got := failedSteps(r); len(got) != 3 || !strings.Contains(got[0], "no checkout") || !strings.Contains(got[2], "no checkout") {
		t.Errorf("without a checkout: failed steps %q", got)
	}
}
