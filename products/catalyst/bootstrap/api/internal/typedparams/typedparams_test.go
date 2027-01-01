package typedparams

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func web(visibility string) Blueprint {
	return Of(map[string]interface{}{"spec": map[string]interface{}{
		"visibility": visibility,
		"configSchema": map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"title": map[string]interface{}{"type": "string"},
				"image": map[string]interface{}{"type": "object", "properties": map[string]interface{}{"tag": map[string]interface{}{"type": "string"}}},
			},
		},
	}})
}

func TestJudge(t *testing.T) {
	standing := &unstructured.Unstructured{Object: map[string]interface{}{"spec": map[string]interface{}{
		"blueprintRef": map[string]interface{}{"name": "bp-web"},
		"parameters":   map[string]interface{}{"title": "a", "extra": map[string]interface{}{"n": int64(2)}, "big": int64(9007199254740993)},
	}}}
	other := standing.DeepCopy()
	_ = unstructured.SetNestedField(other.Object, "bp-other", "spec", "blueprintRef", "name")
	for name, tc := range map[string]struct {
		typed    map[string]interface{}
		standing *unstructured.Unstructured
		refused  string
	}{
		"named":                     {map[string]interface{}{"title": "b", "image": map[string]interface{}{"tag": "2"}}, nil, ""},
		"unnamed at the root":       {map[string]interface{}{"securityContext": map[string]interface{}{"privileged": true}}, nil, `"securityContext"`},
		"unnamed below a named one": {map[string]interface{}{"image": map[string]interface{}{"repository": "x"}}, nil, `"image.repository"`},
		"another type":              {map[string]interface{}{"title": 7}, nil, "title"},
		"sent back unchanged":       {map[string]interface{}{"title": "b", "extra": map[string]interface{}{"n": 2}}, standing, ""},
		"unnamed one changed":       {map[string]interface{}{"extra": map[string]interface{}{"n": 3}}, standing, `"extra"`},
		"unnamed one grown":         {map[string]interface{}{"extra": map[string]interface{}{"n": 2, "m": 1}}, standing, `"extra"`},
		"unnamed one moved":         {map[string]interface{}{"extra2": map[string]interface{}{"n": 2}}, standing, `"extra2"`},
		"last digit changed":        {map[string]interface{}{"big": int64(9007199254740992)}, standing, `"big"`},
		"stood in another one":      {map[string]interface{}{"extra": map[string]interface{}{"n": 2}}, other, `"extra"`},
		"none":                      {nil, nil, ""},
	} {
		rep, err := web("listed").Judge("bp-web", tc.typed, tc.standing)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if said := strings.Join(rep.Errors, "; "); rep.Valid != (tc.refused == "") || !strings.Contains(said, tc.refused) {
			t.Errorf("%s: valid=%v errors=%q", name, rep.Valid, said)
		}
		if (rep.Refusal == "") != rep.Valid || !strings.Contains(rep.Refusal, tc.refused) {
			t.Errorf("%s: valid=%v, the person is told %q", name, rep.Valid, rep.Refusal)
		}
	}
}

func TestRefuseCreate(t *testing.T) {
	for _, tc := range []struct {
		bp     Blueprint
		values map[string]interface{}
		own    bool
		code   string
	}{
		{web("unlisted"), nil, true, CodeNotOffered},
		{web("private"), nil, true, CodeNotOffered},
		{web(""), nil, true, CodeNotOffered},
		{Of(nil), nil, true, CodeNotOffered},
		{web("unlisted"), nil, false, ""},
		{web("listed"), map[string]interface{}{"title": "x"}, true, ""},
		{web("listed"), map[string]interface{}{"other": "x"}, true, CodeInvalid},
		{web("unlisted"), map[string]interface{}{"other": "x"}, false, CodeInvalid},
	} {
		got := tc.bp.RefuseCreate(context.Background(), "bp-web", tc.values, tc.own)
		if (got == nil) != (tc.code == "") || got != nil && got.Code != tc.code {
			t.Errorf("%+v: %+v", tc, got)
		}
	}
}
