// applications_vcluster_resources_test.go — #3931 (#3642 sibling), NET-224.
//
// After #3642 the front-door apps moved INTO the per-tier `mgmt` vCluster,
// whose loft-sh syncer mirrored each in-vCluster object down to the HOST
// under sync namespace `mgmt` with a MANGLED name and the authoritative
// in-vCluster identity on `vcluster.loft.sh/object-*` annotations; #3931
// widened the AppDetail Resources/Logs namespace filter to those sync
// namespaces. NET-224 — the tiers are gone, so the widening is deleted: an
// object belongs to an app when it lives in the app's namespace, and a list
// row carries no tier-sync fields. The de-mangled name helper stays.
package handler

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/clusterread"
)

// mgmtSyncedGiteaPod mirrors the real hw171 host object: a gitea Pod synced
// from the in-vCluster `gitea` namespace into host ns `mgmt` with the loft
// mangled name + authoritative object-* annotations.
func mgmtSyncedGiteaPod() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"name":      "gitea-75d9f486fb-g8hsr-x-gitea-x-mgmt-vcluster",
			"namespace": "mgmt",
			"annotations": map[string]any{
				"vcluster.loft.sh/object-namespace":      "gitea",
				"vcluster.loft.sh/object-name":           "gitea-75d9f486fb-g8hsr",
				"vcluster.loft.sh/object-host-namespace": "mgmt",
			},
			"labels": map[string]any{
				"app.kubernetes.io/instance": "gitea",
			},
		},
		"status": map[string]any{"phase": "Running"},
	}}
}

func TestVClusterSyncedDisplayName(t *testing.T) {
	if got := vClusterSyncedDisplayName(mgmtSyncedGiteaPod()); got != "gitea-75d9f486fb-g8hsr" {
		t.Fatalf("display name de-mangle = %q, want %q", got, "gitea-75d9f486fb-g8hsr")
	}
	if got := vClusterSyncedDisplayName(nil); got != "" {
		t.Fatalf("nil object display name = %q, want empty", got)
	}
	// An object with no loft name annotation has no de-mangled name.
	plain := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"name": "gitea-pg-1", "namespace": "gitea"},
	}}
	if got := vClusterSyncedDisplayName(plain); got != "" {
		t.Fatalf("non-synced object display name = %q, want empty", got)
	}
}

// TestObjectInAppNamespace — the namespace filter the AppDetail
// Resources/Logs tabs depend on matches an object in the app's own
// namespace. NET-224: an object synced into the former tier namespace
// `mgmt` no longer matches the app its loft annotation names.
func TestObjectInAppNamespace(t *testing.T) {
	giteaPGHost := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"name": "gitea-pg-1", "namespace": "gitea"},
	}}
	cases := []struct {
		name     string
		obj      *unstructured.Unstructured
		targetNS string
		want     bool
	}{
		{"object in the app's namespace matches", giteaPGHost, "gitea", true},
		{"mgmt-synced gitea pod does NOT match gitea app (NET-224)", mgmtSyncedGiteaPod(), "gitea", false},
		{"mgmt-synced gitea pod matches a request for its own host namespace", mgmtSyncedGiteaPod(), "mgmt", true},
		{"object in another namespace does NOT match", giteaPGHost, "grafana", false},
		{"empty targetNS matches nothing", giteaPGHost, "", false},
		{"nil object matches nothing", nil, "gitea", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := objectInAppNamespace(tc.obj, tc.targetNS); got != tc.want {
				t.Fatalf("objectInAppNamespace(_, %q) = %v, want %v", tc.targetNS, got, tc.want)
			}
		})
	}
}

// TestFlattenK8sListItems_NoTierSyncFields_NET224 — a row keeps its host
// metadata coordinates and carries neither `displayName` nor
// `vclusterNamespace`, even for an object that carries the loft annotations
// of a tier vCluster sync namespace.
func TestFlattenK8sListItems_NoTierSyncFields_NET224(t *testing.T) {
	out := clusterread.FlattenItems("pod", []*unstructured.Unstructured{mgmtSyncedGiteaPod()})
	if len(out) != 1 {
		t.Fatalf("expected 1 row, got %d", len(out))
	}
	row := out[0].Object
	gotName, _, _ := unstructured.NestedString(row, "metadata", "name")
	if gotName != "gitea-75d9f486fb-g8hsr-x-gitea-x-mgmt-vcluster" {
		t.Fatalf("metadata.name = %q, want the host name", gotName)
	}
	gotNS, _, _ := unstructured.NestedString(row, "metadata", "namespace")
	if gotNS != "mgmt" {
		t.Fatalf("metadata.namespace = %q, want host ns mgmt", gotNS)
	}
	for _, k := range []string{"displayName", "vclusterNamespace"} {
		if v, ok := row[k]; ok {
			t.Errorf("row carries %s = %v; NET-224 deleted the tier-sync fields", k, v)
		}
	}
}
