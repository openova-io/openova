// Package workspacegate says whom the sign-in gate of an Organization's agent
// workspace (bp-agenity) admits.
//
// Every Organization's gate signs people in at the Sovereign's one realm, where
// any mailbox owner can get an account. What tells the Organizations apart is
// the `groups` claim: the organization-controller keeps the group named after
// the Organization's slug equal to its owner roster, and the gate admits only
// the groups of `oidcGate.allowedGroups`. The chart refuses to render a gate
// without that value, so an install whose Organization cannot be told fails
// there and never opens to everybody.
package workspacegate

import (
	"regexp"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// orgIDRE matches a namespace that carries an Organization's id, not its slug.
var orgIDRE = regexp.MustCompile(`^org-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// IsWorkspace reports whether blueprint, with or without its `bp-` prefix, is
// the agent workspace.
func IsWorkspace(blueprint string) bool {
	return strings.TrimPrefix(strings.ToLower(strings.TrimSpace(blueprint)), "bp-") == "agenity"
}

// Slug returns the slug of the Organization orgRef names: the slug itself, a
// dotted zone that starts with it, or the Sovereign's own domain, whose
// Organization is named with dashes for dots. "" when orgRef does not tell it.
func Slug(orgRef, sovereignFQDN string) string {
	ref := strings.ToLower(strings.TrimSpace(orgRef))
	if orgIDRE.MatchString(ref) {
		return ""
	}
	if ref == strings.ToLower(strings.TrimSpace(sovereignFQDN)) {
		return strings.ReplaceAll(ref, ".", "-")
	}
	label, _, _ := strings.Cut(ref, ".")
	return label
}

// RestrictToMembers makes the gate of params admit the members of orgRef's
// Organization and nobody else. It replaces what the caller sent: who may enter
// is the installer's to say. With an Organization it cannot tell it removes the
// caller's value, and the chart refuses. params["sovereignFqdn"] is read, so
// stamp it first. The caller's nested map is copied, never changed.
func RestrictToMembers(params map[string]interface{}, orgRef string) {
	fqdn, _ := params["sovereignFqdn"].(string)
	setGroup(params, Slug(orgRef, fqdn))
}

func setGroup(params map[string]interface{}, group string) {
	old, _ := params["oidcGate"].(map[string]interface{})
	gate := make(map[string]interface{}, len(old)+1)
	for k, v := range old {
		gate[k] = v
	}
	delete(gate, "allowedGroups")
	if group != "" {
		gate["allowedGroups"] = []interface{}{group}
	}
	params["oidcGate"] = gate
}

// Keep holds the restriction over an edit of a workspace's Application. Call it
// before the edit and the function it returns after it: an edit replaces the
// parameters whole and would drop the value. The Organization is read before
// the edit. An Application from before the restriction gets it here.
func Keep(app *unstructured.Unstructured) func() {
	blueprint, _, _ := unstructured.NestedString(app.Object, "spec", "blueprintRef", "name")
	if !IsWorkspace(blueprint) {
		return func() {}
	}
	orgRef, _, _ := unstructured.NestedString(app.Object, "spec", "organizationRef")
	if orgRef == "" {
		orgRef = app.GetLabels()["catalyst.openova.io/organization"]
	}
	fqdn, _, _ := unstructured.NestedString(app.Object, "spec", "parameters", "sovereignFqdn")
	group := Slug(orgRef, fqdn)
	return func() {
		params, _, _ := unstructured.NestedMap(app.Object, "spec", "parameters")
		if params == nil {
			params = map[string]interface{}{}
		}
		setGroup(params, group)
		_ = unstructured.SetNestedMap(app.Object, params, "spec", "parameters")
	}
}
