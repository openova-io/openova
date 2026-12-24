package render

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// The release fence: products that are installed beside each other in one
// Organization namespace are closed to each other.
//
// Every release of an Application carries one CiliumNetworkPolicy that
// denies its pods each endpoint of the same namespace with a release label
// (ReleaseLabel) or a database label (DatabaseLabel) that is not one of the
// Application's OWN names. The rule names no sibling: a product installed
// later is closed from the first second, and no release is edited when it
// comes or goes.
//
// The policy only takes away. enableDefaultDeny is false for both
// directions, so selecting the pods switches no default on, and there is no
// allow rule in it: what the Organization's other policies open (the gateway,
// the cluster DNS, outside hosts) stays as it was. Cilium evaluates a deny
// before every allow, so no allow of the namespace can undo it.
const (
	// ReleaseLabel carries the Helm release name on the pods a chart
	// renders, and the Cluster name on the pods of a CNPG database.
	ReleaseLabel = "app.kubernetes.io/instance"
	// DatabaseLabel carries the Cluster name on the pods of a CNPG database.
	DatabaseLabel = "cnpg.io/cluster"

	// policyClusterLabel names the member of the cluster mesh. A selector
	// that does not name it means "this cluster" only; `Exists` makes the
	// deny reach the same namespace in the other region as well.
	policyClusterLabel = "io.cilium.k8s.policy.cluster"

	releaseFenceSuffix = "-release-fence"

	// helmReleaseNameMax is the longest release name Helm accepts.
	helmReleaseNameMax = 53
	// labelValueMax is the longest value of a Kubernetes label.
	labelValueMax = 63
)

// HelmReleaseName is the name under which helm-controller installs hr:
// spec.releaseName when it is set, else [<targetNamespace>-]<name>. A name
// longer than Helm accepts is shortened the way helm-controller does it: the
// first 40 characters, a dash and 12 characters of the SHA-256 of the whole
// name.
func HelmReleaseName(hr *unstructured.Unstructured) string {
	name, _, _ := unstructured.NestedString(hr.Object, "spec", "releaseName")
	if name == "" {
		name = hr.GetName()
		if ns, _, _ := unstructured.NestedString(hr.Object, "spec", "targetNamespace"); ns != "" {
			name = ns + "-" + name
		}
	}
	return shortReleaseName(name)
}

func shortReleaseName(name string) string {
	if len(name) <= helmReleaseNameMax {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	return name[:40] + "-" + hex.EncodeToString(sum[:])[:12]
}

// HelmReleaseNamespace is the namespace the pods of hr run in.
func HelmReleaseNamespace(hr *unstructured.Unstructured) string {
	if ns, _, _ := unstructured.NestedString(hr.Object, "spec", "targetNamespace"); ns != "" {
		return ns
	}
	return hr.GetNamespace()
}

// ReleaseFence is the fence of one release. own is every name of the
// Application: its releases, the instances bound to it, and the database
// Clusters of all of them. The release itself is always own, whatever the
// caller passes: a release never fences itself.
func ReleaseFence(hr *unstructured.Unstructured, own []string) (*unstructured.Unstructured, error) {
	release := HelmReleaseName(hr)
	if release == "" {
		return nil, fmt.Errorf("release fence: HelmRelease %s/%s has no release name", hr.GetNamespace(), hr.GetName())
	}
	names := map[string]bool{release: true}
	for _, n := range own {
		// A longer string can be no label value, and the API server would
		// refuse the whole policy for it.
		if n != "" && len(n) <= labelValueMax {
			names[n] = true
		}
	}
	sorted := make([]string, 0, len(names))
	for n := range names {
		sorted = append(sorted, n)
	}
	sort.Strings(sorted)

	labels := map[string]interface{}{}
	for k, v := range hr.GetLabels() {
		labels[k] = v
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "cilium.io/v2",
		"kind":       "CiliumNetworkPolicy",
		"metadata": map[string]interface{}{
			"name":      release + releaseFenceSuffix,
			"namespace": HelmReleaseNamespace(hr),
			"labels":    labels,
		},
		"spec": map[string]interface{}{
			"description":       "The pods of this release open no other release and no other database of the same namespace.",
			"endpointSelector":  map[string]interface{}{"matchLabels": map[string]interface{}{ReleaseLabel: release}},
			"enableDefaultDeny": map[string]interface{}{"ingress": false, "egress": false},
			"egressDeny": []interface{}{map[string]interface{}{
				"toEndpoints": []interface{}{
					foreignEndpoints(ReleaseLabel, sorted),
					foreignEndpoints(DatabaseLabel, sorted),
				},
			}},
		},
	}}, nil
}

