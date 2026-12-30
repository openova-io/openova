package agentproject

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// SettableKey is the extension key of a Blueprint's configSchema that opens a
// property to a limited agent: with `x-catalyst-agent-settable: true` the
// agent sets it to any value the schema allows, false closes it. Without the
// key the agent sets only what cannot name an object: a number, a boolean, or
// one of the values of an enum or a const. The key belongs on a text only when
// no template of the chart makes a name, a namespace, an address, a reference
// or a manifest of it.
const SettableKey = "x-catalyst-agent-settable"

// masterSwitch is the name of a property that is never a limited agent's to
// set, at any place, not even with SettableKey: what it switches off is
// uninstalled, a database with its data.
const masterSwitch = "enabled"

// parameterRefusal says which parameter keeps a limited agent from replacing
// the tree stands by asked, and what it may set; "" when nothing does. schema
// is the Blueprint's configSchema. It is read as closed: a parameter passes
// only when the schema declares it by name at its place, so a missing schema,
// additionalProperties, patternProperties and $ref let nothing through. What
// is in both trees with the same value is not the agent's change and passes.
func parameterRefusal(schema, asked, stands map[string]any) string {
	at := refusedAt(schema, asked, stands, nil)
	if at == nil {
		return ""
	}
	may := "This Blueprint lets an agent set no parameter."
	if names := settable(schema, nil); len(names) > 0 {
		may = "Of this Blueprint's parameters an agent may set " + strings.Join(names, ", ") + "."
	}
	return fmt.Sprintf("parameter %s is not an agent's to set, to change to this value or to remove: leave it out, and in an update leave it as it stands. %s", spelled(at), may)
}

// refusedAt walks both trees side by side and returns the place of the first
// difference that is not a limited agent's to make, or nil. node is the schema
// of the object both are values of.
func refusedAt(node, asked, stands map[string]any, at []string) []string {
	keys := maps.Clone(stands)
	if keys == nil {
		keys = map[string]any{}
	}
	maps.Copy(keys, asked)
	for _, key := range slices.Sorted(maps.Keys(keys)) {
		want, given := asked[key]
		had, stood := stands[key]
		if given && stood && same(want, had) {
			continue
		}
		place := append(slices.Clone(at), key)
		declared, _ := properties(node)[key].(map[string]any)
		if kind := kindOf(key, declared); kind != "" && (!given || accepts(declared, want)) {
			continue
		}
		wantTree, wantIsTree := want.(map[string]any)
		hadTree, hadIsTree := had.(map[string]any)
		if properties(declared) == nil || given && !wantIsTree || stood && !hadIsTree {
			return place
		}
		if refused := refusedAt(declared, wantTree, hadTree, place); refused != nil {
			return refused
		}
	}
	return nil
}

// properties are the members that schema node declares by name; nil when it
// declares none, or refers to another schema, which nothing here resolves.
func properties(node map[string]any) map[string]any {
	if _, refers := node["$ref"]; refers {
		return nil
	}
	declared, _ := node["properties"].(map[string]any)
	return declared
}

// kindOf says in words what a limited agent may set the property key to that
// node describes; "" when nothing.
func kindOf(key string, node map[string]any) string {
	if strings.EqualFold(key, masterSwitch) {
		return ""
	}
	if mark, marked := node[SettableKey]; marked {
		if mark != true {
			return ""
		}
		return "any value its schema allows"
	}
	if _, refers := node["$ref"]; refers {
		return ""
	}
	if values, listed := choices(node); listed {
		return "one of " + strings.Join(values, ", ")
	}
	switch kind, _ := node["type"].(string); kind {
	case "integer", "number", "boolean":
		return kind
	}
	return ""
}

// accepts reports whether value is of the kind kindOf names for node. The
// route validates it against the whole schema after that.
func accepts(node map[string]any, value any) bool {
	if node[SettableKey] == true {
		return value != nil
	}
	if values, listed := choices(node); listed {
		return slices.Contains(values, text(value))
	}
	switch value.(type) {
	case json.Number:
		return node["type"] == "integer" || node["type"] == "number"
	case bool:
		return node["type"] == "boolean"
	}
	return false
}

// choices are the plain values of node's const or enum as JSON; listed is
// false when it has neither.
func choices(node map[string]any) (values []string, listed bool) {
	of, listed := node["enum"].([]any)
	if only, fixed := node["const"]; fixed {
		of, listed = []any{only}, true
	}
	for _, v := range of {
		switch v.(type) {
		case nil, map[string]any, []any:
		default:
			values = append(values, text(v))
		}
	}
	return values, listed && len(values) > 0
}

// settable lists the parameters under node that a limited agent may set, each
// with what it takes.
func settable(node map[string]any, at []string) []string {
	var out []string
	for _, key := range slices.Sorted(maps.Keys(properties(node))) {
		declared, _ := properties(node)[key].(map[string]any)
		place := append(slices.Clone(at), key)
		if kind := kindOf(key, declared); kind != "" {
			out = append(out, spelled(place)+" ("+kind+")")
			continue
		}
		out = append(out, settable(declared, place)...)
	}
	return out
}

var plainKey = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// spelled is a place of the tree in words: its keys with dots between, a key
// that holds anything but letters, digits, _ and - in quotes, so no two places
// are spelled alike.
func spelled(at []string) string {
	keys := make([]string, len(at))
	for i, key := range at {
		keys[i] = key
		if !plainKey.MatchString(key) {
			keys[i] = strconv.Quote(key)
		}
	}
	return strings.Join(keys, ".")
}

// same reports whether two values are the same JSON value.
func same(a, b any) bool { return text(a) == text(b) }

// text is v as JSON, the members of an object in the order of their names.
func text(v any) string {
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return fmt.Sprintf("%#v", v)
	}
	return strings.TrimSpace(out.String())
}
