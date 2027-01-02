package releasebuild

import (
	"context"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/release"
)

const mirrorPathKey = "REGISTRY_PATH_TOFU_PROVIDERS"

var mirrorTemplate = regexp.MustCompile(`\brepository_template\s*=\s*"([^"/]+)/([^"]+)"`)

// kitDocs reads the documents of a kit file as Flux applies them with vars.
func kitDocs(t *testing.T, file string, vars map[string]string) []map[string]interface{} {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(realTree, kitDir, filepath.FromSlash(file))) // #nosec G304 -- a kit file of the checkout under test
	if err != nil {
		t.Fatal(err)
	}
	text, err := substitute(stripCommentLines(string(b)), vars)
	if err != nil {
		t.Fatalf("%s: %v", file, err)
	}
	return yamlDocs(t, file, []byte(text))
}

func yamlDocs(t *testing.T, where string, text []byte) []map[string]interface{} {
	t.Helper()
	var out []map[string]interface{}
	for _, d := range splitDocs(text) {
		var o map[string]interface{}
		if err := yaml.Unmarshal(d, &o); err != nil {
			t.Fatalf("%s: %v", where, err)
		}
		if o != nil {
			out = append(out, o)
		}
	}
	return out
}

// at walks the maps of a document; a missing key gives nil.
func at(o interface{}, keys ...string) interface{} {
	for _, k := range keys {
		m, _ := o.(map[string]interface{})
		o = m[k]
	}
	return o
}

// cliConfigOf is the key .tofurc of the ConfigMap name in docs.
func cliConfigOf(t *testing.T, docs []map[string]interface{}, name string) string {
	t.Helper()
	for _, d := range docs {
		if at(d, "kind") == "ConfigMap" && at(d, "metadata", "name") == name {
			s, _ := at(d, "data", ".tofurc").(string)
			return s
		}
	}
	t.Fatalf("no ConfigMap %s", name)
	return ""
}

// The contract between the release, which writes the OpenTofu provider
// packages, and every configuration that reads them: tofu init asks for a
// package at exactly the path the release's list gives it, which the closure
// copy fills, and that is the path the origin publishes it at. It holds before
// and after the cutover, for a variables document that leaves the key at its
// default, one that writes it, and one written when the default was a former
// one: there the kit's own sovereign-release wins.
func TestEveryReaderOfTheProviderMirrorReadsTheListsPath(t *testing.T) {
	helm := helmTemplate("helm")
	if _, err := exec.LookPath("helm"); err != nil {
		t.Fatal("helm is not on PATH: the test renders with it")
	}
	sets, err := readValueSets(realTree, defaultValueSets)
	if err != nil {
		t.Fatal(err)
	}
	v, out := sets[0], t.TempDir()
	in := input{tree: realTree, commit: "test", version: "1.0.0", out: out}
	lay := &layout{dir: filepath.Join(out, "oci")}
	arts, err := providerPacks(realTree, v, in.version, lay, nil)
	if err != nil {
		t.Fatal(err)
	}
	var listed []string
	for _, a := range arts {
		if a.Kind == release.KindTofuProvider && !slices.Contains(listed, a.Path) {
			listed = append(listed, a.Path)
		}
	}
	if len(listed) == 0 {
		t.Fatal("the release lists no OpenTofu provider package")
	}
	if _, err := writeKit(in, lay, v, nil); err != nil {
		t.Fatal(err)
	}
	var generated struct{ Data map[string]string }
	if err := yaml.Unmarshal(readFile(filepath.Join(out, "kit", filepath.FromSlash(kitDir), "bootstrap-kit", "sovereign-release.yaml")), &generated); err != nil {
		t.Fatal(err)
	}
	chart := chartFolders(t)["bp-self-sovereign-cutover"]

	for _, doc := range []struct{ name, path string }{
		{"a document at the default", ""},
		{"a document that writes the key", v[mirrorPathKey]},
		{"a document of the first default", "tofu-providers"},
		{"a document of the default before two platforms", tofuDigestPath},
	} {
		for _, host := range []string{tofuOriginHost, "registry.alpha.example.org"} {
			t.Run(doc.name+", "+host, func(t *testing.T) {
				vars := map[string]string{}
				for k, val := range v {
					vars[k] = val
				}
				vars["REGISTRY_HOST"], vars["SOVEREIGN_FQDN"] = host, "alpha.example.org"
				delete(vars, mirrorPathKey)
				if doc.path != "" {
					vars[mirrorPathKey] = doc.path
				}
				for k, val := range generated.Data {
					vars[k] = val
				}
				readers := map[string]string{
					"the provider pod":        cliConfigOf(t, kitDocs(t, "infrastructure/providers/base/opentofu-cli-config.yaml", vars), "opentofu-cli-config"),
					"the credential rotation": cliConfigOf(t, kitDocs(t, "infrastructure/base/credential-rotation.yaml", vars), "credential-rotation-tofu-cli"),
					"the watch of the clouds": cliConfigOf(t, kitDocs(t, "infrastructure/base/cloud-watch.yaml", vars), "cloud-watch-tofu-cli"),
				}
				if host != tofuOriginHost { // the step runs once the Sovereign has its own registry
					readers["the step ownership-pivot"] = cliConfigOf(t, cutoverRender(t, helm, chart, vars), "cutover-step-03x-ownership-pivot")
				}
				for who, text := range readers {
					m := mirrorTemplate.FindStringSubmatch(text)
					if m == nil || m[1] != host {
						t.Errorf("%s names no mirror of %s:\n%s", who, host, text)
						continue
					}
					for _, p := range listed {
						parts := strings.Split(p, "/")
						n := len(parts)
						got := strings.NewReplacer("${namespace}", parts[n-2], "${type}", parts[n-1]).Replace(m[2])
						if got != p {
							t.Errorf("%s asks for %s; the release lists the package at %s", who, got, p)
						}
						if origin := tofuOriginPath + "/" + strings.Join(parts[n-2:], "/"); p != origin {
							t.Errorf("the release lists %s; the origin publishes it at %s", p, origin)
						}
					}
				}
				for _, d := range kitDocs(t, "bootstrap-kit/19-harbor.yaml", vars) {
					if at(d, "kind") != "HelmRelease" {
						continue
					}
					if got := at(d, "spec", "values", "registryProjects", "paths", "tofuProviders"); got != generated.Data[mirrorPathKey] {
						t.Errorf("slot 19 makes the project of %v; the packages lie under %s", got, generated.Data[mirrorPathKey])
					}
				}
			})
		}
	}
}

