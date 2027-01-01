package productdoor

import (
	"encoding/json"
	"os"
	refl "reflect"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/validate"
)

// TestEveryValueOfAnOrderIsKnown: the application-controller refuses a
// parameter that neither the Blueprint's schema nor the platform's list names,
// so every value an order may carry is in one of the two.
func TestEveryValueOfAnOrderIsKnown(t *testing.T) {
	raw, err := os.ReadFile("../../../../../../platform/postgres/blueprint.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Spec map[string]interface{} `json:"spec"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	full := refl.New(refl.TypeOf(values{})).Elem()
	fill(full)
	body, err := json.Marshal(full.Interface())
	if err != nil {
		t.Fatal(err)
	}
	var params map[string]interface{}
	if err := json.Unmarshal(body, &params); err != nil {
		t.Fatal(err)
	}
	schema, _ := doc.Spec["configSchema"].(map[string]interface{})
	visibility, _ := doc.Spec["visibility"].(string)
	if len(params) != full.NumField() {
		t.Fatalf("the filled order has %d values of %d: %v", len(params), full.NumField(), params)
	}
	if u := validate.Unnamed(schema, visibility, params, validate.PlatformParameters("bp-postgres", doc.Spec)); len(u) > 0 {
		t.Errorf("an order may carry values that nothing names: %v", u)
	}
}

// fill gives every field of v a value that JSON does not leave out.
func fill(v refl.Value) {
	switch v.Kind() {
	case refl.Pointer:
		v.Set(refl.New(v.Type().Elem()))
		fill(v.Elem())
	case refl.Struct:
		for i := range v.NumField() {
			fill(v.Field(i))
		}
	case refl.Slice:
		v.Set(refl.MakeSlice(v.Type(), 1, 1))
		fill(v.Index(0))
	case refl.Map:
		v.Set(refl.MakeMap(v.Type()))
		v.SetMapIndex(refl.ValueOf("k"), refl.ValueOf("v"))
	case refl.String:
		v.SetString("x")
	case refl.Int:
		v.SetInt(1)
	case refl.Bool:
		v.SetBool(true)
	}
}
