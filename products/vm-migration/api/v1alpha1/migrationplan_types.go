package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TargetRoute is the way a machine lands on the target.
// +kubebuilder:validation:Enum=cloud-server
type TargetRoute string

const (
	// TargetRouteCloudServer lands each machine as a server of the target cloud.
	TargetRouteCloudServer TargetRoute = "cloud-server"
)

// MigrationType is the copy strategy of a plan.
// +kubebuilder:validation:Enum=cold;warm
type MigrationType string

const (
	// MigrationTypeCold copies a machine once, after it is shut down.
	MigrationTypeCold MigrationType = "cold"
	// MigrationTypeWarm copies a running machine and synchronises the changed
	// areas until cutover.
	MigrationTypeWarm MigrationType = "warm"
)

// HookPhase is the point of a migration at which a hook runs.
// +kubebuilder:validation:Enum=PreCutover;PostCutover
type HookPhase string

const (
	// HookPhasePreCutover runs before the source machines are fenced.
	HookPhasePreCutover HookPhase = "PreCutover"
	// HookPhasePostCutover runs after the landed server started.
	HookPhasePostCutover HookPhase = "PostCutover"
)

// HookScope is how often a hook runs.
// +kubebuilder:validation:Enum=PerVM;PerMigration
type HookScope string

const (
	// HookScopePerVM runs the hook once per machine.
	HookScopePerVM HookScope = "PerVM"
	// HookScopePerMigration runs the hook once per Migration.
	HookScopePerMigration HookScope = "PerMigration"
)

// HookFailurePolicy is what a failed hook does to the migration.
// +kubebuilder:validation:Enum=Abort;Continue
type HookFailurePolicy string

const (
	// HookFailureAbort fails the machine (or the migration for scope PerMigration).
	HookFailureAbort HookFailurePolicy = "Abort"
	// HookFailureContinue records the failure and goes on.
	HookFailureContinue HookFailurePolicy = "Continue"
)

// Firmware is the boot firmware of a source machine.
// +kubebuilder:validation:Enum=bios;efi
type Firmware string

const (
	// FirmwareBIOS is legacy BIOS boot.
	FirmwareBIOS Firmware = "bios"
	// FirmwareEFI is UEFI boot.
	FirmwareEFI Firmware = "efi"
)

// GuestFamily is the operating-system family of a source machine.
// +kubebuilder:validation:Enum=linux;windows;other
type GuestFamily string

const (
	// GuestFamilyLinux is a Linux guest.
	GuestFamilyLinux GuestFamily = "linux"
	// GuestFamilyWindows is a Windows guest.
	GuestFamilyWindows GuestFamily = "windows"
	// GuestFamilyOther is any other guest; it is not supported.
	GuestFamilyOther GuestFamily = "other"
)

// ConcernCategory is the weight of a plan validation concern.
// +kubebuilder:validation:Enum=Critical;Warning;Information
type ConcernCategory string

const (
	// ConcernCritical blocks the plan: Ready stays false.
	ConcernCritical ConcernCategory = "Critical"
	// ConcernWarning is shown and does not block.
	ConcernWarning ConcernCategory = "Warning"
	// ConcernInformation is shown and does not block.
	ConcernInformation ConcernCategory = "Information"
)

// Condition types of a MigrationPlan, besides Ready.
const (
	// ConditionValidated is true when validation ran for the current generation.
	ConditionValidated = "Validated"
)

// ConcernCode is the code of a concern. The list is closed: plan validation
// produces these and no others.
// +kubebuilder:validation:Enum=NotFound;NameMismatch;HardwareVersionTooOld;PhysicalRawDevice;SharedDisk;IndependentDisk;TooManyDisks;UnmappedNetwork;UnmappedDatastore;AddressOutsideSubnet;AddressUnknown;FirmwareUnsupported;GuestUnsupported;RegionNotSupported;SnapshotsPresent;ChangeTrackingOff;ToolsNotRunning;HardwareAddressChanges;EncryptedDiskSuspected;ClusterMemberSuspected;DatabaseSuspected;MultipleAddresses;MultipleNics;RouteNotOffered;HookImageNotLocal
type ConcernCode string

