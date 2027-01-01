package validate

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// VisibilityListed is the spec.visibility of a Blueprint every Organization
// may install.
const VisibilityListed = "listed"

// Listed reports whether a Blueprint of this visibility is offered to
// Organizations. A missing visibility is not listed.
func Listed(visibility string) bool { return visibility == VisibilityListed }

// Unnamed returns the paths of the parameters that the Blueprint's
// configSchema does not name, sorted, each as a dotted path
// ("oidcGate.other", "sites[0].extra"). Only the highest unnamed path of a
// branch is returned.
//
// JSON Schema lets every property pass that an object does not name, unless
// the author wrote `additionalProperties: false`. An Application's parameters
// are the values of a chart, and the schema is the author's list of what an
// installer may set. So an object that names properties names all of them
// here; an author opens an object by writing `additionalProperties` as `true`
// or as a schema, or by naming the object without any property (an object the
// chart passes on, such as a map of labels). The root is never open by
// omission.
//
// A Blueprint without a configSchema names nothing. When it is listed for
// Organizations every parameter is unnamed; when it is not listed only a
// sovereign-admin installs it, and every parameter passes as before.
//
// extra are further schemas whose names count too: the parameters the platform
// writes itself (PlatformParameters).
func Unnamed(configSchema map[string]interface{}, visibility string, parameters interface{}, extra ...map[string]interface{}) []string {
	if len(configSchema) == 0 && !Listed(visibility) {
		return nil
	}
	value, ok := normalised(parameters).(map[string]interface{})
	if !ok || len(value) == 0 {
		return nil
	}
	root := configSchema
	nodes := []schemaNode{flatten(root, root)}
	for _, e := range extra {
		if len(e) > 0 {
			nodes = append(nodes, flatten(e, e))
		}
	}
	for i := range nodes {
		nodes[i].closed = true
	}
	var out []string
	walkUnnamed(nodes, "", value, &out)
	sort.Strings(out)
	return out
}

// UnnamedMessage says in words which parameters are refused and why.
func UnnamedMessage(blueprint string, paths []string) string {
	quoted := make([]string, len(paths))
	for i, p := range paths {
		quoted[i] = strconv.Quote(p)
	}
	if len(paths) == 1 {
		return fmt.Sprintf("the Blueprint %s has no parameter named %s; remove it or use a name the Blueprint's schema gives", blueprint, quoted[0])
	}
	return fmt.Sprintf("the Blueprint %s has no parameters named %s; remove them or use names the Blueprint's schema gives", blueprint, strings.Join(quoted, ", "))
}

// AtPath reads the value at a path Unnamed returned.
func AtPath(parameters interface{}, path string) (interface{}, bool) {
	return at(normalised(parameters), path)
}

// Unchanged reports whether both sets of parameters hold the value at a path
// Unnamed returned, and hold the same one: the whole value with everything
// below it, each number digit by digit.
func Unchanged(before, now interface{}, path string) bool {
	old, was := at(exact(before), path)
	val, is := at(exact(now), path)
	return was && is && reflect.DeepEqual(old, val)
}

func at(cur interface{}, path string) (interface{}, bool) {
	for _, step := range splitPath(path) {
		switch v := cur.(type) {
		case map[string]interface{}:
			next, ok := v[step]
			if !ok {
				return nil, false
			}
			cur = next
		case []interface{}:
			i, err := strconv.Atoi(step)
			if err != nil || i < 0 || i >= len(v) {
				return nil, false
			}
			cur = v[i]
		default:
			return nil, false
		}
	}
	return cur, true
}

// schemaNode is one schema with everything it combines (allOf, anyOf, oneOf,
// if/then/else, a local $ref) laid side by side.
type schemaNode struct {
	parts  []map[string]interface{}
	seen   map[uintptr]bool // the schemas already in parts
	root   map[string]interface{}
	closed bool // names nothing when it names no property (the root)
	open   bool // the boolean schema `true`
}

func flatten(root map[string]interface{}, schema interface{}) schemaNode {
	n := schemaNode{root: root}
	n.add(schema)
	return n
}

