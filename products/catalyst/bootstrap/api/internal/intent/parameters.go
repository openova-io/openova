package intent

import (
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/openova-io/openova/core/controllers/pkg/validate"
)

// check checks an Application this API is about to write against its schema
// and its Blueprint. The values the platform writes itself are in it already
// and count as named; the routes judged before what a person typed. stored is
// the file before the change, nil for a new one.
func check(d Deps, obj, stored *unstructured.Unstructured) error {
	if errs := Validate(obj); len(errs) > 0 {
		return &SchemaError{Kind: obj.GetKind(), Name: obj.GetName(), Errors: errs}
	}
	return checkParameters(d, obj, stored, true)
}

// CheckParameters checks spec.parameters of Application obj, as somebody other
// than the platform wrote it, against its Blueprint in the cache, as the
// application-controller does before it renders: by the version the
// Application names, the types and the names. What stored, the file before the
// change, already holds unchanged under a name the Blueprint does not give is
// no refusal. A Blueprint or a version the cache does not hold refuses the
// object. A refusal is a *SchemaError; a schema that does not compile is
// ErrBlueprintSchema.
func CheckParameters(d Deps, obj, stored *unstructured.Unstructured) error {
	return checkParameters(d, obj, stored, false)
}

func checkParameters(d Deps, obj, stored *unstructured.Unstructured, platform bool) error {
	name, version := blueprintOf(obj)
	params, _, _ := unstructured.NestedMap(obj.Object, "spec", "parameters")
	var before map[string]interface{}
	sameVersion := false
	if stored != nil {
		was, at := blueprintOf(stored)
		if was == name { // another Blueprint's settings say nothing about this one
			before, _, _ = unstructured.NestedMap(stored.Object, "spec", "parameters")
			sameVersion = at == version
		}
	}
	refuse := func(errs ...*field.Error) error {
		return &SchemaError{Kind: obj.GetKind(), Name: obj.GetName(), Errors: errs}
	}
	bp := d.Cache.Get(d.ClusterID, "blueprint", "", name)
	if bp == nil {
		return refuse(field.NotFound(field.NewPath("spec", "blueprintRef", "name"), name))
	}
	spec, known := validate.SpecOf(bp.Object, version)
	if !known {
		if sameVersion && onlyThePlatforms(name, bp, before, params, platform) {
			return nil // the change is of something else, or the platform's own
		}
		return refuse(&field.Error{Type: field.ErrorTypeInvalid, Field: "spec.blueprintRef.version", BadValue: version,
			Detail: validate.VersionNotKnown(name, version, bp.Object)})
	}
	schema, _ := spec["configSchema"].(map[string]interface{})
	rep, err := validate.Parameters(schema, params)
	if err != nil {
		return fmt.Errorf("%w: Blueprint %s: %v", ErrBlueprintSchema, name, err)
	}
	var errs field.ErrorList
	if !rep.Valid {
		var stood validate.Report // what stands stays, also under a schema written after it
		if sameVersion && onlyThePlatforms(name, bp, before, params, platform) {
			stood, _ = validate.Parameters(schema, before)
		}
		for _, e := range rep.Errors {
			if slices.Contains(stood.Errors, e) {
				continue
			}
			pointer, reason, _ := strings.Cut(e, ": ")
			path := "spec.parameters" + strings.ReplaceAll(strings.TrimPrefix(pointer, "#"), "/", ".")
			errs = append(errs, &field.Error{Type: field.ErrorTypeInvalid, Field: path, Detail: reason})
		}
	}
	var own []map[string]interface{}
	if platform {
		own = append(own, validate.PlatformParameters(name, spec))
	}
	for _, path := range validate.Unnamed(schema, params, own...) {
		if !validate.Unchanged(before, params, path) {
			errs = append(errs, field.Forbidden(field.NewPath("spec", "parameters").Child(path), validate.UnnamedMessage(name, []string{path})))
		}
	}
	if len(errs) > 0 {
		return refuse(errs...)
	}
	return nil
}

// onlyThePlatforms reports whether two sets of parameters hold the same; for a
// write of the platform, whether they do beside the names it writes itself.
func onlyThePlatforms(name string, bp *unstructured.Unstructured, before, now map[string]interface{}, platform bool) bool {
	if !platform {
		return validate.Unchanged(map[string]interface{}{"p": before}, map[string]interface{}{"p": now}, "p")
	}
	spec, _, _ := unstructured.NestedMap(bp.Object, "spec")
	for _, set := range []map[string]interface{}{before, now} { // what is gone is a change too
		for _, path := range validate.NotThePlatforms(name, spec, set) {
			if !validate.Unchanged(before, now, path) {
				return false
			}
		}
	}
	return true
}

func blueprintOf(app *unstructured.Unstructured) (name, version string) {
	name, _, _ = unstructured.NestedString(app.Object, "spec", "blueprintRef", "name")
	version, _, _ = unstructured.NestedString(app.Object, "spec", "blueprintRef", "version")
	return name, version
}