// foreignEndpoints selects the endpoints of the policy's own namespace that
// carry label with a value outside own.
func foreignEndpoints(label string, own []string) map[string]interface{} {
	values := make([]interface{}, 0, len(own))
	for _, n := range own {
		values = append(values, n)
	}
	return map[string]interface{}{"matchExpressions": []interface{}{
		map[string]interface{}{"key": policyClusterLabel, "operator": "Exists"},
		map[string]interface{}{"key": label, "operator": "Exists"},
		map[string]interface{}{"key": label, "operator": "NotIn", "values": values},
	}}
}

// databaseNamers answers, per chart that renders a CNPG Cluster, the names
// of the Clusters one release of it owns. CNPG labels a database pod with the
// CLUSTER name in both ReleaseLabel and DatabaseLabel, never with the Helm
// release, so a release reaches its own database only when that name is among
// its own names, and it must be there before the first pod starts.
//
// TestDatabaseNamersCoverEveryChart reads the charts of the repository and
// fails when one renders a Cluster and is missing here.
var databaseNamers = map[string]func(release string, values map[string]interface{}, regions []string) []string{
	"bp-gitea":            clusterNameFromValues("gitea-pg"),
	"bp-harbor":           clusterNameFromValues("harbor-pg"),
	"bp-powerdns":         clusterNameFromValues("pdns-pg"),
	"bp-powerdns-admin":   clusterNameFromValues("pda-pg"),
	"bp-temporal":         func(string, map[string]interface{}, []string) []string { return []string{"bp-temporal-pg"} },
	"bp-postgres":         postgresClusters,
	"bp-cnpg-pair":        cnpgPairClusters,
	"bp-chargeback":       suffixedClusters("chargeback"),
	"bp-ops-records":      suffixedClusters("ops-records"),
	"bp-wordpress-tenant": wordpressClusters,
}

// DatabaseClusterNames are the CNPG Clusters one release of chart owns by the
// chart's own naming. regions are the region ids of the Sovereign: a chart
// that names a Cluster per region gets the name of every one, so a move
// between regions cuts no database. listed is false for a chart outside the
// table: it may have a database, and only a read of the cluster can name it.
func DatabaseClusterNames(chart, release string, values map[string]interface{}, regions []string) (names []string, listed bool) {
	namer, listed := databaseNamers[chart]
	if !listed {
		return nil, false
	}
	return namer(release, values, regions), true
}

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

func clusterNameFromValues(fallback string) func(string, map[string]interface{}, []string) []string {
	return func(_ string, values map[string]interface{}, _ []string) []string {
		return []string{valueString(values, fallback, "postgres", "cluster", "name")}
	}
}

func suffixedClusters(chartName string) func(string, map[string]interface{}, []string) []string {
	return func(release string, values map[string]interface{}, _ []string) []string {
		return []string{chartFullname(release, chartName, values) + "-pg"}
	}
}

func postgresClusters(_ string, values map[string]interface{}, _ []string) []string {
	name := valueString(values, "postgres", "instance", "name")
	return []string{name, truncName(name+"-replica", 63)}
}

func cnpgPairClusters(release string, values map[string]interface{}, _ []string) []string {
	full := truncName(valueString(values, chartFullname(release, "bp-cnpg-pair", values), "fullnameOverride"), 63)
	return []string{truncName(full+"-primary", 63), truncName(full+"-replica", 63)}
}

// wordpressClusters follows the chart's topology library: the base name while
// no member is named, else one name per region, taken from the overrides or
// made of the base and a hash of the region id.
func wordpressClusters(_ string, values map[string]interface{}, regions []string) []string {
	fallback := "wordpress-db"
	if app := valueString(values, "", "openova", "application", "name"); app != "" {
		fallback = app + "-db"
	}
	base := valueString(values, fallback, "database", "cnpgClusterName")
	overrides, _, _ := unstructured.NestedMap(values, "database", "topology", "clusterNames")

	members := append([]string{}, regions...)
	members = append(members,
		valueString(values, "", "openova", "topology", "self"),
		valueString(values, "", "openova", "topology", "primary"))
	peers, _, _ := unstructured.NestedStringSlice(values, "openova", "topology", "peers")
	members = append(members, peers...)

	out := []string{base}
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
