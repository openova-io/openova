// Package fluxvalues gives the values a guard renders a HelmRelease of the kit
// with, by the rule of the kit render (VALUES_FROM_PLACEHOLDERS of
// scripts/check-freshprov-image-registry.sh).
//
// An entry of spec.valuesFrom without targetPath is a whole values document. The
// kit carries some of them itself, in a ConfigMap, and they switch components on
// (the storefront of slot 13), so they are read from there.
//
// The other entries name objects of the cluster, whose content is not in the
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

// Of returns the values of a HelmRelease in Flux's order: each whole values
// document of spec.valuesFrom that a ConfigMap of the kit carries, spec.values
// over them, plus a placeholder string at the targetPath of each entry that is
// not optional and that both leave unset. A whole document the kit does not
// carry is left out when it is optional and an error when it is required: what
// it switches on would vanish from the render. A targetPath with an index ([0])
// is not modelled. parse reads the text of a document into its YAML maps. The
// release and the ConfigMaps are not changed.
func Of(helmRelease map[string]any, configMaps []map[string]any, parse func(text []byte) ([]map[string]any, error)) (map[string]any, error) {
	spec, _ := helmRelease["spec"].(map[string]any)
	values, _ := spec["values"].(map[string]any)
	entries, _ := spec["valuesFrom"].([]any)
	out := map[string]any{}
	for _, e := range entries {
		entry, _ := e.(map[string]any)
		if path, _ := entry["targetPath"].(string); path != "" {
			continue
		}
		key := keyOf(entry)
		text := document(configMaps, namespaceOf(helmRelease), entry, key)
		if text == "" {
			if entry["optional"] == true {
				continue
			}
			return nil, fmt.Errorf("the values document %v/%v %s is required and no file of the kit carries it, so what it switches on is not known", entry["kind"], entry["name"], key)
		}
		docs, err := parse([]byte(text))
		if err != nil {
			return nil, fmt.Errorf("the values document %v/%v %s is not a YAML map: %w", entry["kind"], entry["name"], key, err)
		}
		for _, d := range docs {
			out = merge(out, d)
		}
	}
	out = merge(out, values)
	for _, e := range entries {
		entry, _ := e.(map[string]any)
		path, _ := entry["targetPath"].(string)
		if entry["optional"] == true || !plainPath.MatchString(path) {
			continue
		}
		setUnset(out, strings.Split(path, "."), fmt.Sprintf("valuesFrom %v/%v %s", entry["kind"], entry["name"], keyOf(entry)))
	}
	return out, nil
}

// keyOf is the data key an entry of spec.valuesFrom reads.
func keyOf(entry map[string]any) string {
	if key, _ := entry["valuesKey"].(string); key != "" {
		return key
	}
	return "values.yaml"
}

func namespaceOf(o map[string]any) string {
	meta, _ := o["metadata"].(map[string]any)
	if ns, _ := meta["namespace"].(string); ns != "" {
		return ns
	}
	return "default"
}

// document is the text a ConfigMap of the kit holds for an entry, or "".
func document(configMaps []map[string]any, namespace string, entry map[string]any, key string) string {
	text := ""
	for _, cm := range configMaps {
		meta, _ := cm["metadata"].(map[string]any)
		if entry["kind"] != "ConfigMap" || cm["kind"] != "ConfigMap" || meta["name"] != entry["name"] || namespaceOf(cm) != namespace {
			continue
		}
		data, _ := cm["data"].(map[string]any)
		text, _ = data[key].(string)
	}
	return text
}

// merge returns a with b over it, map by map; anything else of b replaces what
// a holds. Neither is changed.
func merge(a, b map[string]any) map[string]any {
	out := maps.Clone(a)
	for k, v := range b {
		under, underIsMap := out[k].(map[string]any)
		if over, isMap := v.(map[string]any); isMap && underIsMap {
			v = merge(under, over)
		}
		out[k] = v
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
