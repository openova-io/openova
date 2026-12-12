package capability

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// fixedRule is the chart's refusal of a release with Contexts outside the namespace a value names.
var fixedRule = regexp.MustCompile(`\(ne \.Release\.Namespace \.Values\.([A-Za-z0-9_.]+)\)`)

// consumerRule is the chart's instance namespace: the value when set, else the release's own namespace.
var consumerRule = regexp.MustCompile(`default \.Release\.Namespace \.Values\.([A-Za-z0-9_.]+)`)

// valueAt reads a dotted path of a chart's values.yaml.
func valueAt(t *testing.T, values map[string]interface{}, path string) interface{} {
	t.Helper()
	var cur interface{} = values
	for _, k := range strings.Split(path, ".") {
		m, ok := cur.(map[string]interface{})
		if !ok {
			t.Fatalf("values path %s: %s is not a map", path, k)
		}
		cur = m[k]
	}
	return cur
}

// TestPlacementMatchesTheChart: for every implementation the registry declares, the declared namespace is
// the chart's own namespace rule. A fixed namespace is the default of the value the chart's helper compares
// the release namespace with; consumer is a chart whose instance defaults to the release's namespace and
// that refuses no namespace.
func TestPlacementMatchesTheChart(t *testing.T) {
	out, errs := Build(repoRoot, realSchema(t, SchemaPath))
	if len(errs) > 0 {
		t.Fatalf("Build errors: %v", errs)
	}
	idx, err := LoadIndex(out)
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, c := range idx.Capabilities() {
		for _, p := range idx.(*index).byName[c].Implementations {
			dir := filepath.Join(repoRoot, "platform", strings.TrimPrefix(p.Blueprint, "bp-"), "chart")
			helpers, err := os.ReadFile(filepath.Join(dir, "templates", "_helpers.tpl")) // #nosec G304 -- a chart of the repository
			if err != nil {
				t.Fatalf("%s: %v", p.Blueprint, err)
			}
			raw, err := os.ReadFile(filepath.Join(dir, "values.yaml")) // #nosec G304 -- a chart of the repository
			if err != nil {
				t.Fatalf("%s: %v", p.Blueprint, err)
			}
			var values map[string]interface{}
			if err := yaml.Unmarshal(raw, &values); err != nil {
				t.Fatalf("%s values.yaml: %v", p.Blueprint, err)
			}
			fixed := fixedRule.FindAllStringSubmatch(string(helpers), -1)
			if p.Shared() {
				if len(fixed) != 1 {
					t.Fatalf("%s declares namespace %s but its helper has %d namespace refusals, want 1", p.Blueprint, p.Namespace, len(fixed))
				}
				if got := valueAt(t, values, fixed[0][1]); got != p.Namespace {
					t.Fatalf("%s declares namespace %s; the chart fixes .Values.%s = %v", p.Blueprint, p.Namespace, fixed[0][1], got)
				}
				if p.SharedInstance == "" || p.Module == "" {
					t.Fatalf("%s: a fixed namespace needs sharedInstance and module: %+v", p.Blueprint, p)
				}
			} else {
				if len(fixed) != 0 {
					t.Fatalf("%s declares consumer but its helper refuses a namespace other than .Values.%s", p.Blueprint, fixed[0][1])
				}
				m := consumerRule.FindStringSubmatch(string(helpers))
				if m == nil {
					t.Fatalf("%s declares consumer but its helper does not default the instance to the release's namespace", p.Blueprint)
				}
				if got := valueAt(t, values, m[1]); got != "" && got != nil {
					t.Fatalf("%s declares consumer but .Values.%s defaults to %v", p.Blueprint, m[1], got)
				}
			}
			checked++
		}
	}
	if checked < 4 {
		t.Fatalf("checked %d implementations, want every one of the tree (4 or more)", checked)
	}
}

func TestPlacementLookup(t *testing.T) {
	idx, err := LoadIndex([]byte(`{"capabilities":[{"name":"object-storage","implementations":[
		{"blueprint":"bp-object-bucket","namespace":"seaweedfs","sharedInstance":"bp-object-bucket","module":"object-bucket"},
		{"blueprint":"bp-x","namespace":"consumer"}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	p, ok := idx.Placement("object-storage", "bp-object-bucket")
	if !ok || !p.Shared() || p.Module != "object-bucket" {
		t.Fatalf("bp-object-bucket: %+v %v", p, ok)
	}
	if p, ok := idx.Placement("object-storage", "bp-x"); !ok || p.Shared() {
		t.Fatalf("bp-x: %+v %v", p, ok)
	}
	if _, ok := idx.Placement("object-storage", "bp-y"); ok {
		t.Fatal("an undeclared Blueprint has no placement")
	}
}

func TestBuildRefusesAProviderWithoutPlacement(t *testing.T) {
	tree := goodTree()
	tree["platform/_capabilities/object-storage.yaml"] = strings.Replace(objectStorage,
		"    - {blueprint: bp-object-bucket, namespace: seaweedfs, sharedInstance: bp-object-bucket, module: object-bucket}\n", "", 1)
	_, errs := Build(writeTree(t, tree), realSchema(t, SchemaPath))
	if !strings.Contains(strings.Join(errs, "\n"), "bp-object-bucket provides object-storage but spec.implementations does not say where its instance lives") {
		t.Fatalf("errors: %v", errs)
	}
	tree["platform/_capabilities/object-storage.yaml"] = strings.Replace(objectStorage, "namespace: seaweedfs, sharedInstance: bp-object-bucket, module: object-bucket", "namespace: seaweedfs", 1)
	if _, errs := Build(writeTree(t, tree), realSchema(t, SchemaPath)); len(errs) == 0 {
		t.Fatal("a fixed namespace without sharedInstance and module passed the schema")
	}
}

// An instance in the module installs from a named chart repository, and a Context rule's epoch is a pattern.
func TestBuildRefusesAModuleInstanceWithoutARepositoryAndABrokenEpoch(t *testing.T) {
	tree := goodTree()
	placed := "namespace: seaweedfs, sharedInstance: bp-object-bucket, module: object-bucket"
	for _, c := range []struct{ set, want string }{
		{placed + ", instanceInModule: true", "bp-object-bucket names a chartRepository exactly when its instance is in the module"},
		{placed + ", contexts: {epoch: \"e[1-9\", list: buckets, namespaceValue: seaweedfs.namespace}", "bp-object-bucket: contexts.epoch is not a pattern"},
	} {
		tree["platform/_capabilities/object-storage.yaml"] = strings.Replace(objectStorage, placed, c.set, 1)
		if _, errs := Build(writeTree(t, tree), realSchema(t, SchemaPath)); !strings.Contains(strings.Join(errs, "\n"), c.want) {
			t.Fatalf("%s: errors %v, want %q", c.set, errs, c.want)
		}
	}
}
