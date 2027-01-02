package controller

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/validate"
)

// catalogBlueprints are the Blueprints of this checkout: every document of the
// kind in a blueprint.yaml under platform/ and products/.
func catalogBlueprints(t *testing.T) []*unstructured.Unstructured {
	t.Helper()
	var out []*unstructured.Unstructured
	for _, top := range []string{"platform", "products"} {
		err := filepath.WalkDir(filepath.Join("../../../../..", top), func(path string, e fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if e.Name() == "node_modules" {
				return filepath.SkipDir
			}
			if e.Name() != "blueprint.yaml" {
				return nil
			}
			raw, err := os.ReadFile(path) //nolint:gosec // a Blueprint of this repository
			if err != nil {
				return err
			}
			dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(raw), 4096)
			for {
				u := &unstructured.Unstructured{}
				if err := dec.Decode(&u.Object); errors.Is(err, io.EOF) {
					return nil
				} else if err != nil {
					return err
				}
				if u.GetKind() == "Blueprint" {
					out = append(out, u)
				}
			}
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(out) < 100 {
		t.Fatalf("only %d Blueprints were read", len(out))
	}
	return out
}

// closedObjects are the paths of the objects a schema describes and leaves
// closed, the root not among them.
func closedObjects(schema map[string]interface{}, path string) []string {
	var out []string
	props, _ := schema["properties"].(map[string]interface{})
	for name, v := range props {
		sub, _ := v.(map[string]interface{})
		inner, _ := sub["properties"].(map[string]interface{})
		if extra, set := sub["additionalProperties"]; strings.Contains(name, ".") || len(inner) == 0 || set && extra != false {
			continue
		}
		at := strings.TrimPrefix(path+"."+name, ".")
		out = append(append(out, at), closedObjects(sub, at)...)
	}
	return out
}

// Each Blueprint of the catalog gets a setting it does not name, over Git: the
// Application is refused, the setting is named and nothing is committed. Then
// inside each object its schema describes.
func TestEachBlueprintOfTheCatalogRefusesASettingItDoesNotName(t *testing.T) {
	for _, real := range catalogBlueprints(t) {
		name := real.GetName()
		version, _, _ := unstructured.NestedString(real.Object, "spec", "version")
		if version == "" {
			version = "0.1.0"
		}
		schema, _, _ := unstructured.NestedMap(real.Object, "spec", "configSchema")
		bp := makeBlueprint(name, version, schema, []string{"single-region"})
		if schema == nil { // not the open one the fixture would give it
			unstructured.RemoveNestedField(bp.Object, "spec", "configSchema")
		}
		for _, key := range []string{"visibility", "contextSchema"} {
			if v, ok, _ := unstructured.NestedFieldCopy(real.Object, "spec", key); ok {
				_ = unstructured.SetNestedField(bp.Object, v, "spec", key)
			}
		}
		fg := newFakeGitea()
		fg.orgsExist["acme"] = true
		r := newReconciler(t, fg, makeEnv("acme-prod", "acme", "prod"), makeOrg("acme"), bp,
			makeApp("acme", "web", "acme-prod", name, version, "single-region", []string{testRegionA}, map[string]interface{}{"notOffered": "x"}))
		dropRecord(t, r)
		reconcileFromCluster(t, r, "acme", "web")
		if phase, _, msg := readPhaseAndReason(t, readApp(t, r, "acme", "web")); phase != PhaseFailed || !strings.Contains(msg, `"notOffered"`) || len(fg.commits) != 0 {
			t.Errorf("%s: phase=%q message=%q commits=%d", name, phase, msg, len(fg.commits))
		}
		for _, at := range closedObjects(schema, "") {
			var params interface{} = map[string]interface{}{"notOffered": "x"}
			steps := strings.Split(at, ".")
			for i := len(steps) - 1; i >= 0; i-- {
				params = map[string]interface{}{steps[i]: params}
			}
			if u := validate.Unnamed(schema, params); len(u) != 1 || u[0] != at+".notOffered" {
				t.Errorf("%s: a setting in %s: %v", name, at, u)
			}
		}
	}
}
