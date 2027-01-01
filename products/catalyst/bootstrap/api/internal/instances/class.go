package instances

import (
	"fmt"
	"net/http"
	"strings"
)

// Refusal is an Application create refused because of what its Blueprint is
// (contract C1: spec.class and spec.lifecycle), before anything is written.
type Refusal struct {
	Status  int
	Code    string
	Message string
}

// ClassLifecycleRefusal returns the refusal of a create of an Application of
// the Blueprint named blueprint, or nil when the create may go on:
//
//   - class platform-component: only a sovereign-admin installs it
//     (403 class-not-installable);
//   - lifecycle deprecated: no new Application (409 blueprint-deprecated);
//     the Applications that exist keep running.
//
// An empty class or lifecycle (an object written before contract C1) is not
// refused: the definition's defaults are application and experimental.
func ClassLifecycleRefusal(blueprint, class, lifecycle string, sovereignAdmin bool) *Refusal {
	switch {
	case class == "platform-component" && !sovereignAdmin:
		return &Refusal{Status: http.StatusForbidden, Code: "class-not-installable",
			Message: fmt.Sprintf("Blueprint %s is a platform component; only a sovereign-admin installs it", blueprint)}
	case lifecycle == "deprecated":
		return &Refusal{Status: http.StatusConflict, Code: "blueprint-deprecated",
			Message: fmt.Sprintf("Blueprint %s is deprecated; no new Application may be created from it", blueprint)}
	}
	return nil
}

// InstallRefusal is ClassLifecycleRefusal on a Blueprint document as the
// catalog gives it.
func InstallRefusal(blueprint string, document map[string]interface{}, sovereignAdmin bool) *Refusal {
	class, lifecycle := classLifecycle(document)
	return ClassLifecycleRefusal(blueprint, class, lifecycle, sovereignAdmin)
}

// ChangeRefusal returns the refusal of a change of the version or the values of
// an Application by a session confined to its Organization, or nil when the
// change may go on. A platform component is the sovereign-admin's to change,
// also where it runs in an Organization's own namespace. The class is read from
// the Blueprint that the live object names, at toVersion or, when that is empty,
// at the version that runs. read returns a nil document for a Blueprint that has
// left the catalog, which has no class to hold against the change; an error of
// read refuses it (502 catalog-upstream). A deprecated Blueprint's Applications
// keep running and stay editable.
func ChangeRefusal(live map[string]interface{}, toVersion string, newValues bool, read func(blueprint, version string) (map[string]interface{}, error)) *Refusal {
	version := strings.TrimSpace(toVersion)
	if version == "" && !newValues {
		return nil
	}
	spec, _ := live["spec"].(map[string]interface{})
	ref, _ := spec["blueprintRef"].(map[string]interface{})
	blueprint, _ := ref["name"].(string)
	if version == "" {
		version, _ = ref["version"].(string)
	}
	document, err := read(blueprint, version)
	if err != nil {
		return &Refusal{Status: http.StatusBadGateway, Code: "catalog-upstream", Message: err.Error()}
	}
	class, _ := classLifecycle(document)
	return ClassLifecycleRefusal(blueprint, class, "", false)
}

// ConfigSchema returns spec.configSchema of a Blueprint document, or nil when
// it declares none (no constraint, the contract of validate.Parameters).
func ConfigSchema(document map[string]interface{}) interface{} {
	spec, _ := document["spec"].(map[string]interface{})
	return spec["configSchema"]
}

// classLifecycle reads spec.class and spec.lifecycle; a document that declares
// none gives empty strings.
func classLifecycle(document map[string]interface{}) (class, lifecycle string) {
	spec, _ := document["spec"].(map[string]interface{})
	class, _ = spec["class"].(string)
	lifecycle, _ = spec["lifecycle"].(string)
	return class, lifecycle
}

// Strings returns the strings of a list read from an object, without its blank
// and its non-string entries.
func Strings(in []interface{}) []string {
	out := make([]string, 0, len(in))
	for _, v := range in {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	return out
}