// The workflow publishes at the two paths the release builder asks: a package
// published elsewhere would let no release be cut.
func TestTheWorkflowPublishesWhereTheReleaseAsks(t *testing.T) {
	var wf struct {
		Jobs map[string]struct{ Env map[string]string }
	}
	if err := yaml.Unmarshal(readFile(filepath.Join(realTree, ".github", "workflows", "mirror-tofu-providers.yaml")), &wf); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{"MIRROR": tofuOriginPath, "DIGESTS": tofuDigestPath} {
		if got := wf.Jobs["publish"].Env[key]; got != tofuOriginHost+"/"+want {
			t.Errorf("the workflow's %s is %q, want %s/%s", key, got, tofuOriginHost, want)
		}
	}
}

// cutoverRender renders the cutover chart with the values of slot 06a.
func cutoverRender(t *testing.T, helm func(context.Context, string, string, string, string, string) ([]byte, error), chart string, vars map[string]string) []map[string]interface{} {
	t.Helper()
	for _, d := range kitDocs(t, "bootstrap-kit/06a-bp-self-sovereign-cutover.yaml", vars) {
		if at(d, "kind") != "HelmRelease" {
			continue
		}
		b, err := yaml.Marshal(at(d, "spec", "values"))
		if err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(t.TempDir(), "values.yaml")
		if err := os.WriteFile(file, b, 0o600); err != nil {
			t.Fatal(err)
		}
		text, err := helm(context.Background(), realKube(t), chart, "self-sovereign-cutover", "catalyst", file)
		if err != nil {
			t.Fatal(err)
		}
		return yamlDocs(t, chart, text)
	}
	t.Fatal("slot 06a holds no HelmRelease")
	return nil
}

// A later source of substituteFrom wins: every Flux Kustomization of the kit
// that reads the variables document and sovereign-release reads the document
// first, or an older document's path would win over the release's. The two that
// deliver the readers of the mirror and the one of the slots read both.
func TestTheReleaseWinsOverTheVariablesDocument(t *testing.T) {
	both := map[string]bool{}
	root := filepath.Join(realTree, filepath.FromSlash(kitDir))
	err := filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() || filepath.Ext(p) != ".yaml" {
			return err
		}
		b := readFile(p)
		if !strings.Contains(string(b), "name: sovereign-release") {
			return nil
		}
		for _, d := range yamlDocs(t, p, b) {
			list, _ := at(d, "spec", "postBuild", "substituteFrom").([]interface{})
			var names []string
			for _, s := range list {
				n, _ := at(s, "name").(string)
				names = append(names, n)
			}
			doc, rel := slices.Index(names, "sovereign-variables"), slices.Index(names, "sovereign-release")
			if doc < 0 || rel < 0 {
				continue
			}
			name, _ := at(d, "metadata", "name").(string)
			both[name] = true
			if rel < doc {
				t.Errorf("%s: %s reads sovereign-release before sovereign-variables", p, name)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"bootstrap-kit", "infrastructure-providers", "infrastructure-config"} {
		if !both[name] {
			t.Errorf("no Kustomization %s reads both sovereign-variables and sovereign-release: %v", name, both)
		}
	}
}