func (n *schemaNode) add(schema interface{}) {
	if b, ok := schema.(bool); ok {
		n.open = n.open || b
		return
	}
	s, ok := schema.(map[string]interface{})
	if !ok {
		return
	}
	// A schema may refer to itself; each one is laid out once.
	id := reflect.ValueOf(s).Pointer()
	if n.seen[id] {
		return
	}
	if n.seen == nil {
		n.seen = map[uintptr]bool{}
	}
	n.seen[id] = true
	n.parts = append(n.parts, s)
	for _, k := range []string{"allOf", "anyOf", "oneOf"} {
		list, _ := s[k].([]interface{})
		for _, e := range list {
			if _, isBool := e.(bool); !isBool {
				n.add(e)
			}
		}
	}
	for _, k := range []string{"if", "then", "else"} {
		if m, ok := s[k].(map[string]interface{}); ok {
			n.add(m)
		}
	}
	if ref, ok := s["$ref"].(string); ok && (ref == "#" || strings.HasPrefix(ref, "#/")) {
		var cur interface{} = n.root
		for _, step := range strings.Split(ref, "/")[1:] {
			m, _ := cur.(map[string]interface{})
			cur = m[strings.NewReplacer("~1", "/", "~0", "~").Replace(step)]
		}
		n.add(cur)
	}
}

// property returns the schema of one property and whether the node names it.
func (n schemaNode) property(key string) (schemaNode, bool) {
	child := schemaNode{root: n.root}
	found, names := false, false
	var rest []interface{}
	for _, p := range n.parts {
		if props, ok := p["properties"].(map[string]interface{}); ok && len(props) > 0 {
			names = true
			if s, ok := props[key]; ok {
				found = true
				child.add(s)
			}
		}
		if patterns, ok := p["patternProperties"].(map[string]interface{}); ok && len(patterns) > 0 {
			names = true
			for pattern, s := range patterns {
				if re, err := regexp.Compile(pattern); err == nil && re.MatchString(key) {
					found = true
					child.add(s)
				}
			}
		}
		if extra, ok := p["additionalProperties"]; ok {
			names = true
			if b, isBool := extra.(bool); !isBool || b {
				rest = append(rest, extra)
			}
		}
	}
	if found {
		return child, true
	}
	if len(rest) > 0 {
		for _, s := range rest {
			child.add(s)
		}
		return child, true
	}
	if n.open || (!names && !n.closed) {
		child.open = true
		return child, true
	}
	return child, false
}

func (n schemaNode) items() schemaNode {
	child := schemaNode{root: n.root}
	found := false
	for _, p := range n.parts {
		if s, ok := p["items"]; ok {
			found = true
			child.add(s)
		}
	}
	child.open = child.open || !found
	return child
}

// walkUnnamed walks the value beside every schema that speaks of it: a name is
// known when one of them gives it.
func walkUnnamed(nodes []schemaNode, path string, value interface{}, out *[]string) {
	switch v := value.(type) {
	case map[string]interface{}:
		for key, val := range v {
			at := joinPath(path, key)
			var children []schemaNode
			for _, n := range nodes {
				if c, ok := n.property(key); ok {
					children = append(children, c)
				}
			}
			if len(children) == 0 {
				*out = append(*out, at)
				continue
			}
			walkUnnamed(children, at, val, out)
		}
	case []interface{}:
		children := make([]schemaNode, len(nodes))
		for i, n := range nodes {
			children[i] = n.items()
		}
		for i, val := range v {
			walkUnnamed(children, fmt.Sprintf("%s[%d]", path, i), val, out)
		}
	}
}

// joinPath and splitPath are each other's inverse. A key that holds one of the
// characters the path itself uses is quoted.
func joinPath(path, key string) string {
	if key == "" || strings.ContainsAny(key, ".[]\"") {
		return path + "[" + strconv.Quote(key) + "]"
	}
	if path == "" {
		return key
	}
	return path + "." + key
}

func splitPath(path string) []string {
	var out []string
	for path != "" {
		switch {
		case strings.HasPrefix(path, "[\""):
			quoted, err := strconv.QuotedPrefix(path[1:])
			if err != nil {
				return append(out, path)
			}
			key, _ := strconv.Unquote(quoted)
			out = append(out, key)
			path = strings.TrimPrefix(path[1+len(quoted):], "]")
		case path[0] == '[':
			end := strings.IndexByte(path, ']')
			if end < 0 {
				return append(out, path)
			}
			out = append(out, path[1:end])
			path = path[end+1:]
		default:
			path = strings.TrimPrefix(path, ".")
			end := strings.IndexAny(path, ".[")
			if end < 0 {
				return append(out, path)
			}
			out = append(out, path[:end])
			path = path[end:]
		}
	}
	return out
}

// normalised passes a value through JSON, so that typed maps, integers and a
// typed nil have one shape.
func normalised(v interface{}) interface{} { return throughJSON(v, false) }

// exact is normalised with each number kept as it is written: as a float, two
// large integers that differ in their last digits are one.
func exact(v interface{}) interface{} { return throughJSON(v, true) }

func throughJSON(v interface{}, numbersAsWritten bool) interface{} {
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	if numbersAsWritten {
		dec.UseNumber()
	}
	var out interface{}
	if dec.Decode(&out) != nil {
		return nil
	}
	return out
}
