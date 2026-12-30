package intent

import (
	"errors"
	"fmt"
	"sort"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// ErrPathTaken: a Context names a binding path that another Context of the Organization's tree names already.
// One binding path has one writer, the provider Application whose Context names it. The check runs on the tree
// read after the mark (EpochsPath), and the commit carries the mark: see EpochsPath.
var ErrPathTaken = errors.New("intent: a binding path is named by two Contexts")

// ErrDependencyAmbiguous: a Blueprint's card depends on a Blueprint the Organization has several instances of, and
// the request chose none of them.
var ErrDependencyAmbiguous = errors.New("intent: a dependency has several instances")

// pathUse is the binding path one Context names: the Application, the field of the Context, the path, and the
// capability the Context names ("" when it names none).
type pathUse struct{ app, field, path, capability string }

// contextPaths returns the binding path of every Context of obj, in a fixed order: each object under
// spec.parameters with a string binding.path. A consumer's binding of an implementation with its own instance
// (spec.parameters.bindings.<alias>) reads a path and names no Context. A consumer's binding of an
// implementation whose one shared instance sits in a fixed namespace holds its Context under
// bindings.<alias>.context, so the consumer's file is where the Organization's repository records the decision;
// that Context is counted here, under the mark and the duplicate rule like a provider Application's.
func contextPaths(obj *unstructured.Unstructured) []pathUse {
	var out []pathUse
	var walk func(v interface{}, at string)
	walk = func(v interface{}, at string) {
		switch t := v.(type) {
		case map[string]interface{}:
			if b, ok := t["binding"].(map[string]interface{}); ok {
				if p, ok := b["path"].(string); ok && p != "" {
					c, _ := t["capability"].(string)
					out = append(out, pathUse{obj.GetName(), at, p, c})
				}
			}
			keys := make([]string, 0, len(t))
			for k := range t {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				walk(t[k], at+"."+k)
			}
		case []interface{}:
			for i, x := range t {
				walk(x, fmt.Sprintf("%s[%d]", at, i))
			}
		}
	}
	params, _, _ := unstructured.NestedFieldNoCopy(obj.Object, "spec", "parameters")
	walk(params, "spec.parameters")
	return out
}
