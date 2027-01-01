package catalog

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/controllers/pkg/validate"
)

const (
	storeBlueprint = "../../../../../../platform/valkey-instance/blueprint.yaml"
	storeValues    = "../../../../../../platform/valkey-instance/chart/values.yaml"
)

// The order form of the key-value store takes what its chart can install and
// says for every other order which setting is wrong.
func TestStoreOrderForm(t *testing.T) {
	spec, _ := readYAML(t, storeBlueprint)["spec"].(map[string]any)
	schema, _ := spec["configSchema"].(map[string]any)
	const size = "Size of the volume does not take this value. Only for profile durable"
	const class = "Storage class of the volume does not take this value. Only for profile durable"
	for _, c := range []struct {
		name  string
		order string
		says  string // empty: taken
	}{
		{"nothing", `{}`, ""},
		{"the form as it opens", `{"profile":"cache","maxmemoryMiB":0,"volume":{"size":"","storageClass":""},"generatedSecrets":{"password":{"epoch":1}}}`, ""},
		{"cache, smallest", `{"profile":"cache","maxmemoryMiB":48}`, ""},
		{"largest memory", `{"maxmemoryMiB":65536}`, ""},
		{"durable alone", `{"profile":"durable"}`, ""},
		{"durable, smallest", `{"profile":"durable","maxmemoryMiB":48,"volume":{"size":"1Gi"}}`, ""},
		{"durable, largest volume", `{"profile":"durable","volume":{"size":"999Gi","storageClass":"fast.ssd-1"}}`, ""},
		{"largest epoch", `{"generatedSecrets":{"password":{"epoch":9999}}}`, ""},

		{"unknown profile", `{"profile":"both"}`, "Profile: "},
		{"an empty profile", `{"profile":""}`, "Profile: "},
		{"no profile but null", `{"profile":null}`, "Profile: "},
		{"memory of 47", `{"maxmemoryMiB":47}`, "Memory for data in MiB: must be >= 48 but found 47."},
		{"negative memory", `{"maxmemoryMiB":-1}`, "Memory for data in MiB: must be >= 48 but found -1."},
		{"too much memory", `{"maxmemoryMiB":65537}`, "Memory for data in MiB can be at most 65536; you asked for 65537."},
		{"broken memory", `{"maxmemoryMiB":100.5}`, "Memory for data in MiB must be a whole number; you asked for 100.5."},
		{"memory as text", `{"maxmemoryMiB":"512"}`, "Memory for data in MiB must be a whole number."},
		{"volume for cache", `{"profile":"cache","volume":{"size":"5Gi"}}`, size},
		{"volume without a profile", `{"volume":{"size":"5Gi"}}`, size},
		{"storage class for cache", `{"profile":"cache","volume":{"storageClass":"fast"}}`, class},
		{"volume in GB", `{"profile":"durable","volume":{"size":"5GB"}}`, size},
		{"volume without a unit", `{"profile":"durable","volume":{"size":"5"}}`, size},
		{"volume of 0", `{"profile":"durable","volume":{"size":"0Gi"}}`, size},
		{"volume of 1000Gi", `{"profile":"durable","volume":{"size":"1000Gi"}}`, size},
		{"volume with a second line", `{"profile":"durable","volume":{"size":"5Gi\nx: y"}}`, size},
		{"storage class that is no name", `{"profile":"durable","volume":{"storageClass":"Fast_SSD"}}`, class},
		{"epoch 0", `{"generatedSecrets":{"password":{"epoch":0}}}`, "Number of the password must be at least 1; you asked for 0."},
		{"epoch 10000", `{"generatedSecrets":{"password":{"epoch":10000}}}`, "Number of the password can be at most 9999; you asked for 10000."},

		{"misspelled memory", `{"maxmemoryMib":512}`, "'maxmemoryMib' not allowed"},
		{"an eviction rule", `{"maxmemoryPolicy":"allkeys-lfu"}`, "'maxmemoryPolicy' not allowed"},
		{"misspelled volume size", `{"profile":"durable","volume":{"Size":"5Gi"}}`, "'Size' not allowed"},
		{"a short password", `{"generatedSecrets":{"password":{"length":8}}}`, "'length' not allowed"},
		{"a copied password", `{"generatedSecrets":{"password":{"seedFrom":{"name":"mine","key":"weak"}}}}`, "'seedFrom' not allowed"},
		{"an empty password", `{"generatedSecrets":{"password":{"placeholder":true}}}`, "'placeholder' not allowed"},
		{"a second secret", `{"generatedSecrets":{"other":{"epoch":1}}}`, "'other' not allowed"},
		{"another image", `{"image":{"tag":"latest"}}`, "'image' not allowed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var order map[string]any
			if err := json.Unmarshal([]byte(c.order), &order); err != nil {
				t.Fatal(err)
			}
			rep, err := validate.Parameters(schema, order)
			if err != nil {
				t.Fatal(err)
			}
			if c.says == "" {
				if unnamed := validate.Unnamed(schema, "unlisted", order); !rep.Valid || len(unnamed) > 0 {
					t.Errorf("refused: %q, unnamed %v", rep.Refusal, unnamed)
				}
				return
			}
			if rep.Valid || !strings.Contains(rep.Refusal, c.says) {
				t.Errorf("valid %v, says %q, want %q", rep.Valid, rep.Refusal, c.says)
			}
		})
	}
}

// Every field of the order form is a value of the chart with the same default,
// and carries the title and the description a refusal is made of.
func TestStoreOrderFormIsTheChart(t *testing.T) {
	spec, _ := readYAML(t, storeBlueprint)["spec"].(map[string]any)
	schema, _ := spec["configSchema"].(map[string]any)
	form := map[string]map[string]any{}
	shown(schema, "", form)
	if len(form) != 5 {
		t.Errorf("the form shows %d fields, want 5: %v", len(form), form)
	}
	for path, field := range form {
		if field["title"] == nil || field["description"] == nil || field["default"] == nil {
			t.Errorf("%s: no title, no description or no default", path)
		}
		var chart any = readYAML(t, storeValues)
		for _, key := range strings.Split(path, ".") {
			object, _ := chart.(map[string]any)
			chart = object[key]
		}
		if chart == nil || fmt.Sprint(chart) != fmt.Sprint(field["default"]) {
			t.Errorf("%s: the form starts at %v, the chart at %v", path, field["default"], chart)
		}
	}
}