const (
	ConcernCodeNotFound               ConcernCode = "NotFound"
	ConcernCodeNameMismatch           ConcernCode = "NameMismatch"
	ConcernCodeHardwareVersionTooOld  ConcernCode = "HardwareVersionTooOld"
	ConcernCodePhysicalRawDevice      ConcernCode = "PhysicalRawDevice"
	ConcernCodeSharedDisk             ConcernCode = "SharedDisk"
	ConcernCodeIndependentDisk        ConcernCode = "IndependentDisk"
	ConcernCodeTooManyDisks           ConcernCode = "TooManyDisks"
	ConcernCodeUnmappedNetwork        ConcernCode = "UnmappedNetwork"
	ConcernCodeUnmappedDatastore      ConcernCode = "UnmappedDatastore"
	ConcernCodeAddressOutsideSubnet   ConcernCode = "AddressOutsideSubnet"
	ConcernCodeAddressUnknown         ConcernCode = "AddressUnknown"
	ConcernCodeFirmwareUnsupported    ConcernCode = "FirmwareUnsupported"
	ConcernCodeGuestUnsupported       ConcernCode = "GuestUnsupported"
	ConcernCodeRegionNotSupported     ConcernCode = "RegionNotSupported"
	ConcernCodeSnapshotsPresent       ConcernCode = "SnapshotsPresent"
	ConcernCodeChangeTrackingOff      ConcernCode = "ChangeTrackingOff"
	ConcernCodeToolsNotRunning        ConcernCode = "ToolsNotRunning"
	ConcernCodeHardwareAddressChanges ConcernCode = "HardwareAddressChanges"
	ConcernCodeEncryptedDiskSuspected ConcernCode = "EncryptedDiskSuspected"
	ConcernCodeClusterMemberSuspected ConcernCode = "ClusterMemberSuspected"
	ConcernCodeDatabaseSuspected      ConcernCode = "DatabaseSuspected"
	ConcernCodeMultipleAddresses      ConcernCode = "MultipleAddresses"
	ConcernCodeMultipleNics           ConcernCode = "MultipleNics"
	ConcernCodeRouteNotOffered        ConcernCode = "RouteNotOffered"
	ConcernCodeHookImageNotLocal      ConcernCode = "HookImageNotLocal"
)

// MigrationPlanSpec is the desired state of a MigrationPlan.
type MigrationPlanSpec struct {
	// Provider is the name of a SourceProvider.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`
	Provider string `json:"provider"`

	// Target is where the machines land.
	// +kubebuilder:validation:Required
	Target PlanTarget `json:"target"`

	// Map names the network and storage maps of the plan.
	// +kubebuilder:validation:Required
	Map PlanMaps `json:"map"`

	// Type is cold or warm. A provider of type image allows only cold; plan
	// validation checks that, as the provider is another object.
	// +kubebuilder:validation:Required
	Type MigrationType `json:"type"`

	// Warm tunes a warm plan. It is read only when type is warm. The empty
	// default lets the server write the defaults of its fields when it is
	// absent.
	// +kubebuilder:default={}
	// +optional
	Warm *WarmSettings `json:"warm,omitempty"`

	// ShutdownGraceSeconds is how long to wait for a guest shutdown before a
	// hard power-off; 0 powers off at once. A pointer, so that a 0 set by a
	// client is sent and kept rather than dropped and defaulted to 300.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=3600
	// +kubebuilder:default=300
	// +optional
	ShutdownGraceSeconds *int32 `json:"shutdownGraceSeconds,omitempty"`

	// VMs are the machines of the plan. Identifiers are unique.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=200
	// +listType=map
	// +listMapKey=id
	VMs []PlanVM `json:"vms"`

	// Hooks are images run before or after cutover. Names are unique.
	// +kubebuilder:validation:MaxItems=10
	// +kubebuilder:default={}
	// +listType=map
	// +listMapKey=name
	// +optional
	Hooks []PlanHook `json:"hooks,omitempty"`
}

// PlanTarget is where the machines of a plan land.
type PlanTarget struct {
	// Route is the way the machines land.
	// +kubebuilder:validation:Required
	Route TargetRoute `json:"route"`

	// Region is the region code of the Sovereign. In this version it must be
	// the writer region (concern RegionNotSupported).
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Region string `json:"region"`

	// Zone is the zone workers and volumes use. "" means the region's default
	// zone.
	// +kubebuilder:default=""
	// +optional
	Zone string `json:"zone,omitempty"`

	// Organization is the slug of the Organization that owns the landed
	// machines.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`
	Organization string `json:"organization"`
}

