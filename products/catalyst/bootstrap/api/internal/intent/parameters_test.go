package intent

import (
	"errors"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/validate"
)

// TestParametersAreJudgedByTheVersionTheApplicationNames: the cache holds the
// Blueprint at 1.3.0, which offers `replicas`, and the record of 1.2.0, which
// offered `size`. An Application of either version is judged by that version.
func TestParametersAreJudgedByTheVersionTheApplicationNames(t *testing.T) {
	_, c, d := newAppTest(t, nil)
	bp := blueprint("bp-wordpress", replicasAtMost(3))
	_ = unstructured.SetNestedField(bp.Object, "listed", "spec", "visibility")
	_ = unstructured.SetNestedSlice(bp.Object, []interface{}{map[string]interface{}{
		"versions": []interface{}{"1.2.0"},
		"configSchema": map[string]interface{}{"type": "object", "properties": map[string]interface{}{
			"size": map[string]interface{}{"type": "string"}}},
	}}, "status", validate.AcceptedSettings)
	c.set(bp)

	of := func(version string, params map[string]interface{}) *unstructured.Unstructured {
		o := app(t, "site")
		_ = unstructured.SetNestedField(o.Object, "bp-wordpress", "spec", "blueprintRef", "name")
		_ = unstructured.SetNestedField(o.Object, version, "spec", "blueprintRef", "version")
		_ = unstructured.SetNestedMap(o.Object, params, "spec", "parameters")
		return o
	}
	p := func(kv ...interface{}) map[string]interface{} {
		out := map[string]interface{}{}
		for i := 0; i < len(kv); i += 2 {
			out[kv[i].(string)] = kv[i+1]
		}
		return out
	}
	for name, tc := range map[string]struct {
		obj, stored *unstructured.Unstructured
		refused     string // the field, "" when it is taken
	}{
		"a setting of this version":                       {of("1.3.0", p("replicas", int64(2))), nil, ""},
		"a setting of the older version on this one":      {of("1.3.0", p("size", "l")), nil, "spec.parameters.size"},
		"the older version's own setting":                 {of("1.2.0", p("size", "l")), nil, ""},
		"a setting of this version on the older one":      {of("1.2.0", p("replicas", int64(2))), nil, "spec.parameters.replicas"},
		"another case of the name":                        {of("1.3.0", p("Replicas", int64(2))), nil, "spec.parameters.Replicas"},
		"a dot in the name":                               {of("1.3.0", p("replicas.max", int64(2))), nil, `spec.parameters.["replicas.max"]`},
		"a value the platform writes, typed by a person":  {of("1.3.0", p("bindings", p("a", "b"))), nil, "spec.parameters.bindings"},
		"an unnamed setting that stands unchanged":        {of("1.3.0", p("old", "x", "replicas", int64(2))), of("1.3.0", p("old", "x")), ""},
		"an unnamed setting that is changed":              {of("1.3.0", p("old", "y")), of("1.3.0", p("old", "x")), "spec.parameters.old"},
		"a version nobody recorded":                       {of("0.9.0", p("replicas", int64(2))), nil, "spec.blueprintRef.version"},
		"a changed setting of a version nobody recorded":  {of("0.9.0", p("a", "2")), of("0.9.0", p("a", "1")), "spec.blueprintRef.version"},
		"unchanged settings of a version nobody recorded": {of("0.9.0", p("a", "1")), of("0.9.0", p("a", "1")), ""},
		"a move to a version nobody recorded":             {of("0.9.0", p("a", "1")), of("1.3.0", p("a", "1")), "spec.blueprintRef.version"},
	} {
		err := CheckParameters(d, tc.obj, tc.stored)
		if tc.refused == "" {
			if err != nil {
				t.Errorf("%s: %v", name, err)
			}
			continue
		}
		var refusal *SchemaError
		if !errors.As(err, &refusal) || len(refusal.Errors) != 1 || refusal.Errors[0].Field != tc.refused {
			t.Errorf("%s: %v; want one refusal of %s", name, err, tc.refused)
		}
	}
	// On a version nobody recorded the platform goes on writing its own names,
	// and no other.
	was := of("0.9.0", p("a", "1"))
	if err := check(d, of("0.9.0", p("a", "1", "bindings", p("x", "y"))), was); err != nil {
		t.Errorf("a binding on a version nobody recorded: %v", err)
	}
	for _, now := range []map[string]interface{}{p("a", "2", "bindings", p("x", "y")), p("bindings", p("x", "y"))} {
		if err := check(d, of("0.9.0", now), was); err == nil {
			t.Errorf("%v on a version nobody recorded is taken", now)
		}
	}
	// What a later schema refuses stands while it is untouched.
	bad := of("1.3.0", p("replicas", int64(7)))
	if err := check(d, bad, of("1.3.0", p("replicas", int64(7)))); err != nil {
		t.Errorf("an untouched setting is refused: %v", err)
	}
	if err := check(d, of("1.3.0", p("replicas", int64(7), "bindings", p("x", "y"))), bad); err != nil {
		t.Errorf("a binding beside an untouched setting is refused: %v", err)
	}
	if err := check(d, of("1.3.0", p("replicas", int64(8))), bad); err == nil {
		t.Error("another value of a wrong type is taken")
	}
	// The platform's own write of the same value is known.
	if err := check(d, of("1.3.0", p("bindings", p("a", "b"))), nil); err != nil {
		t.Errorf("the platform's own write is refused: %v", err)
	}
}
