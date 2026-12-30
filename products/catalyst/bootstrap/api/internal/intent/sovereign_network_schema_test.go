package intent

import (
	"encoding/json"
	"io/fs"
	"os"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/pruning"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

// publishedEntries is the regions[] entry of the network registry that each
// pair pack publishes. The packs' own cross-feed tests hold these files to
// their real output, so a field a pack adds arrives here with it.
const publishedEntries = "infra/providers/_shared/testdata/*-entry.json"

// sovereignStructural reads the Sovereign's definition file and returns the
// schema the API server prunes a Sovereign object with.
func sovereignStructural(t *testing.T, root fs.FS) *structuralschema.Structural {
	t.Helper()
	b, err := fs.ReadFile(root, "products/catalyst/chart/crds/sovereign.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.UnmarshalStrict(b, &crd); err != nil {
		t.Fatal(err)
	}
	for _, v := range crd.Spec.Versions {
		if !v.Storage {
			continue
		}
		var internal apiextensions.JSONSchemaProps
		if err := apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(v.Schema.OpenAPIV3Schema, &internal, nil); err != nil {
			t.Fatal(err)
		}
		s, err := structuralschema.NewStructural(&internal)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	t.Fatal("the Sovereign's definition has no storage version")
	return nil
}

// sovereignWithRegion is a Sovereign whose status.network has the one region.
func sovereignWithRegion(region map[string]any) map[string]any {
	return map[string]any{
		"apiVersion": "catalyst.openova.io/v1alpha1",
		"kind":       "Sovereign",
		"metadata":   map[string]any{"name": "sample"},
		"spec":       map[string]any{"fqdn": "sample.example.org"},
		"status": map[string]any{"network": map[string]any{
			"podSupernet":        "10.40.0.0/13",
			"mtu":                int64(1420),
			"regionSeparation":   "site",
			"controlPlaneAccess": map[string]any{"adminCIDRs": []any{}, "provisionerCIDRs": []any{}},
			"regions":            []any{region},
		}},
	}
}

// networkErrors prunes the object as the API server does before it stores it,
// and returns the fields it drops and the errors of status.network.
func networkErrors(t *testing.T, s *structuralschema.Structural, obj map[string]any) (dropped, invalid []string) {
	t.Helper()
	before := (&unstructured.Unstructured{Object: obj}).DeepCopy().Object
	dropped = pruning.PruneWithOptions(obj, s, true, structuralschema.UnknownFieldPathOptions{TrackUnknownFieldPaths: true})
	if (len(dropped) == 0) != reflect.DeepEqual(before, obj) {
		t.Fatalf("the pruning names the dropped fields %v, the object says otherwise", dropped)
	}
	for _, e := range Validate(&unstructured.Unstructured{Object: obj}) {
		if strings.HasPrefix(e.Field, "status.network") {
			invalid = append(invalid, e.Error())
		}
	}
	return dropped, invalid
}

// TestSovereignKeepsThePublishedNetworkRegistry fails when a pack publishes a
// field of a region that the Sovereign's definition does not know. The API
// server drops such a field from status.network without an error, so the
// object never equals the registry it was written from. TestSchemasMatchSources
// cannot see this: it compares the bundle with the definition, and both lack
// the field.
func TestSovereignKeepsThePublishedNetworkRegistry(t *testing.T) {
	root := os.DirFS(repoRoot)
	s := sovereignStructural(t, root)
	files, err := fs.Glob(root, publishedEntries)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) < 2 {
		t.Fatalf("%s matches %v, want the entry of each pair pack", publishedEntries, files)
	}
	for _, f := range files {
		t.Run(f, func(t *testing.T) {
			entry := func() map[string]any {
				b, err := fs.ReadFile(root, f)
				if err != nil {
					t.Fatal(err)
				}
				u := map[string]any{}
				if err := json.Unmarshal(b, &u); err != nil {
					t.Fatal(err)
				}
				return u
			}
			if _, ok := entry()["siteTunnel"].(map[string]any); !ok {
				t.Fatal("the published entry has no siteTunnel: the case this test holds is gone")
			}
			if dropped, invalid := networkErrors(t, s, sovereignWithRegion(entry())); len(dropped)+len(invalid) > 0 {
				t.Errorf("the API server would drop %v and refuse %v: add the field to products/catalyst/chart/crds/sovereign.yaml", dropped, invalid)
			}

			// An object written before the field existed stays valid.
			old := entry()
			delete(old, "siteTunnel")
			if dropped, invalid := networkErrors(t, s, sovereignWithRegion(old)); len(dropped)+len(invalid) > 0 {
				t.Errorf("an entry without siteTunnel: dropped %v, refused %v", dropped, invalid)
			}

			// Without any one of its fields the site tunnel is refused.
			for k := range entry()["siteTunnel"].(map[string]any) {
				broken := entry()
				delete(broken["siteTunnel"].(map[string]any), k)
				if _, invalid := networkErrors(t, s, sovereignWithRegion(broken)); len(invalid) == 0 {
					t.Errorf("a siteTunnel without %s is accepted", k)
				}
			}

			// The next field a pack publishes and the definition lacks is named,
			// in the entry and inside its objects.
			next := entry()
			next["nextField"] = "x"
			next["siteTunnel"].(map[string]any)["nextField"] = "x"
			dropped, _ := networkErrors(t, s, sovereignWithRegion(next))
			want := []string{"status.network.regions[0].nextField", "status.network.regions[0].siteTunnel.nextField"}
			if !reflect.DeepEqual(dropped, want) {
				t.Errorf("unknown fields: dropped %v, want %v", dropped, want)
			}
		})
	}
}
