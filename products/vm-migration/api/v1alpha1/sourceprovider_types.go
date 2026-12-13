package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// SourceProviderType is the kind of source a SourceProvider reads.
// +kubebuilder:validation:Enum=vsphere;image
type SourceProviderType string

const (
	// SourceProviderTypeVSphere is a vCenter server.
	SourceProviderTypeVSphere SourceProviderType = "vsphere"
	// SourceProviderTypeImage is disk image files fetched by URL (cold only).
	SourceProviderTypeImage SourceProviderType = "image"
)

// ReadPath is the way the worker reads the disks of a vSphere machine.
// +kubebuilder:validation:Enum=vddk
type ReadPath string

const (
	// ReadPathVDDK reads through the disk library of the image in spec.diskLibrary.
	ReadPathVDDK ReadPath = "vddk"
)

// Condition types of a SourceProvider, besides Ready.
const (
	// ConditionConnected is true when the login to the server worked.
	ConditionConnected = "Connected"
	// ConditionLibraryPresent is true when the disk-library image digest exists in the registry.
	ConditionLibraryPresent = "LibraryPresent"
)

// Reasons a SourceProvider condition is false. The list is fixed.
const (
	ReasonLoginFailed           = "LoginFailed"
	ReasonThumbprintMismatch    = "ThumbprintMismatch"
	ReasonCertificateNotTrusted = "CertificateNotTrusted"
	// ReasonLoginFileNotMounted is the reason CredentialNotMounted: the login
	// named by spec.credentials is not mounted from OpenBao.
	ReasonLoginFileNotMounted  = "CredentialNotMounted"
	ReasonLibraryImageMissing  = "LibraryImageMissing"
	ReasonLibraryImageNotLocal = "LibraryImageNotLocal"
	ReasonUnreachable          = "Unreachable"
)

// SourceProviderSpec is the desired state of a SourceProvider.
//
// readPath has no schema default: a schema default would also be set on a
// provider of type image, where the field is forbidden. An absent readPath on a
// provider of type vsphere means vddk, which is why diskLibrary is required for
// it.
//
// +kubebuilder:validation:XValidation:rule="self.type != 'vsphere' || has(self.url)",message="spec.url is required when spec.type is vsphere"
// +kubebuilder:validation:XValidation:rule="self.type != 'image' || !has(self.url)",message="spec.url is forbidden when spec.type is image"
// +kubebuilder:validation:XValidation:rule="self.type != 'vsphere' || has(self.thumbprint)",message="spec.thumbprint is required when spec.type is vsphere"
// +kubebuilder:validation:XValidation:rule="self.type != 'image' || !has(self.thumbprint)",message="spec.thumbprint is forbidden when spec.type is image"
// +kubebuilder:validation:XValidation:rule="self.type != 'image' || !has(self.diskLibrary)",message="spec.diskLibrary is forbidden when spec.type is image"
// +kubebuilder:validation:XValidation:rule="self.type != 'vsphere' || has(self.credentials)",message="spec.credentials is required when spec.type is vsphere"
// +kubebuilder:validation:XValidation:rule="self.type != 'image' || !has(self.readPath)",message="spec.readPath is forbidden when spec.type is image"
// +kubebuilder:validation:XValidation:rule="self.type == 'image' || (has(self.readPath) && self.readPath != 'vddk') || has(self.diskLibrary)",message="spec.diskLibrary is required when spec.readPath is vddk (the value an absent readPath means for type vsphere)"
// +kubebuilder:validation:XValidation:rule="self.type != 'vsphere' || has(self.networkCIDRs)",message="spec.networkCIDRs is required when spec.type is vsphere"
type SourceProviderSpec struct {
	// Type is vsphere (a vCenter server) or image (disk image files fetched
	// by URL, cold migrations only).
	// +kubebuilder:validation:Required
	Type SourceProviderType `json:"type"`

	// URL is the SDK endpoint, for example https://vcenter.example.test/sdk.
	// +kubebuilder:validation:Pattern=`^https://`
	// +optional
	URL string `json:"url,omitempty"`

	// Thumbprint is the SHA-1 fingerprint of the vCenter certificate, 20 hex
	// pairs joined by colons. The disk library requires this form.
	// +kubebuilder:validation:Pattern=`^[0-9A-Fa-f]{2}(:[0-9A-Fa-f]{2}){19}$`
	// +optional
	Thumbprint string `json:"thumbprint,omitempty"`

	// CABundle holds PEM certificates that sign the vCenter certificate, used
	// by the controller's API client. Absent means the system trust store.
	// It has no schema default, which would also be written on a provider of
	// type image.
	// +optional
	CABundle string `json:"caBundle,omitempty"`

	// Credentials names the OpenBao path of the server login.
	// +optional
	Credentials *SourceCredentials `json:"credentials,omitempty"`

	// ReadPath is the way the worker reads disks. Absent means vddk for a
	// provider of type vsphere.
	// +optional
	ReadPath ReadPath `json:"readPath,omitempty"`

	// DiskLibrary is the image that carries the disk library.
	// +optional
	DiskLibrary *DiskLibrary `json:"diskLibrary,omitempty"`

	// Limits bound the load the migration puts on the source. The empty
	// default lets the server write the defaults of its fields when it is
	// absent.
	// +kubebuilder:default={}
	// +optional
	Limits *SourceLimits `json:"limits,omitempty"`

	// NetworkCIDRs are the addresses of the vCenter server and of every
	// hypervisor host. The controller renders the worker egress rule from it.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:items:Format=cidr
	// +optional
	NetworkCIDRs []string `json:"networkCIDRs,omitempty"`
}

