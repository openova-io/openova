package validate

import (
	"reflect"
	"testing"
)

func TestMergeJoinsAtEveryDepth(t *testing.T) {
	type m = map[string]interface{}
	for name, c := range map[string]struct{ base, over, want m }{
		"a nested setting keeps its siblings": {
			m{"db": m{"size": 1, "backup": m{"on": true, "keep": 7}}, "other": "x"},
			m{"db": m{"backup": m{"keep": 9}}},
			m{"db": m{"size": 1, "backup": m{"on": true, "keep": 9}}, "other": "x"},
		},
		"a list takes the whole place":             {m{"l": []interface{}{1, 2}}, m{"l": []interface{}{3}}, m{"l": []interface{}{3}}},
		"a null is a value, as Helm reads it":      {m{"db": m{"a": 1, "b": 2}}, m{"db": m{"a": nil}}, m{"db": m{"a": nil, "b": 2}}},
		"a scalar over an object":                  {m{"a": m{"b": 1}}, m{"a": "off"}, m{"a": "off"}},
		"an object over a scalar":                  {m{"a": "off"}, m{"a": m{"b": 1}}, m{"a": m{"b": 1}}},
		"an empty object takes nothing away":       {m{"a": m{"b": 1}}, m{"a": m{}}, m{"a": m{"b": 1}}},
		"keys that differ in case are two":         {m{"a": m{"b": 1}}, m{"A": m{"b": 2}}, m{"a": m{"b": 1}, "A": m{"b": 2}}},
		"a dot in a name is no path":               {m{"a": m{"b": 1}}, m{"a.b": 2}, m{"a": m{"b": 1}, "a.b": 2}},
		"nothing over nothing is an empty object":  {nil, nil, m{}},
		"a nil object over an object changes none": {m{"a": m{"b": 1}}, m{"a": m(nil)}, m{"a": m{"b": 1}}},
	} {
		if got := Merge(c.base, c.over); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

func TestMergeChangesNeitherArgument(t *testing.T) {
	base := map[string]interface{}{"a": map[string]interface{}{"b": map[string]interface{}{"c": 1}}}
	over := map[string]interface{}{"a": map[string]interface{}{"b": map[string]interface{}{"d": 2}}}
	Merge(base, over)
	if want := (map[string]interface{}{"a": map[string]interface{}{"b": map[string]interface{}{"c": 1}}}); !reflect.DeepEqual(base, want) {
		t.Errorf("base became %v", base)
	}
	if want := (map[string]interface{}{"a": map[string]interface{}{"b": map[string]interface{}{"d": 2}}}); !reflect.DeepEqual(over, want) {
		t.Errorf("over became %v", over)
	}
}
