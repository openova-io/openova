// Package fluxvalues gives the values a guard renders a HelmRelease of the kit
// with, by the rule of the kit render (VALUES_FROM_PLACEHOLDERS of
// scripts/check-freshprov-image-registry.sh).
//
// spec.valuesFrom names objects of the cluster, so their content is not in the
// tree. An entry that is not optional is always there, or Flux does not install
// the release; a chart may therefore `required` the value it sets. Without a
// placeholder such a chart does not render in a guard although it installs on
// every Sovereign.
package fluxvalues

import (
	"fmt"
	"maps"
	"regexp"
	"strings"
)

// plainPath is a targetPath without an index: the ones this package models.
var plainPath = regexp.MustCompile(`^[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)*$`)

// Of returns spec.values of a HelmRelease plus a placeholder string at the
// targetPath of each spec.valuesFrom entry that is not optional and that
// spec.values leaves unset (Flux merges valuesFrom first and spec.values over
// it). A targetPath with an index ([0]) and an entry without targetPath (a whole
// values document) are not modelled. The release is not changed.
func Of(helmRelease map[string]any) map[string]any {
	spec, _ := helmRelease["spec"].(map[string]any)
	values, _ := spec["values"].(map[string]any)
	out := maps.Clone(values)
	if out == nil {
		out = map[string]any{}
	}
	entries, _ := spec["valuesFrom"].([]any)
	for _, e := range entries {
		entry, _ := e.(map[string]any)
		path, _ := entry["targetPath"].(string)
		if entry["optional"] == true || !plainPath.MatchString(path) {
			continue
		}
		key, _ := entry["valuesKey"].(string)
		if key == "" {
			key = "values.yaml"
		}
		setUnset(out, strings.Split(path, "."), fmt.Sprintf("valuesFrom %v/%v %s", entry["kind"], entry["name"], key))
	}
	return out
}

// setUnset sets value at path of m unless something stands there or above it.
// The maps on the way are copied, so the release keeps its own.
func setUnset(m map[string]any, path []string, value string) {
	if len(path) == 1 {
		if m[path[0]] == nil {
			m[path[0]] = value
		}
		return
	}
	next, isMap := m[path[0]].(map[string]any)
	if !isMap && m[path[0]] != nil {
		return
	}
	next = maps.Clone(next)
	if next == nil {
		next = map[string]any{}
	}
	m[path[0]] = next
	setUnset(next, path[1:], value)
}