// PlanMaps names the maps of a plan. Both must belong to the plan's provider.
type PlanMaps struct {
	// Network is the name of a NetworkMap.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`
	Network string `json:"network"`

	// Storage is the name of a StorageMap.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`
	Storage string `json:"storage"`
}

// WarmSettings tune the synchronisation of a warm plan.
type WarmSettings struct {
	// PrecopyIntervalMinutes is the time between the end of one
	// synchronisation and the start of the next.
	// +kubebuilder:validation:Minimum=5
	// +kubebuilder:validation:Maximum=1440
	// +kubebuilder:default=60
	// +optional
	PrecopyIntervalMinutes int32 `json:"precopyIntervalMinutes,omitempty"`

	// LagAlarmFactor raises SyncLagging when the newest good cycle is older
	// than this factor times the interval.
	// +kubebuilder:validation:Minimum=2
	// +kubebuilder:validation:Maximum=24
	// +kubebuilder:default=3
	// +optional
	LagAlarmFactor int32 `json:"lagAlarmFactor,omitempty"`
}

// PlanVM is one machine of a plan.
type PlanVM struct {
	// ID is, for a vsphere provider, the machine's managed object identifier,
	// for example vm-4711; for an image provider, a free identifier.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	ID string `json:"id"`

	// Name is the expected display name. A mismatch with vSphere is a
	// critical concern (NameMismatch).
	// +optional
	Name string `json:"name,omitempty"`

	// TargetName is the name of the landed server. Absent: the source name
	// lower-cased, every character outside [a-z0-9-] replaced by "-", cut
	// to 63.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`
	// +optional
	TargetName string `json:"targetName,omitempty"`

	// Flavor is a flavor name of the effective cloud profile.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Flavor string `json:"flavor"`

	// Group joins machines that cut over and roll back together. "" is no
	// group.
	// +kubebuilder:default=""
	// +optional
	Group string `json:"group,omitempty"`

	// IP is the address the landed card gets instead of the source's first
	// IPv4 address. Absent: the source address is kept.
	// +kubebuilder:validation:Format=ipv4
	// +optional
	IP string `json:"ip,omitempty"`

	// Probes are the TCP ports the built-in probe must reach after boot.
	// Absent: 22 for a Linux guest, 3389 for a Windows guest.
	// +kubebuilder:validation:items:Minimum=1
	// +kubebuilder:validation:items:Maximum=65535
	// +optional
	// +kubebuilder:validation:MinItems=1
	Probes []int32 `json:"probes,omitempty"`

	// Disks are the image files of the machine, the system disk first.
	// Required when the provider is of type image and forbidden otherwise;
	// plan validation checks that, as the provider is another object.
	// +optional
	// +kubebuilder:validation:MinItems=1
	Disks []PlanDisk `json:"disks,omitempty"`
}

// PlanDisk is one disk image file of a machine of an image provider.
type PlanDisk struct {
	// URL is the https URL of a raw, qcow2 or vmdk file.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Pattern=`^https://`
	URL string `json:"url"`

	// SHA256 is the file's digest, 64 hex characters, checked after download.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Pattern=`^[0-9a-fA-F]{64}$`
	SHA256 string `json:"sha256"`
}

// PlanHook is an image run before or after cutover.
type PlanHook struct {
	// Name is the hook's name.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`
	Name string `json:"name"`

	// Phase is when the hook runs.
	// +kubebuilder:validation:Required
	Phase HookPhase `json:"phase"`

	// Image is an OCI reference with a digest. It must begin with the
	// Sovereign's own registry host (concern HookImageNotLocal).
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Pattern=`@sha256:[0-9a-f]{64}$`
	Image string `json:"image"`

	// Args are the arguments of the hook's command.
	// +kubebuilder:default={}
	// +optional
	Args []string `json:"args,omitempty"`

	// Scope is how often the hook runs.
	// +kubebuilder:default=PerVM
	// +optional
	Scope HookScope `json:"scope,omitempty"`

	// TimeoutSeconds bounds one run of the hook.
	// +kubebuilder:validation:Minimum=10
	// +kubebuilder:validation:Maximum=7200
	// +kubebuilder:default=600
	// +optional
	TimeoutSeconds int32 `json:"timeoutSeconds,omitempty"`

	// OnFailure is what a failed run does.
	// +kubebuilder:default=Abort
	// +optional
	OnFailure HookFailurePolicy `json:"onFailure,omitempty"`
}

