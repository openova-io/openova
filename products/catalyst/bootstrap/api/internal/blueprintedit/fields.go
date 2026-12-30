package blueprintedit

import (
	"fmt"
	"slices"
	"strings"

	yamlv3 "gopkg.in/yaml.v3"

	"github.com/openova-io/openova/core/controllers/pkg/render"
)

// CheckSourceKind refuses a spec.manifests.source.kind outside the Blueprint
// CRD's enum: the commit would answer 200, and Flux could never apply the card
// to the cluster.
func CheckSourceKind(raw []byte) error {
	var doc struct {
		Spec struct {
			Manifests struct {
				Source map[string]interface{} `yaml:"source"`
			} `yaml:"manifests"`
		} `yaml:"spec"`
	}
	if err := yamlv3.Unmarshal(raw, &doc); err != nil {
		return &SchemaError{Detail: err.Error()}
	}
	kind, set := doc.Spec.Manifests.Source["kind"]
	if s, ok := kind.(string); !set || (ok && slices.Contains(render.SourceKinds(), s)) {
		return nil
	}
	return &SchemaError{Detail: fmt.Sprintf("spec.manifests.source.kind %v is not one of %s",
		kind, strings.Join(render.SourceKinds(), ", "))}
}

// VersionMissing reports whether a decoded Blueprint lacks a non-empty
// spec.version (the CRD-required field the pre-#5115 #4415 strip removed from
// committed files).
func VersionMissing(doc map[string]interface{}) bool {
	spec, _ := doc["spec"].(map[string]interface{})
	v, _ := spec["version"].(string)
	return strings.TrimSpace(v) == ""
}

// FillVersion sets spec.version to the supplied version when the document lacks
// one. Never overwrites an authored version.
func FillVersion(doc map[string]interface{}, version string) {
	v := strings.TrimSpace(version)
	if v == "" || !VersionMissing(doc) {
		return
	}
	spec, _ := doc["spec"].(map[string]interface{})
	if spec == nil {
		spec = map[string]interface{}{}
		doc["spec"] = spec
	}
	spec["version"] = v
}

// Name returns the literal metadata.name, the key the catalog lists a card by.
func Name(raw []byte) string {
	var doc struct {
		Metadata struct {
			Name string `yaml:"name"`
		} `yaml:"metadata"`
	}
	_ = yamlv3.Unmarshal(raw, &doc) // an unreadable document has no name
	return doc.Metadata.Name
}
