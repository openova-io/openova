// Package v1alpha1 holds the API types of the migration product, group
// migration.openova.io, version v1alpha1: SourceProvider, NetworkMap,
// StorageMap, MigrationPlan and Migration. All kinds are namespaced.
//
// These are desired-state kinds: Git (through Flux) writes the spec, the
// controller writes the status only. Times are RFC 3339 in UTC and sizes are
// bytes as integers.
//
// +kubebuilder:object:generate=true
// +groupName=migration.openova.io
package v1alpha1

import (
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/scheme"
)

var (
	// GroupVersion is the group and version of the migration kinds.
	GroupVersion = schema.GroupVersion{Group: "migration.openova.io", Version: "v1alpha1"}

	// SchemeBuilder registers the migration kinds with a runtime scheme.
	SchemeBuilder = &scheme.Builder{GroupVersion: GroupVersion}

	// AddToScheme adds the migration kinds to a runtime scheme.
	AddToScheme = SchemeBuilder.AddToScheme
)

// ConditionReady is the condition type every migration kind carries.
const ConditionReady = "Ready"