// SourceCredentials names the OpenBao path of a source login.
type SourceCredentials struct {
	// Name is the name segment of the OpenBao path; the DNS label form keeps
	// it one segment.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`
	Name string `json:"name"`

	// Epoch is the epoch segment of the path, raised by a commit when the
	// credential is replaced.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Minimum=1
	Epoch int64 `json:"epoch"`
}

// DiskLibrary is the OCI image that carries the disk library.
type DiskLibrary struct {
	// Image is the OCI reference of the disk-library image, by digest. It
	// must begin with the Sovereign's own registry host; the controller
	// checks that (reason LibraryImageNotLocal).
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Pattern=`@sha256:[0-9a-f]{64}$`
	Image string `json:"image"`
}

// SourceLimits bound the load the migration puts on the source.
type SourceLimits struct {
	// ConnectionsPerHost is the number of disks read at once from one
	// hypervisor host, across all worker Jobs.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=8
	// +kubebuilder:default=2
	// +optional
	ConnectionsPerHost int32 `json:"connectionsPerHost,omitempty"`

	// MachinesInFlight is the number of machines of this provider with a
	// running worker Job at once.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=50
	// +kubebuilder:default=4
	// +optional
	MachinesInFlight int32 `json:"machinesInFlight,omitempty"`
}

// SourceProviderStatus is the observed state of a SourceProvider.
type SourceProviderStatus struct {
	// ObservedGeneration is the generation the status describes.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions are Ready, Connected and LibraryPresent.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// Product is the product name and version the server reports, for
	// example "VMware vCenter Server 8.0.3".
	// +optional
	Product string `json:"product,omitempty"`

	// InstanceUUID is the server's instance identifier.
	// +optional
	InstanceUUID string `json:"instanceUUID,omitempty"`
}

// SourceProvider is a source of machines: a vCenter server or disk image
// files fetched by URL.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:path=sourceproviders,scope=Namespaced,shortName=msp
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="self.metadata.name.matches('^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$')",message="metadata.name must match ^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$"
type SourceProvider struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +kubebuilder:validation:Required
	Spec   SourceProviderSpec   `json:"spec"`
	Status SourceProviderStatus `json:"status,omitempty"`
}

// SourceProviderList is a list of SourceProvider.
//
// +kubebuilder:object:root=true
type SourceProviderList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []SourceProvider `json:"items"`
}

func init() {
	SchemeBuilder.Register(&SourceProvider{}, &SourceProviderList{})
}
