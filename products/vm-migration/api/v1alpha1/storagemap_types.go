package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Reasons a StorageMap condition is false, besides ProviderNotReady. The list
// is fixed.
const (
	ReasonDatastoreNotFound    = "DatastoreNotFound"
	ReasonStorageClassNotFound = "StorageClassNotFound"
)

// StorageMapSpec is the desired state of a StorageMap.
type StorageMapSpec struct {
	// Provider is the name of a SourceProvider.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`
	Provider string `json:"provider"`

	// Map holds one entry per source datastore. Source identifiers are unique.
	// At most 256 entries: the bound lets the API server cap the cost of the
	// uniqueness rule.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:XValidation:rule="self.all(e, self.exists_one(f, f.source.id == e.source.id))",message="spec.map source.id values must be unique"
	Map []StorageMapEntry `json:"map"`
}

// StorageMapEntry maps one source datastore to one StorageClass.
type StorageMapEntry struct {
	// +kubebuilder:validation:Required
	Source MapSource `json:"source"`
	// +kubebuilder:validation:Required
	Destination StorageDestination `json:"destination"`
}

// StorageDestination is the target storage of a StorageMap entry.
type StorageDestination struct {
	// StorageClass is the name of a StorageClass in the target region's
	// cluster. Its provisioner must be the block-storage driver of the
	// installed pack; the volume mode is the pack's, so there is no field for
	// it.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	StorageClass string `json:"storageClass"`
}

// StorageMapStatus is the observed state of a StorageMap.
type StorageMapStatus struct {
	// ObservedGeneration is the generation the status describes.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions are Ready.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// StorageMap maps the datastores of a source to StorageClasses.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:path=storagemaps,scope=Namespaced,shortName=msm
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="self.metadata.name.matches('^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$')",message="metadata.name must match ^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$"
type StorageMap struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +kubebuilder:validation:Required
	Spec   StorageMapSpec   `json:"spec"`
	Status StorageMapStatus `json:"status,omitempty"`
}

// StorageMapList is a list of StorageMap.
//
// +kubebuilder:object:root=true
type StorageMapList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []StorageMap `json:"items"`
}

func init() {
	SchemeBuilder.Register(&StorageMap{}, &StorageMapList{})
}
