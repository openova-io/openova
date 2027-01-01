package catalog

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/validate"
)

const websiteDir = "../../../../../../platform/wordpress-tenant/"

func readYAML(t *testing.T, path string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := yaml.Unmarshal(raw, &out); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return out
}

// shown lists the settings the form shows: every one that is not hidden, and
// not inside a hidden object.
func shown(schema map[string]any, at string, out map[string]map[string]any) {
	props, _ := schema["properties"].(map[string]any)
	for name, raw := range props {
		field, _ := raw.(map[string]any)
		if field["x-catalyst-ui-hint"] == "hidden" {
			continue
		}
		path := strings.TrimPrefix(at+"."+name, ".")
		if field["type"] == "object" {
			shown(field, path, out)
			continue
		}
		out[path] = field
	}
}

// order is the parameters of an order that sets one value.
func order(path string, value any) map[string]any {
	keys := strings.Split(path, ".")
	for i := len(keys) - 1; i >= 0; i-- {
		value = map[string]any{keys[i]: value}
	}
	return value.(map[string]any)
}

func TestWebsiteOrderForm(t *testing.T) {
	spec, _ := readYAML(t, websiteDir+"blueprint.yaml")["spec"].(map[string]any)
	schema, _ := spec["configSchema"].(map[string]any)
	values := readYAML(t, websiteDir+"chart/values.yaml")
	const storage = "Database storage does not take this value. From 10Gi to 250Gi for each copy, a whole number followed by Gi. It can grow later and never shrink."
	type refused struct {
		value any
		says  string
	}
	settings := map[string]struct {
		taken   []any
		refused []refused
	}{
		"wordpress.replicas": {[]any{1, 8}, []refused{
			{0, "Copies of the website must be at least 1; you asked for 0."},
			{9, "Copies of the website can be at most 8; you asked for 9."},
			{1.5, "Copies of the website must be a whole number; you asked for 1.5."},
		}},
		"database.cluster.instances": {[]any{1, 5}, []refused{
			{0, "Database copies in each region must be at least 1; you asked for 0."},
			{6, "Database copies in each region can be at most 5; you asked for 6."},
		}},
		"database.cluster.storageSize": {[]any{"10Gi", "99Gi", "100Gi", "199Gi", "249Gi", "250Gi"}, []refused{
			{"9Gi", storage}, {"251Gi", storage}, {"260Gi", storage}, {"300Gi", storage}, {"1000Gi", storage},
			{"1Ti", storage}, {"010Gi", storage}, {"10", storage}, {"", storage},
		}},
	}

	form := map[string]map[string]any{}
	shown(schema, "", form)
	var got, want []string
	for path := range form {
		got = append(got, path)
	}
	for path := range settings {
		want = append(want, path)
	}
	sort.Strings(got)
	sort.Strings(want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("the form shows %v, want exactly the settings of a customer %v", got, want)
	}

	for path, c := range settings {
		field := form[path]
		if field["title"] == nil || field["description"] == nil {
			t.Errorf("%s: no title or no description", path)
		}
		var chart any = values
		for _, key := range strings.Split(path, ".") {
			chart = chart.(map[string]any)[key]
		}
		if fmt.Sprint(chart) != fmt.Sprint(field["default"]) {
			t.Errorf("%s: the form starts at %v, the chart at %v", path, field["default"], chart)
		}
		for _, value := range c.taken {
			if rep, err := validate.Parameters(schema, order(path, value)); err != nil || !rep.Valid {
				t.Errorf("%s = %v is within the limits and was refused: %v %v", path, value, rep.Refusal, err)
			}
		}
		for _, r := range c.refused {
			rep, err := validate.Parameters(schema, order(path, r.value))
			if err != nil || rep.Valid || rep.Refusal != r.says {
				t.Errorf("%s = %v: valid %v, says %q, %v\nwant %q", path, r.value, rep.Valid, rep.Refusal, err, r.says)
			}
		}
	}

	// What the platform sets is not shown and still checked, and an order that
	// sets nothing passes.
	if rep, _ := validate.Parameters(schema, order("database.topology.haInstances", 4)); rep.Valid {
		t.Error("database.topology.haInstances takes 4; the chart honours no more than three")
	}
	if rep, _ := validate.Parameters(schema, nil); !rep.Valid {
		t.Errorf("an order without a value is refused: %s", rep.Refusal)
	}
}
