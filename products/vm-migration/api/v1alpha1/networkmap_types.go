package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// NetworkDestinationType is the kind of target network of a NetworkMap entry.
// +kubebuilder:validation:Enum=subnet;extension
type NetworkDestinationType string

const (
	// NetworkDestinationSubnet is a subnet of the target cloud.
	NetworkDestinationSubnet NetworkDestinationType = "subnet"
	// NetworkDestinationExtension is a NetworkExtension that stretches the source network.
	NetworkDestinationExtension NetworkDestinationType = "extension"
)

// Reasons a NetworkMap or StorageMap condition is false. The lists are fixed.
const (
	ReasonProviderNotReady      = "ProviderNotReady"
	ReasonSourceNetworkNotFound = "SourceNetworkNotFound"
	ReasonExtensionNotReady     = "ExtensionNotReady"
)

// NetworkMapSpec is the desired state of a NetworkMap.
type NetworkMapSpec struct {
	// Provider is the name of a SourceProvider.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`
	Provider string `json:"provider"`

	// Map holds one entry per source network. Source identifiers are unique.
	// At most 256 entries: the bound lets the API server cap the cost of the
	// uniqueness rule.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:XValidation:rule="self.all(e, self.exists_one(f, f.source.id == e.source.id))",message="spec.map source.id values must be unique"
	Map []NetworkMapEntry `json:"map"`
}

// NetworkMapEntry maps one source network to one target network.
type NetworkMapEntry struct {
	// +kubebuilder:validation:Required
	Source MapSource `json:"source"`
	// +kubebuilder:validation:Required
	Destination NetworkDestination `json:"destination"`
}

// MapSource names a source object by its vSphere managed object identifier.
type MapSource struct {
	// ID is the vSphere managed object identifier, for example
	// dvportgroup-88, network-1021 or datastore-55. At most 80 characters,
	// for the same cost bound.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=80
	ID string `json:"id"`

	// Name is the display name; informational. A mismatch with vSphere is a
	// warning concern.
	// +optional
	Name string `json:"name,omitempty"`
}

// NetworkDestination is the target network of a NetworkMap entry.
//
// +kubebuilder:validation:XValidation:rule="self.type != 'subnet' || has(self.subnetId)",message="destination.subnetId is required when destination.type is subnet"
// +kubebuilder:validation:XValidation:rule="self.type != 'subnet' || has(self.cidr)",message="destination.cidr is required when destination.type is subnet"
// +kubebuilder:validation:XValidation:rule="self.type != 'subnet' || !has(self.extensionRef)",message="destination.extensionRef is forbidden when destination.type is subnet"
// +kubebuilder:validation:XValidation:rule="self.type != 'extension' || !has(self.cidr)",message="destination.cidr is forbidden when destination.type is extension"
// +kubebuilder:validation:XValidation:rule="self.type != 'extension' || !has(self.subnetId)",message="destination.subnetId is forbidden when destination.type is extension"
// +kubebuilder:validation:XValidation:rule="self.type != 'extension' || has(self.extensionRef)",message="destination.extensionRef is required when destination.type is extension"
type NetworkDestination struct {
	// Type is subnet or extension.
	// +kubebuilder:validation:Required
	Type NetworkDestinationType `json:"type"`

	// SubnetID is the cloud's identifier of the target subnet.
	// +optional
	// +kubebuilder:validation:MinLength=1
	SubnetID string `json:"subnetId,omitempty"`

	// CIDR is the IPv4 range of that subnet. The controller makes no cloud
	// call: a wrong value fails port creation (PortFailed).
	// +kubebuilder:validation:Format=cidr
	// +kubebuilder:validation:Pattern=`^[0-9]{1,3}(\.[0-9]{1,3}){3}/[0-9]{1,2}$`
	// +optional
	CIDR string `json:"cidr,omitempty"`

	// ExtensionRef is the name of a NetworkExtension in namespace
	// catalyst-infra.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`
	// +optional
	ExtensionRef string `json:"extensionRef,omitempty"`
}

// NetworkMapStatus is the observed state of a NetworkMap.
type NetworkMapStatus struct {
	// ObservedGeneration is the generation the status describes.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions are Ready.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// Resolved holds one entry per map entry.
	// +optional
	Resolved []ResolvedNetwork `json:"resolved,omitempty"`
}

// ResolvedNetwork is a map entry as the controller resolved it.
type ResolvedNetwork struct {
	// SourceID is the source network's identifier.
	// +kubebuilder:validation:MinLength=1
	SourceID string `json:"sourceId"`

	// VLAN is the VLAN identifier read from the port group, absent when there
	// is none.
	// +optional
	VLAN *int32 `json:"vlan,omitempty"`

	// SubnetID is the target subnet. For type extension it is copied from
	// the NetworkExtension's status.subnetId.
	// +optional
	SubnetID string `json:"subnetId,omitempty"`

	// CIDR is the target range. For type subnet it is copied from the entry;
	// for type extension from the NetworkExtension's spec.cidr.
	// +optional
	CIDR string `json:"cidr,omitempty"`
}

// NetworkMap maps the networks of a source to target networks.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:path=networkmaps,scope=Namespaced,shortName=mnm
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="self.metadata.name.matches('^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$')",message="metadata.name must match ^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$"
type NetworkMap struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +kubebuilder:validation:Required
	Spec   NetworkMapSpec   `json:"spec"`
	Status NetworkMapStatus `json:"status,omitempty"`
}

// NetworkMapList is a list of NetworkMap.
//
// +kubebuilder:object:root=true
type NetworkMapList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []NetworkMap `json:"items"`
}

func init() {
	SchemeBuilder.Register(&NetworkMap{}, &NetworkMapList{})
}
