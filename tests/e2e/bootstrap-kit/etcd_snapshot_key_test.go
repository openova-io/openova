package bootstrapkit

import (
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"

	"sigs.k8s.io/kustomize/api/types"
)

const (
	eskRelease = "bp-system-upgrade-controller"
	eskValues  = "values/provider-values-" + eskRelease + ".yaml"
)

// A control-plane node uploads its etcd snapshots with the key pair that first boot
// gave it, and K3s keeps that pair in a file of the node. Whether the pair is a
// credential of the cloud or one that the pack made for the object storage, a new one
// must reach every node before the old one ends (ADR-0060, decision 3). So each pack
// whose main.tf gives first boot such a pair, and whose kit installs the upgrade
// controller, renders the Plan etcd-snapshot-key through its values document, and
// renders none without it.
func TestEtcdSnapshotKeyPlanOnEveryPackWithAStorageKey(t *testing.T) {
	root, tree, helmBin := repoRoot(t), ppRead(t), sdHelm(t)
	_, components := ppPackSpec(t)
	accessKey := regexp.MustCompile(`(?m)^\s*object_storage_access_key\s*=\s*\S`)
	secretKey := regexp.MustCompile(`(?m)^\s*object_storage_secret_key\s*=\s*\S`)
	mains, err := filepath.Glob(filepath.Join(root, "infra", "providers", "*", "main.tf"))
	if err != nil {
		t.Fatal(err)
	}
	rendered := 0
	for _, file := range mains {
		pack := filepath.Base(filepath.Dir(file))
		if strings.HasPrefix(pack, "_") {
			continue
		}
		t.Run(pack, func(t *testing.T) {
			tf, err := os.ReadFile(filepath.Clean(file))
			if err != nil {
				t.Fatal(err)
			}
			access, secret := accessKey.Match(tf), secretKey.Match(tf)
			if access != secret {
				t.Fatalf("%s names half a key pair of the object storage: access key %v, secret key %v", file, access, secret)
			}
			overlay := ppProviders + "/" + pack
			kit := fbPath(map[string]any{"spec": map[string]any{"path": "./" + ppKit}}, pack)
			release := eskFind(t, tree, kit, nil, "HelmRelease", eskRelease)
			if release == nil {
				if _, ok := tree[overlay+"/"+eskValues]; ok {
					t.Errorf("%s holds %s, and its kit does not install %s", overlay, eskValues, eskRelease)
				}
				return
			}

			got := eskPlan(t, tree, helmBin, overlay, components, release)
			if (got != nil) != access {
				t.Fatalf("the object storage has a key pair: %v; the render of %s holds the Plan etcd-snapshot-key: %v; the switch is %s/%s",
					access, eskRelease, got != nil, overlay, eskValues)
			}
			if got == nil {
				return
			}
			rendered++
			nodes, err := json.Marshal(ppGet(got, "spec", "nodeSelector"))
			if err != nil {
				t.Fatal(err)
			}
			if want := `{"matchExpressions":[{"key":"node-role.kubernetes.io/control-plane","operator":"In","values":["true"]}]}`; string(nodes) != want {
				t.Errorf("the Plan runs on the nodes %s; want every control-plane node, %s", nodes, want)
			}
			if n := ppGet(got, "spec", "concurrency"); n != 1 {
				t.Errorf("the Plan changes %v nodes at a time; want one", n)
			}
			if fbStr(got, "spec", "channel") == "" {
				t.Error("the Plan has no channel: a new key would start no Job")
			}

			// The same render without the document: it alone switches the Plan on.
			kustomization := overlay + "/kustomization.yaml"
			text := string(tree[kustomization].Data)
			without := strings.Replace(text, "  - "+eskValues+"\n", "", 1)
			if without == text {
				t.Fatalf("%s does not list %s", kustomization, eskValues)
			}
			bare := maps.Clone(tree)
			bare[kustomization] = &fstest.MapFile{Data: []byte(without)}
			if eskPlan(t, bare, helmBin, overlay, components, release) != nil {
				t.Errorf("the Plan is rendered without %s: this test would not see it missing", eskValues)
			}
		})
	}
	if rendered == 0 {
		t.Error("no pack renders the Plan: this test read nothing")
	}
}

// eskFind is the object of a kind and name that the folder builds, or nil.
func eskFind(t *testing.T, tree fstest.MapFS, dir string, components []string, kind, name string) map[string]any {
	t.Helper()
	docs, err := ppFluxBuild(ppMem(t, tree), dir, components, types.LoadRestrictionsNone)
	if err != nil {
		t.Fatalf("%s: %v", dir, err)
	}
	for _, d := range docs {
		if fbStr(d, "kind") == kind && fbStr(d, "metadata", "name") == name {
			return d
		}
	}
	return nil
}

// eskPlan renders the chart of the release as helm-controller does, the documents of
// its valuesFrom first and its own values over them, and returns the Plan
// etcd-snapshot-key, or nil.
func eskPlan(t *testing.T, tree fstest.MapFS, helmBin, overlay string, components []string, release map[string]any) map[string]any {
	t.Helper()
	chart := filepath.Join(repoRoot(t), "platform", "system-upgrade-controller", "chart")
	args := []string{"template", fbStr(release, "spec", "releaseName"), chart, "--namespace", fbStr(release, "spec", "targetNamespace")}
	values := func(body string) {
		file := filepath.Join(t.TempDir(), "values.yaml")
		if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		args = append(args, "-f", file)
	}
	from, _ := ppGet(release, "spec", "valuesFrom").([]any)
	for _, f := range from {
		entry, _ := f.(map[string]any)
		doc := eskFind(t, tree, "./"+overlay, components, fbStr(entry, "kind"), fbStr(entry, "name"))
		if doc == nil {
			if entry["optional"] != true {
				t.Fatalf("%s builds no %s, which the release needs", overlay, fbStr(entry, "name"))
			}
			continue
		}
		values(fbStr(doc, "data", fbStr(entry, "valuesKey")))
	}
	own, err := json.Marshal(ppGet(release, "spec", "values"))
	if err != nil {
		t.Fatal(err)
	}
	values(pgwSubstitute(string(own), nil))

	out, err := exec.Command(helmBin, args...).CombinedOutput() //nolint:gosec // G204: the helm of the test, the chart of the tree
	if err != nil {
		t.Fatalf("helm %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	docs, err := ppDocs(out)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range docs {
		if fbStr(d, "kind") == "Plan" && fbStr(d, "metadata", "name") == "etcd-snapshot-key" {
			return d
		}
	}
	return nil
}