// MigrationPlanStatus is the observed state of a MigrationPlan.
type MigrationPlanStatus struct {
	// ObservedGeneration is the generation the status describes.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions are Ready (no machine has a critical concern) and Validated
	// (validation ran for this generation).
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// ValidatedAt is when validation last ran.
	// +optional
	ValidatedAt *metav1.Time `json:"validatedAt,omitempty"`

	// VMs holds one entry per spec.vms entry.
	// +optional
	VMs []PlanVMStatus `json:"vms,omitempty"`
}

// PlanVMStatus is a machine of a plan as validation read it.
type PlanVMStatus struct {
	// ID is the machine's identifier.
	// +kubebuilder:validation:MinLength=1
	ID string `json:"id"`

	// Name is the display name read from vSphere.
	// +optional
	Name string `json:"name,omitempty"`

	// Firmware is the machine's boot firmware.
	// +optional
	Firmware Firmware `json:"firmware,omitempty"`

	// GuestFamily is the guest's operating-system family.
	// +optional
	GuestFamily GuestFamily `json:"guestFamily,omitempty"`

	// Disks are the machine's disks.
	// +optional
	Disks []SourceDisk `json:"disks,omitempty"`

	// NICs are the machine's network cards.
	// +optional
	NICs []SourceNIC `json:"nics,omitempty"`

	// Concerns are the findings of validation.
	// +optional
	Concerns []Concern `json:"concerns,omitempty"`
}

// SourceDisk is a disk of a source machine.
type SourceDisk struct {
	// Key is the vSphere device key.
	Key int32 `json:"key"`

	// File is the disk's file on its datastore.
	// +optional
	File string `json:"file,omitempty"`

	// CapacityBytes is the disk's size in bytes.
	// +optional
	CapacityBytes int64 `json:"capacityBytes,omitempty"`

	// DatastoreID is the managed object identifier of the disk's datastore.
	// +optional
	DatastoreID string `json:"datastoreId,omitempty"`
}

// SourceNIC is a network card of a source machine.
type SourceNIC struct {
	// MAC is the card's hardware address.
	// +optional
	MAC string `json:"mac,omitempty"`

	// NetworkID is the managed object identifier of the card's network.
	// +optional
	NetworkID string `json:"networkId,omitempty"`

	// Connected is whether the card is connected.
	// +optional
	Connected bool `json:"connected,omitempty"`

	// IP is the card's first IPv4 address, "" when none is reported.
	// +optional
	IP string `json:"ip,omitempty"`

	// Prefix is the prefix length of that address.
	// +optional
	Prefix int32 `json:"prefix,omitempty"`

	// Gateway is the card's default gateway.
	// +optional
	Gateway string `json:"gateway,omitempty"`
}

// Concern is one finding of plan validation.
type Concern struct {
	// Category is the concern's weight.
	Category ConcernCategory `json:"category"`

	// Code is one of the closed list of concern codes.
	Code ConcernCode `json:"code"`

	// Message explains the concern.
	// +optional
	Message string `json:"message,omitempty"`
}

// MigrationPlan lists machines of one source, where they land and how they
// are copied.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:path=migrationplans,scope=Namespaced,shortName=mplan
// +kubebuilder:printcolumn:name="Type",type=string,JSONPath=`.spec.type`
// +kubebuilder:printcolumn:name="Route",type=string,JSONPath=`.spec.target.route`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="self.metadata.name.matches('^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$')",message="metadata.name must match ^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$"
type MigrationPlan struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +kubebuilder:validation:Required
	Spec   MigrationPlanSpec   `json:"spec"`
	Status MigrationPlanStatus `json:"status,omitempty"`
}

// MigrationPlanList is a list of MigrationPlan.
//
// +kubebuilder:object:root=true
type MigrationPlanList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []MigrationPlan `json:"items"`
}

func init() {
	SchemeBuilder.Register(&MigrationPlan{}, &MigrationPlanList{})
}
