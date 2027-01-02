package validate

import (
	"encoding/json"
	"sort"
	"strings"
	"testing"
)

func paths(leaves []Leaf) string {
	out := make([]string, 0, len(leaves))
	for _, l := range leaves {
		out = append(out, l.Path)
	}
	sort.Strings(out)
	return strings.Join(out, " ")
}

func digests(leaves []Leaf) map[string]bool {
	out := map[string]bool{}
	for _, l := range leaves {
		out[l.Digest] = true
	}
	return out
}

func TestLeaves(t *testing.T) {
	params := map[string]interface{}{
		"gateway":  map[string]interface{}{"host": "a.example", "parentRef": map[string]interface{}{}},
		"bindings": []interface{}{map[string]interface{}{"provider": "one"}, "two"},
		"none":     []interface{}{},
		"null":     nil,
		"a.b":      int64(1),
	}
	got := Leaves("bp-web", params)
	if p := paths(got); p != `["a.b"] bindings[0] bindings[1] gateway.host none null` {
		t.Errorf("leaves %s", p)
	}
	if len(digests(got)) != 6 {
		t.Errorf("%d digests of six values", len(digests(got)))
	}
	if Leaves("bp-web", nil) != nil || Leaves("bp-web", "text") != nil {
		t.Error("parameters that are no object have leaves")
	}
}

// One value has one digest, whoever wrote the number and wherever an element
// of a list stands; another name, another value and another Blueprint have
// their own.
func TestLeaves_DigestIsOfNameAndValue(t *testing.T) {
	one := func(blueprint string, params map[string]interface{}) string {
		t.Helper()
		l := Leaves(blueprint, params)
		if len(l) != 1 {
			t.Fatalf("%d leaves of %v", len(l), params)
		}
		return l[0].Digest
	}
	base := one("bp-web", map[string]interface{}{"n": int64(1000)})
	for name, same := range map[string]map[string]interface{}{
		"float": {"n": float64(1000)}, "written 1e3": {"n": json.Number("1e3")}, "written 1000.0": {"n": json.Number("1000.0")},
	} {
		if one("web", same) != base {
			t.Errorf("%s: another digest", name)
		}
	}
	for name, other := range map[string]string{
		"value":     one("bp-web", map[string]interface{}{"n": int64(1001)}),
		"type":      one("bp-web", map[string]interface{}{"n": "1000"}),
		"name":      one("bp-web", map[string]interface{}{"m": int64(1000)}),
		"list":      one("bp-web", map[string]interface{}{"n": []interface{}{int64(1000)}}),
		"blueprint": one("bp-other", map[string]interface{}{"n": int64(1000)}),
	} {
		if other == base {
			t.Errorf("another %s has the same digest", name)
		}
	}
	// The last digit of a large integer counts.
	if one("web", map[string]interface{}{"n": int64(9007199254740993)}) == one("web", map[string]interface{}{"n": int64(9007199254740992)}) {
		t.Error("two large integers have one digest")
	}
	a := Leaves("web", map[string]interface{}{"l": []interface{}{"x", "y"}})
	b := Leaves("web", map[string]interface{}{"l": []interface{}{"y"}})
	if !digests(a)[b[0].Digest] {
		t.Error("an element has another digest at another position")
	}
	// A dotted key is not the path it looks like.
	if one("web", map[string]interface{}{"a.b": "v"}) == one("web", map[string]interface{}{"a": map[string]interface{}{"b": "v"}}) {
		t.Error("the key a.b and the path a.b have one digest")
	}
	if BlueprintDigest("bp-web") != BlueprintDigest("web") || BlueprintDigest("web") == BlueprintDigest("other") {
		t.Error("the digest of a Blueprint is not its name's")
	}
}

func TestPlatformLeaves(t *testing.T) {
	schema := map[string]interface{}{"type": "object", "properties": map[string]interface{}{
		"title":   map[string]interface{}{"type": "string"},
		"gateway": map[string]interface{}{"type": "object", "properties": map[string]interface{}{"class": map[string]interface{}{"type": "string"}}},
		"sites": map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "object",
			"properties": map[string]interface{}{"name": map[string]interface{}{"type": "string"}}}},
	}}
	params := map[string]interface{}{
		"title":    "mine",
		"gateway":  map[string]interface{}{"class": "mine", "host": "platform", "hosts": "platform"},
		"bindings": []interface{}{map[string]interface{}{"provider": "platform"}},
		"sites":    []interface{}{map[string]interface{}{"name": "mine"}, map[string]interface{}{"name": "mine", "extra": "platform"}},
		"keycloak": map[string]interface{}{"realmURL": "platform", "clientID": "platform"},
	}
	got := PlatformLeaves("web", schema, VisibilityListed, params)
	if p := paths(got); p != "bindings[0] gateway.host gateway.hosts keycloak.clientID keycloak.realmURL sites[1]" {
		t.Errorf("platform leaves %s", p)
	}
	if l := PlatformLeaves("web", schema, "unlisted", map[string]interface{}{"title": "mine"}); l != nil {
		t.Errorf("a named parameter is the platform's: %v", l)
	}
	if l := PlatformLeaves("web", nil, "unlisted", params); l != nil {
		t.Errorf("a Blueprint without a schema that is not listed names nothing: %v", l)
	}
}

// A namespace holds no dot, so two Applications have two records.
func TestRecordName(t *testing.T) {
	if RecordName("a", "b.c") == RecordName("b", "c") || RecordName("acme", "web") != "application-record.acme.web" {
		t.Errorf("record name %s", RecordName("acme", "web"))
	}
}
