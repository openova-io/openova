// Package databasenames names the CNPG Clusters of an Application, as its
// Blueprint declares them. The application-controller fences releases with it,
// and catalyst-api asks with it whose database a name is.
package databasenames

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

// databaseClusters is Blueprint.spec.manifests.databaseClusters: how the
// chart of a Blueprint names the CNPG Clusters that one release of it owns.
//
// CNPG labels a database pod with the CLUSTER name in both ReleaseLabel and
// DatabaseLabel, never with the Helm release. A release therefore reaches its
// own database only when that name is among its own names, and it must be
// there before the first pod starts. Only the chart knows its naming, so the
// Blueprint that brings the chart says it, and this code names no Blueprint.
//
// The base name is the first of these that is set: the chart value at Value,
// the Application's name with ApplicationSuffix, Default, Fullname.
type databaseClusters struct {
	// Value is the dotted path of the chart value that names the Cluster.
	Value string `json:"value,omitempty"`
	// ApplicationSuffix makes the base <openova.application.name><suffix>.
	ApplicationSuffix string `json:"applicationSuffix,omitempty"`
	// Default is the name the chart uses when no value names one.
	Default string `json:"default,omitempty"`
	// Fullname is the chart's own fullname helper.
	Fullname *chartFullnameRule `json:"fullname,omitempty"`
	// Suffixes are the endings of the Clusters of one release, one Cluster
	// per ending. The empty ending is the base name itself. No list means one
	// Cluster with the base name.
	Suffixes []string `json:"suffixes,omitempty"`
	// Truncate is the length to which the chart cuts a name with an ending.
	Truncate int `json:"truncate,omitempty"`
	// RegionNames is the dotted path of the map region -> Cluster name of a
	// chart that names one Cluster per region. A region without an entry
	// there has the base name and a hash of the region id.
	RegionNames string `json:"regionNames,omitempty"`
}

type chartFullnameRule struct {
	// Name is the name the helper adds to the release (value nameOverride).
	Name string `json:"name"`
	// Overridable says that the helper takes the value fullnameOverride.
	Overridable bool `json:"overridable,omitempty"`
}

// Of returns the CNPG Clusters one release of bp owns, by the
// declaration of the Blueprint. regions are the region ids of the Sovereign:
// a chart that names a Cluster per region gets the name of every one, so a
// move between regions cuts no database. declared is false for a Blueprint
// without the declaration (and for no Blueprint): it may have a database, and
// only a read of the cluster can name it. A declaration that cannot be read,
// or that gives no name, is an error, never an empty answer.
func Of(bp *unstructured.Unstructured, release string, values map[string]interface{}, regions []string) (names []string, declared bool, err error) {
	if bp == nil {
		return nil, false, nil
	}
	raw, declared, err := unstructured.NestedMap(bp.Object, "spec", "manifests", "databaseClusters")
	if err != nil {
		return nil, false, fmt.Errorf("blueprint %s: %w", bp.GetName(), err)
	}
	if !declared {
		return nil, false, nil
	}
	var d databaseClusters
	if err := runtime.DefaultUnstructuredConverter.FromUnstructuredWithValidation(raw, &d, true); err != nil {
		return nil, true, fmt.Errorf("blueprint %s: spec.manifests.databaseClusters: %w", bp.GetName(), err)
	}
	base := d.base(release, values)
	if base == "" {
		return nil, true, fmt.Errorf("blueprint %s: spec.manifests.databaseClusters gives no name for release %s", bp.GetName(), release)
	}
	if len(d.Suffixes) == 0 {
		names = []string{base}
	}
	for _, suffix := range d.Suffixes {
		name := base + suffix
		if suffix != "" && d.Truncate > 0 {
			name = truncName(name, d.Truncate)
		}
		names = append(names, name)
	}
	if d.RegionNames != "" {
		names = append(names, regionClusters(base, values, regions, valuePath(d.RegionNames))...)
	}
	return names, true, nil
}

func (d databaseClusters) base(release string, values map[string]interface{}) string {
	if d.Value != "" {
		if v := valueString(values, "", valuePath(d.Value)...); v != "" {
			return v
		}
	}
	if d.ApplicationSuffix != "" {
		if app := valueString(values, "", "openova", "application", "name"); app != "" {
			return app + d.ApplicationSuffix
		}
	}
	if d.Default != "" || d.Fullname == nil {
		return d.Default
	}
	if d.Fullname.Overridable {
		if v := valueString(values, "", "fullnameOverride"); v != "" {
			return truncName(v, 63)
		}
	}
	return chartFullname(release, d.Fullname.Name, values)
}

func valuePath(dotted string) []string { return strings.Split(dotted, ".") }

func valueString(values map[string]interface{}, fallback string, path ...string) string {
	if v, _, _ := unstructured.NestedString(values, path...); v != "" {
		return v
	}
	return fallback
}

// truncName is the charts' `trunc n | trimSuffix "-"`.
func truncName(s string, n int) string {
	if len(s) > n {
		s = s[:n]
	}
	return strings.TrimSuffix(s, "-")
}

// chartFullname is the charts' fullname helper without an override: the
// release when it already holds the chart's name, else <release>-<name>.
func chartFullname(release, chartName string, values map[string]interface{}) string {
	name := valueString(values, chartName, "nameOverride")
	if strings.Contains(release, name) {
		return truncName(release, 63)
	}
	return truncName(release+"-"+name, 63)
}

// regionClusters follows the charts' topology library: no name while no
// member is named, else one name per region, taken from the overrides or made
// of the base and a hash of the region id.
func regionClusters(base string, values map[string]interface{}, regions, overridesPath []string) []string {
	overrides, _, _ := unstructured.NestedMap(values, overridesPath...)

	members := append([]string{}, regions...)
	members = append(members,
		valueString(values, "", "openova", "topology", "self"),
		valueString(values, "", "openova", "topology", "primary"))
	peers, _, _ := unstructured.NestedStringSlice(values, "openova", "topology", "peers")
	members = append(members, peers...)

	var out []string
	for _, region := range members {
		if region == "" {
			continue
		}
		if o, ok := overrides[region].(string); ok && o != "" {
			out = append(out, o)
			continue
		}
		sum := sha256.Sum256([]byte(region))
		out = append(out, truncName(base, 41)+"-"+hex.EncodeToString(sum[:])[:8])
	}
	return out
}
