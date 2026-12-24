// Package siblings declares, at the install of an Application, the other
// Applications of its Organization that its Blueprint's card depends on.
//
// Zero trust, least privilege per workload: the Organization's release fence
// opens a flow to another Application only where the installing side declared
// it in spec.dependsOn, so an install declares what the card names and nothing
// more.
package siblings

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// Depends is a Blueprint card's spec.depends as the install routes read it:
// the Blueprints the card names, without the "bp-" prefix, each once. A card
// writes an element as an object {blueprint: ...} or as a plain string.
type Depends []string

// UnmarshalJSON reads both forms of an element.
func (d *Depends) UnmarshalJSON(raw []byte) error {
	var elements []json.RawMessage
	if err := json.Unmarshal(raw, &elements); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, element := range elements {
		var object struct {
			Blueprint string `json:"blueprint"`
		}
		var name string
		if json.Unmarshal(element, &name) != nil {
			if err := json.Unmarshal(element, &object); err != nil {
				return err
			}
			name = object.Blueprint
		}
		name = strings.TrimPrefix(strings.TrimSpace(name), "bp-")
		if name != "" && !seen[name] {
			seen[name] = true
			*d = append(*d, name)
		}
	}
	return nil
}

// BlueprintOf returns the Blueprint name (without the "bp-" prefix) from the
// Application's spec.
func BlueprintOf(app *unstructured.Unstructured) string {
	if app == nil {
		return ""
	}
	v, _, _ := unstructured.NestedString(app.Object, "spec", "blueprintRef", "name")
	return strings.TrimPrefix(v, "bp-")
}

// DeclareCard is Declare for an install without backing services; card is the
// catalogue document of app's Blueprint.
func DeclareCard(ctx context.Context, d intent.Deps, org string, app *unstructured.Unstructured, card map[string]interface{}) error {
	raw, ok, _ := unstructured.NestedFieldNoCopy(card, "spec", "depends")
	if !ok {
		return nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return err
	}
	var depends Depends
	if err := json.Unmarshal(b, &depends); err != nil {
		return fmt.Errorf("spec.depends of the Blueprint: %w", err)
	}
	return Declare(ctx, d, org, app, depends, nil, nil)
}

// Declare writes app's spec.dependsOn: chosen, the entries of the backing
// services the caller chose, and the instances of the Blueprints in depends.
//
// The instances are those of the same Organization: its committed Applications
// and backing, the ones this request creates. A Blueprint that chosen already
// holds an instance of gets no second one, and one that is not installed gets
// none. With several instances and no choice the route cannot know which one is
// meant and refuses with intent.ErrDependencyAmbiguous.
//
// A committed record of app's own name keeps the siblings it has: the same
// request sent again is then the same record, also when a sibling was installed
// or removed in between.
func Declare(ctx context.Context, d intent.Deps, org string, app *unstructured.Unstructured, depends Depends, backing []*unstructured.Unstructured, chosen []interface{}) error {
	entries, err := with(ctx, d, org, app, depends, backing, chosen)
	if err != nil || len(entries) == 0 {
		return err
	}
	return unstructured.SetNestedSlice(app.Object, entries, "spec", "dependsOn")
}

func with(ctx context.Context, d intent.Deps, org string, consumer *unstructured.Unstructured, depends Depends, backing []*unstructured.Unstructured, dependsOn []interface{}) ([]interface{}, error) {
	if len(depends) == 0 {
		return dependsOn, nil
	}
	installed, err := intent.Applications(ctx, d, org)
	if err != nil {
		return nil, err
	}
	instances := map[string][]string{}
	for _, app := range append(installed, backing...) {
		if app.GetName() == consumer.GetName() {
			return append(dependsOn, ofRecord(app)...), nil
		}
		blueprint := BlueprintOf(app)
		instances[blueprint] = append(instances[blueprint], app.GetName())
	}
	declared := map[string]bool{}
	for _, entry := range dependsOn {
		name, _, _ := unstructured.NestedString(entry.(map[string]interface{}), "name")
		declared[name] = true
	}
	for _, blueprint := range depends {
		names := instances[blueprint]
		if anyDeclared(names, declared) {
			continue
		}
		switch len(names) {
		case 0:
		case 1:
			dependsOn = append(dependsOn, map[string]interface{}{"name": names[0], "namespace": consumer.GetNamespace()})
		default:
			return nil, fmt.Errorf("%w: the Blueprint of %s depends on bp-%s and the Organization has %d instances of it: %s; nothing is written, because the route cannot know which one is meant: name it in backing with mode reuse",
				intent.ErrDependencyAmbiguous, consumer.GetName(), blueprint, len(names), strings.Join(names, ", "))
		}
	}
	return dependsOn, nil
}

func anyDeclared(names []string, declared map[string]bool) bool {
	for _, name := range names {
		if declared[name] {
			return true
		}
	}
	return false
}

// ofRecord is the entries of an Application's spec.dependsOn that hold no
// Context, which are the ones Declare added to the chosen ones.
func ofRecord(app *unstructured.Unstructured) []interface{} {
	entries, _, _ := unstructured.NestedSlice(app.Object, "spec", "dependsOn")
	var out []interface{}
	for _, entry := range entries {
		if m, ok := entry.(map[string]interface{}); ok && m["context"] == nil {
			out = append(out, m)
		}
	}
	return out
}
