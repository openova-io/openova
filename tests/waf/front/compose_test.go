package front

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// This file makes the two front listeners of the Composition waf-coraza from a
// WebApplicationFirewall object, by the function that does it in Crossplane:
// function-patch-and-transform of the version the kit pins, built by
// front-files.sh (testdata/function). A Composition the function refuses fails
// every test here, as it would leave an installation without a front.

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

// compose gives the listeners of the two CiliumEnvoyConfigs, front-https and
// front-http, for one WebApplicationFirewall.
func compose(t *testing.T, waf object) map[string]object {
	t.Helper()
	listeners := map[string]object{}
	for name, resources := range composeAll(t, waf) {
		listeners[name] = resources[0].(object)
	}
	return listeners
}

// composeAll gives the Envoy resources of the two, the listener first.
func composeAll(t *testing.T, waf object) map[string][]any {
	t.Helper()
	in, err := json.Marshal(waf)
	if err != nil {
		t.Fatal(err)
	}
	var out, said bytes.Buffer
	cmd := exec.Command(input("compose"), input("composition.json"), input("vars.json")) //nolint:gosec // G204: the program front-files.sh built
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(in), &out, &said
	if err := cmd.Run(); err != nil {
		t.Fatalf("the kit's function does not compose the front: %v: %s", err, said.String())
	}
	all := map[string][]any{}
	for name, r := range decode(t, out.String()).(object) {
		l, ok := get(r, "spec.resources")
		if !ok || len(l.([]any)) == 0 {
			t.Fatalf("the composed resource %s holds no listener", name)
		}
		all[name] = l.([]any)
	}
	if len(all) != 2 {
		t.Fatalf("the function composed %d resources, want front-https and front-http", len(all))
	}
	return all
}
