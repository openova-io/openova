package writerlease

import (
	"fmt"
	"regexp"
	"strings"

	"sigs.k8s.io/yaml"
)

// Value is the writer value: the writer region, and the lost writer region it
// was promoted from (empty unless the last promotion followed a region loss
// and that region has not come back).
type Value struct {
	Region       string `json:"region"`
	PromotedFrom string `json:"promotedFrom,omitempty"`
}

// ConfigMapName is the ConfigMap every region's kit reads the rendered value
// from (postBuild.substituteFrom, after sovereign-variables).
const ConfigMapName = "sovereign-writer"

var regionID = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// ValuePath is the writer value of the Sovereign fqdn in its region repo.
func ValuePath(fqdn string) string { return "clusters/" + fqdn + "/continuum/writer.yaml" }

// RenderedPath is the rendered value of one region: a file of the folder the
// region's Kustomization sovereign-region applies.
func RenderedPath(fqdn, region string) string {
	return "clusters/" + fqdn + "/regions/" + region + "/writer.yaml"
}

// ParseValue reads the writer value file. A value without a valid region id is
// an error: the Continuum never renders it.
func ParseValue(data []byte) (Value, error) {
	var v Value
	if err := yaml.Unmarshal(data, &v); err != nil {
		return Value{}, fmt.Errorf("writer value: %w", err)
	}
	v.Region = strings.TrimSpace(v.Region)
	v.PromotedFrom = strings.TrimSpace(v.PromotedFrom)
	if !regionID.MatchString(v.Region) {
		return Value{}, fmt.Errorf("writer value: region %q is not a region id", v.Region)
	}
	if v.PromotedFrom != "" && !regionID.MatchString(v.PromotedFrom) {
		return Value{}, fmt.Errorf("writer value: promotedFrom %q is not a region id", v.PromotedFrom)
	}
	return v, nil
}

// RenderValue is the writer value file the Continuum writes.
func RenderValue(v Value) []byte {
	var b strings.Builder
	b.WriteString(`# The writer region of this Sovereign: the one region whose controllers
# commit, whose API accepts changes of intent and whose Git server runs the
# push mirrors, while its Continuum holds the writer lease of the witness.
# Promotion is the commit that sets region to the survivor, made on the
# survivor's own Git server. promotedFrom names the lost writer region whose
# groups the Continuum moves; it is cleared when that region is back. The
# writer's Continuum renders this value into regions/<id>/writer.yaml.
`)
	fmt.Fprintf(&b, "region: %s\n", v.Region)
	if v.PromotedFrom != "" {
		fmt.Fprintf(&b, "promotedFrom: %s\n", v.PromotedFrom)
	}
	return []byte(b.String())
}

// RenderConfigMap is the rendered value for one region: the writer region id,
// and the two suspend switches of the kit, which only the writer region runs
// unsuspended (SECONDARY_HR_SUSPEND) or suspended (SECONDARY_EDGE_SUSPEND).
func RenderConfigMap(region, writer string) []byte {
	hr, edge := "true", "false"
	if region == writer {
		hr, edge = "false", "true"
	}
	return []byte(fmt.Sprintf(`# Rendered by the Continuum from ../../continuum/writer.yaml; do not edit.
apiVersion: v1
kind: ConfigMap
metadata:
  name: %s
  namespace: flux-system
  labels:
    catalyst.openova.io/component: sovereign-writer
data:
  SOVEREIGN_WRITER_REGION_ID: %q
  SECONDARY_HR_SUSPEND: %q
  SECONDARY_EDGE_SUSPEND: %q
`, ConfigMapName, writer, hr, edge))
}

// renderedWriter is the writer region a rendered ConfigMap names ("" when it
// does not parse).
func renderedWriter(data []byte) string {
	var cm struct {
		Data map[string]string `json:"data"`
	}
	if yaml.Unmarshal(data, &cm) != nil {
		return ""
	}
	return cm.Data["SOVEREIGN_WRITER_REGION_ID"]
}
