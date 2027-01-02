package validate

import (
	"fmt"
	"reflect"
	"sort"
	"strings"
)

// AcceptedSettings is the field of a Blueprint's status that keeps what its
// earlier versions offered: a list of {versions, configSchema, contextSchema}, newest
// first, versions with the same schema in one entry. A Blueprint object is
// replaced in place at a catalog update, so without this record an Application
// of an older version could only be judged by another version than its own.
// The application-controller writes it from the object the catalog accepted
// (Accept); nothing else does.
const AcceptedSettings = "acceptedSettings"

// keptVersions is how many versions Accept keeps beside those in use.
const keptVersions = 10

// judgedFields are the fields of a Blueprint's spec a setting is judged by.
var judgedFields = []string{"configSchema", "contextSchema"}

// SpecOf returns the spec of a Blueprint object as it stands for a version:
// the object's own when it is at that version, and the recorded settings of
// that version in the object's own otherwise. ok is false when the object is at
// another version and holds no record of this one; then nothing may be judged
// by the spec.
//
// Only what judges a setting is the version's own. Who a Blueprint is offered
// to (visibility) is a decision of today and stays the object's.
func SpecOf(blueprint map[string]interface{}, version string) (spec map[string]interface{}, ok bool) {
	current, _ := blueprint["spec"].(map[string]interface{})
	if own, _ := current["version"].(string); own == version {
		return current, true
	}
	for _, e := range accepted(blueprint) {
		if !holds(e, version) {
			continue
		}
		spec = make(map[string]interface{}, len(current))
		for k, v := range current {
			spec[k] = v
		}
		spec["version"] = version
		for _, f := range judgedFields {
			delete(spec, f)
			if v, named := e[f]; named {
				spec[f] = v
			}
		}
		return spec, true
	}
	return nil, false
}

// VersionNotKnown says that the settings of a version are not known here, and
// what can be done.
func VersionNotKnown(name, version string, blueprint map[string]interface{}) string {
	current, _ := blueprint["spec"].(map[string]interface{})
	now, _ := current["version"].(string)
	return fmt.Sprintf("the settings that version %s of the Blueprint %s offers are not known here, so a change of them cannot be judged; the catalog holds version %s", version, name, now)
}

// NotThePlatforms are the paths of the parameters that lie under no name the
// platform writes itself. They are all that can be told apart of a version
// whose settings are not known.
func NotThePlatforms(name string, blueprintSpec map[string]interface{}, parameters interface{}) []string {
	return Unnamed(nil, parameters, PlatformParameters(name, blueprintSpec))
}

// Accept returns the record of a Blueprint object with its present version in
// it, and whether that differs from the record it holds. The present schema of
// a version takes the place of an earlier one of the same version. Versions in
// use stay, and keptVersions of the others: those at the end of the record go,
// whose schema was recorded the longest ago.
func Accept(blueprint map[string]interface{}, inUse map[string]bool) (record []interface{}, changed bool) {
	spec, _ := blueprint["spec"].(map[string]interface{})
	version, _ := spec["version"].(string)
	if version == "" {
		return nil, false
	}
	before := accepted(blueprint)
	entries := []map[string]interface{}{{"versions": []interface{}{version}}}
	for _, f := range judgedFields {
		if v, ok := spec[f]; ok {
			entries[0][f] = v
		}
	}
	others := 0
	for _, e := range before {
		var keep []interface{}
		for _, v := range versions(e) {
			if v == version {
				continue
			}
			if !inUse[v] {
				if others++; others > keptVersions {
					continue
				}
			}
			keep = append(keep, v)
		}
		if len(keep) == 0 {
			continue
		}
		joined := false
		for _, have := range entries {
			if sameSettings(have, e) {
				have["versions"] = append(have["versions"].([]interface{}), keep...)
				joined = true
				break
			}
		}
		if !joined {
			next := map[string]interface{}{"versions": keep}
			for _, f := range judgedFields {
				if v, ok := e[f]; ok {
					next[f] = v
				}
			}
			entries = append(entries, next)
		}
	}
	old, next := make([]interface{}, len(before)), make([]interface{}, len(entries))
	for i, e := range before {
		old[i] = e
	}
	for i, e := range entries {
		next[i] = e
	}
	return next, !reflect.DeepEqual(normalised(old), normalised(next))
}

// AcceptedVersions are the versions the record of a Blueprint object holds,
// sorted as text.
func AcceptedVersions(blueprint map[string]interface{}) []string {
	var out []string
	for _, e := range accepted(blueprint) {
		out = append(out, versions(e)...)
	}
	sort.Strings(out)
	return out
}

func accepted(blueprint map[string]interface{}) []map[string]interface{} {
	status, _ := blueprint["status"].(map[string]interface{})
	list, _ := status[AcceptedSettings].([]interface{})
	var out []map[string]interface{}
	for _, e := range list {
		if m, ok := e.(map[string]interface{}); ok {
			out = append(out, m)
		}
	}
	return out
}

func versions(entry map[string]interface{}) []string {
	list, _ := entry["versions"].([]interface{})
	var out []string
	for _, v := range list {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	return out
}

func holds(entry map[string]interface{}, version string) bool {
	for _, v := range versions(entry) {
		if v == version {
			return true
		}
	}
	return false
}

func sameSettings(a, b map[string]interface{}) bool {
	for _, f := range judgedFields {
		va, ina := a[f]
		vb, inb := b[f]
		if ina != inb || !reflect.DeepEqual(normalised(va), normalised(vb)) {
			return false
		}
	}
	return true
}
