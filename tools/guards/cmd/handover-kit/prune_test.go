package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fluxKs is a Flux Kustomization that applies the folder p from a source of kind: the
// OCIRepository catalog, the kit's own source, or the GitRepository openova, which the prune
// does not read (SOV-510).
func fluxKs(name, p, kind string) string {
	src := map[string]string{"OCIRepository": "catalog", "GitRepository": "openova"}[kind]
	return "---\napiVersion: kustomize.toolkit.fluxcd.io/v1\nkind: Kustomization\nmetadata:\n  name: " + name +
		"\n  namespace: flux-system\nspec:\n  path: " + p + "\n  sourceRef:\n    kind: " + kind + "\n    name: " + src + "\n"
}

// cmDoc is a plain ConfigMap.
func cmDoc(name string) string {
	return "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: " + name + "\n"
}

// pruneTree is a kit of two slot files: 01-keep.yaml stays, 02-gone.yaml goes. 02-gone.yaml
// applies the folders only (whose kustomization also lists ../deeper/x.yaml) and shared; a kept
// Flux Kustomization of root/ applies shared too, and kept-only/ is applied by nothing removed.
func pruneTree(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	put(t, root, kitDir+"/kustomization.yaml", "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n  - 01-keep.yaml\n  - 02-gone.yaml\n")
	put(t, root, kitDir+"/01-keep.yaml", slot("HelmRelease", "keep"))
	put(t, root, kitDir+"/02-gone.yaml", slot("HelmRelease", "gone")+fluxKs("only", "./clusters/_template/only", "OCIRepository")+
		fluxKs("shared-too", "clusters/_template/shared", "OCIRepository"))
	put(t, root, template+"/only/kustomization.yaml", "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n  - job.yaml\n  - ../deeper/x.yaml\n  - ../../../products/x/crd.yaml\n  - https://example.test/remote.yaml\n")
	put(t, root, template+"/only/job.yaml", cmDoc("job"))
	put(t, root, template+"/deeper/x.yaml", cmDoc("x"))
	put(t, root, template+"/shared/a.yaml", cmDoc("a"))
	put(t, root, template+"/root/root.yaml", fluxKs("shared", "./clusters/_template/shared", "OCIRepository"))
	put(t, root, template+"/kept-only/a.yaml", cmDoc("b"))
	put(t, root, "keep.txt", "# kept\n01-keep.yaml\n")
	return root
}

func pruneIn(root string) (int, string, string) {
	var out, errb bytes.Buffer
	code := runPrune(root, filepath.Join(root, "keep.txt"), &out, &errb)
	return code, out.String(), errb.String()
}

func TestPruneRemovesWhatOnlyRemovedSlotsName(t *testing.T) {
	root := pruneTree(t)
	code, out, errs := pruneIn(root)
	want := kitDir + "/02-gone.yaml\n" + template + "/deeper\n" + template + "/only\n"
	if code != 0 || out != want {
		t.Fatalf("exit %d, want 0; printed:\n%s\nwant:\n%s%s", code, out, want, errs)
	}
	// It removes nothing itself.
	if _, err := os.Stat(filepath.Join(root, template, "only", "job.yaml")); err != nil {
		t.Fatalf("-prune removed a file: %v", err)
	}
}

// A file a removed folder names, which a kept file names through a file that only removed files
// name, goes too: the closure runs until nothing changes.
func TestPruneRunsToClosure(t *testing.T) {
	root := pruneTree(t)
	put(t, root, template+"/only/kustomization.yaml", "resources:\n  - job.yaml\n  - ../mid\n")
	put(t, root, template+"/mid/kustomization.yaml", "resources:\n  - ../deeper/x.yaml\n")
	put(t, root, template+"/zz/kustomization.yaml", "resources:\n  - ../deeper/x.yaml\n")
	code, out, errs := pruneIn(root)
	// zz/ names deeper/x.yaml and stays (no removed file names zz), so deeper stays.
	want := kitDir + "/02-gone.yaml\n" + template + "/mid\n" + template + "/only\n"
	if code != 0 || out != want {
		t.Fatalf("exit %d; printed:\n%s\nwant:\n%s%s", code, out, want, errs)
	}
	put(t, root, template+"/zz/kustomization.yaml", "resources:\n  - ../mid\n")
	code, out, errs = pruneIn(root)
	// Now deeper/x.yaml is named by mid/ alone, which a kept file (zz/) names: all stay.
	want = kitDir + "/02-gone.yaml\n" + template + "/only\n"
	if code != 0 || out != want {
		t.Fatalf("exit %d; printed:\n%s\nwant:\n%s%s", code, out, want, errs)
	}
}

// An inline patch of a kept kustomization that sets the path of a Flux Kustomization names that
// folder, as the root overlays of the kit do.
func TestPruneFollowsAnInlinePatchOfAKeptFile(t *testing.T) {
	root := pruneTree(t)
	put(t, root, template+"/root/kustomization.yaml", "resources:\n  - root.yaml\npatches:\n"+
		"  - patch: '{apiVersion: kustomize.toolkit.fluxcd.io/v1, kind: Kustomization, metadata: {name: shared}, spec: {path: ./clusters/_template/only}}'\n")
	code, out, errs := pruneIn(root)
	want := kitDir + "/02-gone.yaml\n"
	if code != 0 || out != want {
		t.Fatalf("exit %d; printed:\n%s\nwant:\n%s%s", code, out, want, errs)
	}
}

