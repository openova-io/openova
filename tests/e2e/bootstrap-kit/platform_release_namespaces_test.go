package bootstrapkit

// Every kit that installs the platform release brings the namespaces the
// release writes into.
//
// bp-catalyst-platform installs into catalyst-system and renders objects into
// other namespaces too: the Role by which organization-controller reads the
// kubeconfigs of the other regions stands in the namespace catalyst. Helm
// creates the release's own namespace only; an object of any other namespace
// that does not exist fails the whole install ("namespaces ... not found").
// The Namespace catalyst was once declared in slot 06a, which the kit of the
// local pack leaves out: its platform release could not install.
//
// The test takes each kit under clusters/_template whose kustomization lists
// slot 13, renders the chart of the tree with the slot's own values, and wants
// for every namespace of the rendered objects a Namespace in the same kit.
// What needs none: the release's own namespace, the Namespaces the chart
// renders itself, and those every cluster has before the kit is applied
// (prnBeforeTheKit).
//
// What it does not see: an object a template renders only with values other
// than those of the fixture tests/fixtures/variables/today.env.

import (
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	sigsyaml "sigs.k8s.io/yaml"
)

const (
	prnChart = "bp-catalyst-platform"
	prnSlot  = "13-bp-catalyst-platform.yaml"
)

// prnBeforeTheKit are the namespaces that stand before the kit is applied:
// Kubernetes makes the first two, and the kit's own Flux runs in the third.
var prnBeforeTheKit = map[string]bool{"default": true, "kube-system": true, "flux-system": true}

// prnKits are the folders under clusters/_template whose kustomization.yaml
// lists slot 13.
func prnKits(t *testing.T, repo fs.FS) []string {
	t.Helper()
	var kits []string
	err := fs.WalkDir(repo, "clusters/_template", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() != "kustomization.yaml" {
			return err
		}
		raw, err := fs.ReadFile(repo, p)
		if err != nil {
			return err
		}
		var k struct {
			Resources []string `json:"resources"`
		}
		if err := sigsyaml.Unmarshal(raw, &k); err != nil {
			return err
		}
		for _, r := range k.Resources {
			if path.Base(r) == prnSlot {
				kits = append(kits, path.Dir(p))
				break
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return kits
}

// prnRender renders the tree's chart as the kit's HelmRelease installs it and
// returns the objects and the release's namespace.
func prnRender(t *testing.T, helmBin, chart string, kit []map[string]any) ([]map[string]any, string) {
	t.Helper()
	var release map[string]any
	for _, d := range kit {
		if kiString(d, "kind") == "HelmRelease" && kiString(d, "spec", "chart", "spec", "chart") == prnChart {
			release = d
		}
	}
	if release == nil {
		t.Fatalf("the kit holds no HelmRelease of %s", prnChart)
	}
	return kitRender(t, helmBin, release, chart, kit)
}

// kitRender renders the chart in folder dir as the given HelmRelease of the
// kit installs it and returns the objects and the release's namespace.
func kitRender(t *testing.T, helmBin string, release map[string]any, dir string, kit []map[string]any) ([]map[string]any, string) {
	t.Helper()
	name := kiString(release, "metadata", "name")
	values := map[string]any{}
	maps := map[string]string{}
	for _, d := range kit {
		if kiString(d, "kind") == "ConfigMap" {
			maps[kiString(d, "metadata", "name")] = kiString(d, "data", "values.yaml")
		}
	}
	// As Flux merges: the valuesFrom entries in their order, then spec.values;
	// a targetPath, which the cluster's Secrets fill, gets a stand-in.
	from, _ := kiAt(release, "spec.valuesFrom").([]any)
	for _, f := range from {
		if target := kiString(f, "targetPath"); target != "" {
			kiSet(values, target, ftbStandIn)
			continue
		}
		var m map[string]any
		if err := sigsyaml.Unmarshal([]byte(maps[kiString(f, "name")]), &m); err != nil {
			t.Fatalf("the values of ConfigMap %s: %v", kiString(f, "name"), err)
		}
		values = kiMerge(values, m)
	}
	inline, _ := kiAt(release, "spec.values").(map[string]any)
	values = kiMerge(values, ftbWithoutBareVariables(inline))
	raw, err := sigsyaml.Marshal(values)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "values.yaml")
	if werr := os.WriteFile(file, raw, 0o600); werr != nil {
		t.Fatal(werr)
	}
	namespace := kiString(release, "spec", "targetNamespace")
	docs, err := n184Render(helmBin, dir, kiString(release, "spec", "releaseName"), namespace, file)
	if err != nil {
		t.Fatalf("helm template of %s with the slot's values: %v", name, err)
	}
	return docs, namespace
}

func TestPlatformRelease_EveryKitBringsItsNamespaces(t *testing.T) {
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	bin, err := exec.LookPath(helmBin)
	if err != nil {
		t.Skipf("helm not on PATH (%v)", err)
	}
	root := repoRoot(t)
	repo := os.DirFS(root)
	chart := filepath.Join(root, "products", "catalyst", "chart")
	ensureChartDeps(t, bin, chart)
	vars := ksvFixture(t, root)

	kits := prnKits(t, repo)
	for _, want := range []string{"clusters/_template/bootstrap-kit", "clusters/_template/providers/local/kit"} {
		if !strings.Contains("\n"+strings.Join(kits, "\n")+"\n", "\n"+want+"\n") {
			t.Errorf("%s does not list %s any more: this test has lost a kit it judges", want, prnSlot)
		}
	}
	for _, dir := range kits {
		t.Run(dir, func(t *testing.T) {
			kit := meshKitDocs(t, repo, dir, vars)
			docs, own := prnRender(t, bin, chart, kit)
			made := map[string]bool{own: true}
			for _, d := range append(append([]map[string]any{}, kit...), docs...) {
				if kiString(d, "kind") == "Namespace" {
					made[kiString(d, "metadata", "name")] = true
				}
			}
			writes := map[string][]string{}
			for _, d := range docs {
				if ns := kiString(d, "metadata", "namespace"); ns != "" && ns != own {
					writes[ns] = append(writes[ns], kiString(d, "kind")+"/"+kiString(d, "metadata", "name"))
				}
			}
			if len(writes["catalyst"]) == 0 {
				t.Error("the release renders nothing into the namespace catalyst: either the render lost organization-controller's Role, or this floor of the test must go")
			}
			names := make([]string, 0, len(writes))
			for ns := range writes {
				names = append(names, ns)
			}
			sort.Strings(names)
			for _, ns := range names {
				t.Logf("namespace %s: %s", ns, strings.Join(writes[ns], ", "))
				if !made[ns] && !prnBeforeTheKit[ns] {
					t.Errorf("%s writes into the namespace %s (%s), and no file of %s declares that Namespace: the install fails there; declare it in %s, which every such kit holds",
						prnChart, ns, strings.Join(writes[ns], ", "), dir, prnSlot)
				}
			}
		})
	}
}
