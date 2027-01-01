package validate

import (
	"strings"
	"testing"
)

// TestRefusal_SaysWhatASettingTakes: the sentence names the setting by its
// title, or by its path without one, and never repeats a string that was sent.
func TestRefusal_SaysWhatASettingTakes(t *testing.T) {
	object := func(props map[string]interface{}) map[string]interface{} {
		return map[string]interface{}{"type": "object", "properties": props}
	}
	schema := object(map[string]interface{}{
		"size": map[string]interface{}{"type": "integer", "title": "Copies", "minimum": 1, "maximum": 8},
		"db":   object(map[string]interface{}{"count": map[string]interface{}{"type": "integer", "maximum": 5}}),
		"password": map[string]interface{}{"type": "string", "title": "Password", "pattern": "^[a-z]{12,}$",
			"description": "Twelve small letters or more."},
		"mail": map[string]interface{}{"type": "string", "title": "Mail", "format": "email"},
		"hosts": map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "string", "title": "Host",
			"pattern": "^[a-z.]+$", "description": "A name such as git.example.com."}},
	})
	for _, c := range []struct {
		name   string
		order  map[string]interface{}
		says   string
		hidden string
	}{
		{"beyond", map[string]interface{}{"size": 9}, "Copies can be at most 8; you asked for 9.", ""},
		{"below", map[string]interface{}{"size": 0}, "Copies must be at least 1; you asked for 0.", ""},
		{"not a number", map[string]interface{}{"size": "s3cret"}, "Copies must be a whole number.", "s3cret"},
		{"no title", map[string]interface{}{"db": map[string]interface{}{"count": 6}}, "db.count can be at most 5; you asked for 6.", ""},
		{"a pattern", map[string]interface{}{"password": "S3cret"}, "Password does not take this value. Twelve small letters or more.", "S3cret"},
		{"a format without a description", map[string]interface{}{"mail": "S3cret"}, "Mail does not take this value.", "S3cret"},
		{"in a list", map[string]interface{}{"hosts": []interface{}{"ok.example", "not ok"}}, "Host does not take this value. A name such as git.example.com.", "not ok"},
		{"two at once", map[string]interface{}{"size": 9, "db": map[string]interface{}{"count": 6}},
			"Copies can be at most 8; you asked for 9. db.count can be at most 5; you asked for 6.", ""},
	} {
		rep, err := Parameters(schema, c.order)
		if err != nil || rep.Valid || rep.Refusal != c.says {
			t.Errorf("%s: valid %v, says %q (%v), want %q", c.name, rep.Valid, rep.Refusal, err, c.says)
		}
		if c.hidden != "" && strings.Contains(rep.Refusal, c.hidden) {
			t.Errorf("%s: the refusal repeats the value that was sent", c.name)
		}
	}
	if rep, _ := Parameters(schema, map[string]interface{}{"size": 8}); !rep.Valid || rep.Refusal != "" {
		t.Errorf("a value at the limit: %+v", rep)
	}
	need := map[string]interface{}{"type": "object", "required": []interface{}{"domain"}}
	if rep, _ := Parameters(need, nil); rep.Refusal != "The order: missing properties: 'domain'." {
		t.Errorf("a missing setting says %q", rep.Refusal)
	}
}