// A reference a removed file holds and the prune cannot classify fails the prune; the same
// reference in a kept file does not.
func TestPruneRefusesWhatItCannotClassifyInARemovedFile(t *testing.T) {
	cases := []struct{ name, file, text, want string }{
		{"a source the prune does not read", kitDir + "/02-gone.yaml", fluxKs("o", "./clusters/_template/only", "GitRepository"),
			"takes spec.path \"./clusters/_template/only\" from the GitRepository openova"},
		{"a path with a variable that may lie in the kit", kitDir + "/02-gone.yaml", fluxKs("o", "./clusters/${FQDN}/x", "OCIRepository"),
			"a path with a variable that may lie in clusters/_template"},
		{"a path that holds the whole kit", kitDir + "/02-gone.yaml", fluxKs("o", "./", "OCIRepository"),
			"which holds the whole of clusters/_template"},
		{"a path the tree does not hold", kitDir + "/02-gone.yaml", fluxKs("o", "./clusters/_template/nowhere", "OCIRepository"),
			"names clusters/_template/nowhere, which the tree does not hold"},
		{"a chart from a source the prune does not read", kitDir + "/02-gone.yaml",
			"apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: h\nspec:\n  chart:\n    spec:\n      chart: ./c\n      sourceRef:\n        kind: Bucket\n        name: b\n",
			"the HelmRelease h takes its chart from the Bucket b"},
		{"a key of a kustomization whose files it does not follow, in a removed folder", template + "/only/kustomization.yaml",
			"resources:\n  - job.yaml\nconfigMapGenerator:\n  - name: g\n    files: [x.txt]\n",
			"clusters/_template/only/kustomization.yaml, which the prune removes, holds a reference the prune cannot classify: the kustomization clusters/_template/only/kustomization.yaml: the key configMapGenerator"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := pruneTree(t)
			text := c.text
			if c.file == kitDir+"/02-gone.yaml" {
				text = slot("HelmRelease", "gone") + fluxKs("only", "./clusters/_template/only", "OCIRepository") + c.text
			}
			put(t, root, c.file, text)
			code, out, errs := pruneIn(root)
			if code != 2 || !strings.Contains(errs, c.want) || out != "" {
				t.Fatalf("exit %d, want 2 with %q and nothing printed: %s%s", code, c.want, out, errs)
			}
		})
	}
	t.Run("the same in a kept file", func(t *testing.T) {
		root := pruneTree(t)
		put(t, root, template+"/root/other.yaml", fluxKs("o", "./clusters/_template/only", "GitRepository")+fluxKs("v", "./clusters/${FQDN}/x", "OCIRepository"))
		if code, out, errs := pruneIn(root); code != 0 || !strings.Contains(out, template+"/only\n") {
			t.Fatalf("exit %d, want 0 with only/ removed: %s%s", code, out, errs)
		}
	})
}

func TestPruneInputErrors(t *testing.T) {
	root := pruneTree(t)
	put(t, root, "keep.txt", "01-keep.yaml\n09-absent.yaml\n")
	if code, _, errs := pruneIn(root); code != 2 || !strings.Contains(errs, kitDir+"/09-absent.yaml: a slot file to keep is not in the tree") {
		t.Fatalf("exit %d, want 2 naming the absent slot file: %s", code, errs)
	}
	put(t, root, "keep.txt", "# none\n")
	if code, _, errs := pruneIn(root); code != 2 || !strings.Contains(errs, "names none") {
		t.Fatalf("exit %d, want 2 for an empty list: %s", code, errs)
	}
	var out, errb bytes.Buffer
	if code := runPrune(root, "", &out, &errb); code != 2 || !strings.Contains(errb.String(), "needs -keep") {
		t.Fatalf("exit %d, want 2 without -keep: %s", code, errb.String())
	}
}

// This tree, pruned to its own reduced kit: slot 12b is the one slot whose Flux Kustomization
// applies a folder of the kit (clusters/_template/sovereign-object). When the reduced kit leaves
// 12b out, that folder goes with it; when it keeps 12b, the folder stays. No kept slot file goes,
// and every path is of clusters/_template.
func TestPruneOfThisTree(t *testing.T) {
	top, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		t.Fatal(err)
	}
	root := strings.TrimSpace(string(top))
	text, err := generate(root)
	if err != nil {
		t.Fatal(err)
	}
	var keep []string
	for _, l := range strings.Split(text, "\n") {
		if i := strings.Index(l, kitDir+"/"); i >= 0 && strings.HasPrefix(l, "  - ") {
			keep = append(keep, l[i+len(kitDir)+1:])
		}
	}
	got, err := prunePaths(root, keep)
	if err != nil {
		t.Fatal(err)
	}
	gone := map[string]bool{}
	for _, p := range got {
		gone[p] = true
		if !strings.HasPrefix(p, template+"/") {
			t.Errorf("%s is not a path of %s", p, template)
		}
	}
	for _, k := range keep {
		if gone[kitDir+"/"+k] {
			t.Errorf("the kept slot file %s goes", k)
		}
	}
	keeps12b := false
	for _, k := range keep {
		keeps12b = keeps12b || k == "12b-sovereign-object.yaml"
	}
	if gone[template+"/sovereign-object"] == keeps12b {
		t.Fatalf("the reduced kit keeps slot 12b: %v; clusters/_template/sovereign-object goes: %v; printed:\n%s",
			keeps12b, gone[template+"/sovereign-object"], strings.Join(got, "\n"))
	}
}
