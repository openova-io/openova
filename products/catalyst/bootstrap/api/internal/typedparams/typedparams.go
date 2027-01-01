// Package typedparams judges what a person or an agent typed for an
// Application: the Blueprint's configSchema must hold for the parameters and
// must name each one, and an Organization installs the Blueprints listed for
// Organizations alone. The application-controller judges the parameters again
// before it writes a release; here the answer comes while the form is still
// open.
//
// The values the platform itself writes are not judged here: the API adds them
// after this check (its defaulted parameters, the signup funnel).
package typedparams

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/validate"
)

const (
	// CodeNotOffered is the error code of NotOffered.
	CodeNotOffered = "blueprint-not-offered"
	// CodeInvalid is the error code of a refused parameter.
	CodeInvalid = "invalid-parameters"
)

// Blueprint is what is read here of a Blueprint's spec.
type Blueprint struct {
	Visibility   string      `yaml:"visibility,omitempty" json:"visibility,omitempty"`
	ConfigSchema interface{} `yaml:"configSchema,omitempty" json:"configSchema,omitempty"`
}

// Of reads a whole Blueprint document. A document without a spec offers and
// describes nothing.
func Of(doc map[string]interface{}) Blueprint {
	spec, _ := doc["spec"].(map[string]interface{})
	visibility, _ := spec["visibility"].(string)
	return Blueprint{Visibility: visibility, ConfigSchema: spec["configSchema"]}
}

// Judge holds the typed parameters against the configSchema of the Blueprint
// called name.
//
// standing is the Application as it is stored, nil at an install; the caller
// never supplies it. A value sent back unchanged is no refusal: a form sends
// the whole set, which holds what the platform wrote and what an older version
// of the Blueprint took. Unchanged is what the stored object holds at the same
// path, whole and exactly; any other value is judged as new, and so is every
// value when the Application is held against another Blueprint than its own.
func (b Blueprint) Judge(name string, typed interface{}, standing *unstructured.Unstructured) (validate.Report, error) {
	rep, err := validate.Parameters(b.ConfigSchema, typed)
	if err != nil {
		return rep, err
	}
	if msg := b.unnamed(name, typed, standing); msg != "" {
		rep.Valid = false
		rep.Errors = append(rep.Errors, msg)
		rep.Refusal = strings.TrimSpace(rep.Refusal + " " + msg)
	}
	return rep, nil
}

// unnamed says which typed parameters the Blueprint does not name, "" when it
// names them all.
func (b Blueprint) unnamed(name string, typed interface{}, standing *unstructured.Unstructured) string {
	var before interface{}
	if standing != nil && isOf(standing, name) {
		before, _, _ = unstructured.NestedFieldNoCopy(standing.Object, "spec", "parameters")
	}
	schema, _ := b.ConfigSchema.(map[string]interface{})
	var refused []string
	for _, path := range validate.Unnamed(schema, b.Visibility, typed) {
		if !validate.Unchanged(before, typed, path) {
			refused = append(refused, path)
		}
	}
	if len(refused) == 0 {
		return ""
	}
	return validate.UnnamedMessage(name, refused)
}

// isOf reports whether app is an Application of the Blueprint called name.
func isOf(app *unstructured.Unstructured, name string) bool {
	own, _, _ := unstructured.NestedString(app.Object, "spec", "blueprintRef", "name")
	return own != "" && strings.TrimPrefix(own, "bp-") == strings.TrimPrefix(name, "bp-")
}

// NotOffered is the refusal of an Organization's install of a Blueprint that
// is not listed for Organizations, "" when it is. A Blueprint the catalog does
// not answer for is not offered.
func (b Blueprint) NotOffered(name string) string {
	if validate.Listed(b.Visibility) {
		return ""
	}
	return fmt.Sprintf("the Blueprint %s is not offered to Organizations; choose one from the catalog, or ask the sovereign-admin to install it", name)
}

type judgedKey struct{}

// Judged marks the request of a door of the platform that wrote the parameters
// itself, from a type of its own that it checked field by field. Only server
// code can set it, never a caller.
func Judged(ctx context.Context) context.Context {
	return context.WithValue(ctx, judgedKey{}, true)
}

// Refusal is a create that is refused, and why.
type Refusal struct {
	Status        int
	Code, Message string
}

// RefuseCreate judges the console's create dialog, before the create function
// the platform's own installs share adds its values. The values' types and the
// required ones are judged by the application-controller, on the whole set:
// some required values are the platform's own. nil when nothing is refused.
func (b Blueprint) RefuseCreate(ctx context.Context, name string, typed map[string]interface{}, ownOrganization bool) *Refusal {
	if msg := b.NotOffered(name); ownOrganization && msg != "" {
		return &Refusal{http.StatusForbidden, CodeNotOffered, msg}
	}
	if ctx.Value(judgedKey{}) != nil {
		return nil
	}
	if msg := b.unnamed(name, typed, nil); msg != "" {
		return &Refusal{http.StatusBadRequest, CodeInvalid, msg}
	}
	return nil
}
