package front

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// This file makes the two front listeners of the Composition waf-coraza from a
// WebApplicationFirewall object. It is a stand-in for Flux's substitution and
// for function-patch-and-transform, and holds only the patch and transform
// types the Composition uses; an unknown one fails the test, so a new type in
// the Composition cannot pass unread.

type object = map[string]any

// readJSON reads a JSON file and keeps a number as it is written.
func readJSON(t *testing.T, path string) object {
	t.Helper()
	b, err := os.ReadFile(path) // #nosec G304 -- a file front-files.sh wrote
	if err != nil {
		t.Fatal(err)
	}
	return decode(t, string(b)).(object)
}

func decode(t *testing.T, s string) any {
	t.Helper()
	d := json.NewDecoder(strings.NewReader(s))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		t.Fatalf("%v in %.200s", err, s)
	}
	return v
}

// substitute replaces ${NAME} in every string of v. A string that is one
// variable becomes the variable's value read as YAML flow, as Flux writes it
// into the text before the text is parsed.
func substitute(t *testing.T, v any, vars map[string]string) any {
	t.Helper()
	switch x := v.(type) {
	case object:
		for k := range x {
			x[k] = substitute(t, x[k], vars)
		}
	case []any:
		for i := range x {
			x[i] = substitute(t, x[i], vars)
		}
	case string:
		for name, value := range vars {
			if x == "${"+name+"}" && strings.HasPrefix(value, "[") {
				return decode(t, value)
			}
			x = strings.ReplaceAll(x, "${"+name+"}", value)
		}
		if strings.Contains(x, "${") {
			t.Fatalf("no value for the variable in %q", x)
		}
		return x
	}
	return v
}

var step = regexp.MustCompile(`([^.\[\]]+)|\[([^\]]+)\]`)

// steps splits a field path: a.b[0] and a.b[some.key/name].
func steps(path string) []string {
	var out []string
	for _, m := range step.FindAllStringSubmatch(path, -1) {
		out = append(out, m[1]+m[2])
	}
	return out
}

func get(v any, path string) (any, bool) {
	for _, s := range steps(path) {
		switch x := v.(type) {
		case object:
			next, ok := x[s]
			if !ok {
				return nil, false
			}
			v = next
		case []any:
			i, err := strconv.Atoi(s)
			if err != nil || i >= len(x) {
				return nil, false
			}
			v = x[i]
		default:
			return nil, false
		}
	}
	return v, true
}

func set(t *testing.T, root object, path string, value any) {
	t.Helper()
	all := steps(path)
	var v any = root
	for i, s := range all {
		last := i == len(all)-1
		switch x := v.(type) {
		case object:
			if last {
				x[s] = value
				return
			}
			if _, ok := x[s]; !ok {
				x[s] = object{}
			}
			v = x[s]
		case []any:
			n, err := strconv.Atoi(s)
			if err != nil || n >= len(x) {
				t.Fatalf("path %s: no element %s", path, s)
			}
			if last {
				x[n] = value
				return
			}
			v = x[n]
		default:
			t.Fatalf("path %s: %s is not in an object or a list", path, s)
		}
	}
}

func text(v any) string { return fmt.Sprintf("%v", v) }

func list(o object, key string) []any { l, _ := o[key].([]any); return l }

func transform(t *testing.T, v any, transforms []any) any {
	t.Helper()
	for _, raw := range transforms {
		tr := raw.(object)
		switch tr["type"] {
		case "map":
			v = tr["map"].(object)[text(v)]
		case "math":
			by, err := strconv.Atoi(text(tr["math"].(object)["multiply"]))
			n, err2 := strconv.Atoi(text(v))
			if err != nil || err2 != nil {
				t.Fatalf("math of %v: %v %v", v, err, err2)
			}
			v = n * by
		case "match":
			m := tr["match"].(object)
			if len(list(m, "patterns")) != 0 {
				t.Fatal("a match transform with patterns is not known here")
			}
			v = m["fallbackValue"]
		case "convert":
			v = text(v)
		case "string":
			s := tr["string"].(object)
			switch s["type"] {
			case "Format":
				v = fmt.Sprintf(s["fmt"].(string), v)
			case "Convert":
				switch s["convert"] {
				case "ToLower":
					v = strings.ToLower(text(v))
				case "ToJson":
					b, err := json.Marshal(v)
					if err != nil {
						t.Fatal(err)
					}
					v = string(b)
				default:
					t.Fatalf("string conversion %v is not known here", s["convert"])
				}
			case "Join":
				var parts []string
				for _, p := range v.([]any) {
					parts = append(parts, text(p))
				}
				v = strings.Join(parts, s["join"].(object)["separator"].(string))
			case "Replace":
				r := s["replace"].(object)
				v = strings.ReplaceAll(text(v), text(r["search"]), text(r["replace"]))
			default:
				t.Fatalf("string transform %v is not known here", s["type"])
			}
		default:
			t.Fatalf("transform %v is not known here", tr["type"])
		}
	}
	return v
}

// apply runs patches from the object, or from the function's environment, on to.
func apply(t *testing.T, patches []any, waf, env, to object) {
	t.Helper()
	for _, raw := range patches {
		p := raw.(object)
		var v any
		ok := true
		switch p["type"] {
		case "FromCompositeFieldPath":
			v, ok = get(waf, p["fromFieldPath"].(string))
		case "FromEnvironmentFieldPath":
			v, ok = get(env, p["fromFieldPath"].(string))
		case "CombineFromComposite":
			c := p["combine"].(object)
			var args []any
			for _, x := range list(c, "variables") {
				a, found := get(waf, x.(object)["fromFieldPath"].(string))
				ok = ok && found
				args = append(args, a)
			}
			if ok {
				v = fmt.Sprintf(c["string"].(object)["fmt"].(string), args...)
			}
		case "ToCompositeFieldPath":
			continue
		default:
			t.Fatalf("patch type %v is not known here", p["type"])
		}
		// An optional field that is absent leaves the base as it is.
		if ok {
			set(t, to, p["toFieldPath"].(string), transform(t, v, list(p, "transforms")))
		} else if policy, _ := get(p, "policy.fromFieldPath"); policy == "Required" {
			t.Fatalf("the required field of the patch to %v is absent", p["toFieldPath"])
		}
	}
}

// compose gives the listeners of the two CiliumEnvoyConfigs, front-https and
// front-http, for one WebApplicationFirewall. The function runs the patches of
// the environment first, then those of each resource.
func compose(t *testing.T, composition string, vars map[string]string, waf object) map[string]object {
	t.Helper()
	doc := substitute(t, readJSON(t, composition), vars).(object)
	v, _ := get(doc, "spec.pipeline[0].input")
	in := v.(object)
	sets := map[string][]any{}
	for _, raw := range list(in, "patchSets") {
		sets[raw.(object)["name"].(string)] = list(raw.(object), "patches")
	}
	env := object{}
	if e, ok := in["environment"].(object); ok {
		apply(t, list(e, "patches"), waf, nil, env)
	}
	out := map[string]object{}
	for _, raw := range list(in, "resources") {
		r := raw.(object)
		base := r["base"].(object)
		for _, raw := range list(r, "patches") {
			p := []any{raw}
			if raw.(object)["type"] == "PatchSet" {
				p = sets[raw.(object)["patchSetName"].(string)]
			}
			apply(t, p, waf, env, base)
		}
		l, _ := get(base, "spec.resources[0]")
		out[r["name"].(string)] = l.(object)
	}
	return out
}
