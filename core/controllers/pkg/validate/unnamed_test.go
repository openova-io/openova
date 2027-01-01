package validate

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func tree(t *testing.T, s string) map[string]interface{} {
	t.Helper()
	var out map[string]interface{}
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		t.Fatalf("%s: %v", s, err)
	}
	return out
}

func TestUnnamed(t *testing.T) {
	const nested = `{"type":"object","properties":{
		"replicas":{"type":"integer"},
		"gate":{"type":"object","properties":{"enabled":{"type":"boolean"}}},
		"labels":{"type":"object"},
		"extraEnv":{"type":"object","properties":{"A":{}},"additionalProperties":{"type":"string"}},
		"open":{"type":"object","properties":{"a":{}},"additionalProperties":true},
		"sites":{"type":"array","items":{"type":"object","properties":{"host":{"type":"string"}}}},
		"names":{"type":"array"}}}`
	cases := []struct {
		name, schema, visibility, params string
		want                             []string
	}{
		{"every name known", nested, "listed", `{"replicas":2,"gate":{"enabled":true},"sites":[{"host":"a"}]}`, nil},
		{"a name at the root", nested, "unlisted", `{"replicas":2,"image":{"tag":"x"}}`, []string{"image"}},
		{"a name inside an object", nested, "listed", `{"gate":{"enabled":true,"other":1}}`, []string{"gate.other"}},
		{"a name inside a list", nested, "listed", `{"sites":[{"host":"a"},{"host":"b","x":1}]}`, []string{"sites[1].x"}},
		{"an object without properties is passed on", nested, "listed", `{"labels":{"a":{"b":1}},"names":[{"c":1}]}`, nil},
		{"an object the author opened", nested, "listed", `{"extraEnv":{"B":"1"},"open":{"z":{"y":1}}}`, nil},
		{"several, sorted, the highest path only", nested, "listed", `{"z":{"a":1,"b":2},"gate":{"q":1},"a.b":1}`, []string{`["a.b"]`, "gate.q", "z"}},
		{"combined schemas count together", `{"type":"object","allOf":[{"properties":{"a":{}}},{"$ref":"#/$defs/x"}],"if":{"properties":{"a":{}}},"then":{"properties":{"c":{}}},"$defs":{"x":{"properties":{"b":{}}}}}`,
			"listed", `{"a":1,"b":1,"c":1,"d":1}`, []string{"d"}},
		{"one of two shapes", `{"properties":{"v":{"oneOf":[{"type":"string"},{"type":"object","properties":{"k":{}}}]}}}`, "listed", `{"v":{"k":1,"l":1}}`, []string{"v.l"}},
		{"a pattern names what it matches", `{"patternProperties":{"^x-":{}}}`, "listed", `{"x-a":1,"y":1}`, []string{"y"}},
		{"a root without properties names nothing", `{"type":"object"}`, "unlisted", `{"a":1}`, []string{"a"}},
		{"a root the author opened", `{"type":"object","additionalProperties":true}`, "listed", `{"a":1}`, nil},
		{"no schema, listed", `{}`, "listed", `{"a":1}`, []string{"a"}},
		{"no schema, not listed", `{}`, "unlisted", `{"a":1}`, nil},
		{"no schema, no visibility", `{}`, "", `{"a":1}`, nil},
		{"no parameters", `{}`, "listed", `{}`, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			params := tree(t, tc.params)
			got := Unnamed(tree(t, tc.schema), tc.visibility, params)
			if len(got) == 0 && len(tc.want) == 0 {
				return
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			for _, p := range got {
				if _, ok := AtPath(params, p); !ok {
					t.Errorf("AtPath cannot read %q, a path Unnamed returned", p)
				}
			}
		})
	}
}

// A schema that refers to itself ends.
func TestUnnamedSelfReference(t *testing.T) {
	schema := tree(t, `{"properties":{"n":{"$ref":"#"}},"allOf":[{"$ref":"#"}]}`)
	if got := Unnamed(schema, "listed", tree(t, `{"n":{"n":{"m":1}}}`)); !reflect.DeepEqual(got, []string{"n.n.m"}) {
		t.Fatalf("got %v", got)
	}
}

// What the platform writes is known by name, and only by that name: a value
// beside it is still unnamed.
func TestPlatformParameters(t *testing.T) {
	schema := tree(t, `{"properties":{"httpRoute":{"type":"object","properties":{"enabled":{}}}}}`)
	platform := PlatformParameters("bp-agenity", tree(t, `{"contextSchema":{"valuesKey":"databases"}}`))
	params := tree(t, `{"sovereignFqdn":"x","httpRoute":{"enabled":true,"hostnames":["a"],"other":1},
		"oidcGate":{"allowedGroups":["g"],"image":"i"},"bindings":{"db":{"a":1}},"databases":[{"name":"a"}]}`)
	want := []string{"httpRoute.other", "oidcGate.image"}
	if got := Unnamed(schema, "listed", params, platform); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got := Unnamed(schema, "listed", params); len(got) != 6 {
		t.Fatalf("without the platform's names: %v", got)
	}
}

func TestUnchanged(t *testing.T) {
	before := map[string]interface{}{"n": int64(9007199254740993), "two": int64(2), "m": map[string]interface{}{"a": "x"}, "l": []interface{}{"a", "b"}}
	for _, tc := range []struct {
		now  map[string]interface{}
		path string
		want bool
	}{
		{map[string]interface{}{"two": float64(2)}, "two", true},
		{map[string]interface{}{"two": "2"}, "two", false},
		{map[string]interface{}{"n": int64(9007199254740993)}, "n", true},
		{map[string]interface{}{"n": int64(9007199254740992)}, "n", false},
		{map[string]interface{}{"m": map[string]string{"a": "x"}}, "m", true},
		{map[string]interface{}{"m": map[string]string{"a": "x", "b": "y"}}, "m", false},
		{map[string]interface{}{"l": []string{"b", "a"}}, "l[0]", false},
		{map[string]interface{}{"other": nil}, "other", false},
	} {
		if got := Unchanged(before, tc.now, tc.path); got != tc.want {
			t.Errorf("%v at %s: %v", tc.now, tc.path, got)
		}
	}
}

func TestUnnamedMessage(t *testing.T) {
	if m := UnnamedMessage("bp-x", []string{"a.b"}); !strings.Contains(m, `the Blueprint bp-x has no parameter named "a.b"`) {
		t.Error(m)
	}
	if m := UnnamedMessage("bp-x", []string{"a", "b"}); !strings.Contains(m, `no parameters named "a", "b"`) {
		t.Error(m)
	}
}
