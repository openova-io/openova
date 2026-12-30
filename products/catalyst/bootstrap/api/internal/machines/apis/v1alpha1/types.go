// Package v1alpha1 holds the Go form of the kinds of the group machines.openova.io:
// Machine and MachineSource in this file, ScanPolicy, HardeningBaseline and MachineRun
// in scan_types.go. The kinds belong to the Blueprint
// bp-machine-operations; their definitions are the files in
// platform/machine-operations/chart/crds/. A field exists here only when it
// exists in the definition, and the other way round.
//
// The controllers of the machine plane work on unstructured.Unstructured objects
// and convert them with the functions of convert.go. There is no deep-copy code.
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// Group and Version name the API of the machine plane.
const (
	Group   = "machines.openova.io"
	Version = "v1alpha1"
)

// GroupVersion is machines.openova.io/v1alpha1.
var GroupVersion = schema.GroupVersion{Group: Group, Version: Version}

// The kinds and their list kinds.
var (
	MachineKind           = GroupVersion.WithKind("Machine")
	MachineListKind       = GroupVersion.WithKind("MachineList")
	MachineSourceKind     = GroupVersion.WithKind("MachineSource")
	MachineSourceListKind = GroupVersion.WithKind("MachineSourceList")
)

// The five labels the inventory controller writes on every Machine. No other label
// is kept on a Machine.
const (
	LabelClass     = "machines.openova.io/class"
	LabelOwnership = "machines.openova.io/ownership"
	LabelOSFamily  = "machines.openova.io/os-family"
	LabelPhase     = "machines.openova.io/phase"
	LabelSource    = "machines.openova.io/source"
)

// Machine classes.
const (
	ClassNode           = "node"
	ClassVirtualMachine = "virtual-machine"
	ClassHost           = "host"
	ClassAppliance      = "appliance"
)

// Machine phases. The label machines.openova.io/phase carries the same value in
// lower case.
const (
	PhaseActive  = "Active"
	PhaseStale   = "Stale"
	PhaseRetired = "Retired"
)

// Ownership values.
const (
	OwnershipDeclared  = "declared"
	OwnershipAdopted   = "adopted"
	OwnershipUnmanaged = "unmanaged"
)

// Source types: the Nodes of the cluster, the VirtualMachines of the source's
// namespace, the machines a cloud account lists in the Sovereign's networks,
// and the virtual machines a hypervisor provider of the migration controller
// lists.
const (
	SourceTypeNodes        = "nodes"
	SourceTypeDeclared     = "declared"
	SourceTypeCloudAccount = "cloud-account"
	SourceTypeHypervisor   = "hypervisor"
)

// AnnotationMigrationFenced on a Machine of a hypervisor source says the
// machine is fenced by a migration: it is never retired or purged, whether or
// not its source still lists it.
const AnnotationMigrationFenced = "openova.io/migration-fenced"

// SourceReportsOS reports whether a source of type t reports the operating system
// of its machines, so that its inventory is the writer of a Machine's status.os.
// Only the Nodes of the cluster do; for the machines of every other source the
// operations controller's facts run writes it.
func SourceReportsOS(t string) bool {
	return t == SourceTypeNodes
}

// Condition types of a MachineSource.
const (
	ConditionReady     = "Ready"
	ConditionComplete  = "Complete"
	ConditionStaleHold = "StaleHold"
)

// ConditionQuarantined is the condition of a Machine that the operations
// controller does not target. Its reasons say which rule set it.
// ReasonIdentityMismatch is set by the operations controller when a run over
// SSH met a host key that is not pinned or a fingerprint that is not the
// Machine's; only a complete enumeration of its source finished after the
// quarantine, followed by a run that compares an identifier of
// status.pinnedFingerprint equal, or a run whose spec.targets names the
// Machine, clears it.
// ConditionEnrolled is True once the Machine's host keys are pinned.
const (
	ConditionQuarantined    = "Quarantined"
	ReasonDuplicateIdentity = "DuplicateIdentity"
	ReasonAddressConflict   = "AddressConflict"
	ReasonIdentityMismatch  = "IdentityMismatch"
	ConditionEnrolled       = "Enrolled"
	ReasonHostKeysPinned    = "HostKeysPinned"
)

// Annotations a person sets. AnnotationAdopted "true" on a Machine of the
// source cloud-account makes its ownership adopted. AnnotationRefreshRequested,
// an RFC 3339 time on a MachineSource, asks for an enumeration now.
const (
	AnnotationAdopted          = "machines.openova.io/adopted"
	AnnotationRefreshRequested = "machines.openova.io/refresh-requested-at"
)

// The two labels of the group machines.openova.io/ that a label rule may set.
const (
	LabelRing     = "machines.openova.io/ring"
	LabelExposure = "machines.openova.io/exposure"
)

// Defaults of MachineSource.spec.stale.
const (
	DefaultHoldPercent = 20
	DefaultHoldMinimum = 10
	DefaultRetireAfter = "720h"
	DefaultPurgeAfter  = "2160h"
)

// Machine is one machine that a MachineSource saw. It is an observation: only the
// inventory controller creates, changes and deletes it.
type Machine struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MachineSpec   `json:"spec"`
	Status            MachineStatus `json:"status,omitempty"`
}

// MachineSpec is the identity of a Machine. Every field is immutable.
type MachineSpec struct {
	SourceRef  SourceRef `json:"sourceRef"`
	ExternalID string    `json:"externalId"`
	Class      string    `json:"class"`
}

// SourceRef names the MachineSource of a Machine, in the Machine's namespace.
type SourceRef struct {
	Name string `json:"name"`
}

// MachineStatus is what the source last reported.
type MachineStatus struct {
	Phase          string       `json:"phase,omitempty"`
	Ownership      string       `json:"ownership,omitempty"`
	OwnerRef       *OwnerRef    `json:"ownerRef,omitempty"`
	ProviderID     string       `json:"providerId,omitempty"`
	DisplayName    string       `json:"displayName,omitempty"`
	PrimaryAddress string       `json:"primaryAddress,omitempty"`
	Addresses      []Address    `json:"addresses,omitempty"`
	Fingerprint    *Fingerprint `json:"fingerprint,omitempty"`
	// Parent is what the machine runs on, as its source reports it: for a
	// hypervisor source, the SourceProvider that lists it. Empty when the
	// source reports none.
	Parent string `json:"parent,omitempty"`
	// OS is the operating system of the machine. Its writer depends on the
	// source (see SourceReportsOS). For a source that reports one (nodes) the
	// inventory's enumeration writes it. For a source that reports none
	// (declared, cloud-account, hypervisor) the operations controller writes it from the
	// os-release its facts run reads, in the same status write and under the
	// same rules as PinnedFingerprint. The inventory never overwrites or clears
	// it when its source gives no OS. A scan over SSH does not start while it
	// is not known: the run waits with the reason OSUnknown.
	OS                *OS          `json:"os,omitempty"`
	FirstSeen         *metav1.Time `json:"firstSeen,omitempty"`
	LastSeen          *metav1.Time `json:"lastSeen,omitempty"`
	LastEnumerationID string       `json:"lastEnumerationId,omitempty"`
	StaleSince        *metav1.Time `json:"staleSince,omitempty"`
	Sbom              *SBOM        `json:"sbom,omitempty"`
	// Patch is the patch state the operations controller writes when a patch run
	// has finished on the machine.
	Patch *PatchStatus `json:"patch,omitempty"`
	// PowerState is Running, Stopped or Unknown, as the source reports it.
	PowerState string `json:"powerState,omitempty"`
	// Shape is the size the source reports; nil when it reports none.
	Shape *Shape `json:"shape,omitempty"`
	// HostKeys are the SSH host keys the operations controller pinned at the
	// Machine's first run over SSH; a later run trusts only these.
	HostKeys []HostKey `json:"hostKeys,omitempty"`
	// PinnedFingerprint holds the identifiers the operations controller read
	// from the machine at the facts run that pinned HostKeys: the first run, or
	// the run that cleared an identity quarantine. Its one writer is the
	// operations controller; the inventory's enumeration never writes it (it
	// writes Fingerprint, what the source reports). Every later facts run is
	// compared against it.
	PinnedFingerprint *Fingerprint `json:"pinnedFingerprint,omitempty"`
	// Conditions holds Quarantined and Enrolled.
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// HostKey is one pinned SSH host key: its algorithm, its SHA256 fingerprint in
// the form ssh-keygen prints, and when it was pinned.
type HostKey struct {
	Type     string      `json:"type"`
	SHA256   string      `json:"sha256"`
	PinnedAt metav1.Time `json:"pinnedAt"`
}

// Shape is the size of a machine. Zero and empty mean unknown.
type Shape struct {
	Flavor    string `json:"flavor,omitempty"`
	VCPU      int32  `json:"vcpu,omitempty"`
	MemoryMiB int32  `json:"memoryMiB,omitempty"`
}

// OwnerRef names the object that owns a declared or adopted Machine.
type OwnerRef struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Namespace  string `json:"namespace,omitempty"`
	Name       string `json:"name"`
}

// Address is one address of a Machine. Type is Private or Public.
type Address struct {
	Type    string `json:"type"`
	IP      string `json:"ip"`
	MAC     string `json:"mac,omitempty"`
	Network string `json:"network,omitempty"`
}

// Fingerprint holds the identifiers that tell one machine from another. An empty
// string means unknown.
type Fingerprint struct {
	FirmwareUUID string `json:"firmwareUUID,omitempty"`
	InstanceUUID string `json:"instanceUUID,omitempty"`
	Serial       string `json:"serial,omitempty"`
	MachineID    string `json:"machineID,omitempty"`
}

// OS is the operating system of a Machine.
type OS struct {
	Family  string `json:"family,omitempty"`
	Version string `json:"version,omitempty"`
	Arch    string `json:"arch,omitempty"`
	Kernel  string `json:"kernel,omitempty"`
}

// MachineSource is one place the inventory controller reads machines from.
type MachineSource struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MachineSourceSpec   `json:"spec"`
	Status            MachineSourceStatus `json:"status,omitempty"`
}

// MachineSourceSpec says what to read and how missing machines are handled.
type MachineSourceSpec struct {
	Type      string     `json:"type"`
	Suspended bool       `json:"suspended,omitempty"`
	Stale     *StaleSpec `json:"stale,omitempty"`
	// Interval is how often the source is enumerated when nothing else asks;
	// empty is never for nodes and declared, 6h for cloud-account and
	// hypervisor.
	Interval string `json:"interval,omitempty"`
	// Provider and CloudRegion name the cloud account of a cloud-account source.
	Provider    string `json:"provider,omitempty"`
	CloudRegion string `json:"cloudRegion,omitempty"`
	// Hypervisor names what a hypervisor source lists; set only on that type.
	Hypervisor *HypervisorSource `json:"hypervisor,omitempty"`
	// LabelRules set labels on the Machines that match them.
	LabelRules []LabelRule `json:"labelRules,omitempty"`
}

// HypervisorSource is the block of a hypervisor source: the SourceProvider of
// the source's own namespace whose virtual machines it lists.
type HypervisorSource struct {
	Provider string `json:"provider"`
}

// LabelRule sets Labels on every Machine of the source that matches: each
// non-empty field of Match must equal the Machine's.
type LabelRule struct {
	Match  LabelMatch        `json:"match,omitempty"`
	Labels map[string]string `json:"labels"`
}

// LabelMatch selects Machines by class, operating-system family and the
// prefix of the display name.
type LabelMatch struct {
	Class             string `json:"class,omitempty"`
	OSFamily          string `json:"osFamily,omitempty"`
	DisplayNamePrefix string `json:"displayNamePrefix,omitempty"`
}

// StaleSpec holds the rules for machines that a source no longer lists. A nil
// pointer or an empty string takes the default of the definition.
type StaleSpec struct {
	HoldPercent    *int32 `json:"holdPercent,omitempty"`
	HoldMinimum    *int32 `json:"holdMinimum,omitempty"`
	RetireAfter    string `json:"retireAfter,omitempty"`
	PurgeAfter     string `json:"purgeAfter,omitempty"`
	ReleaseHoldFor string `json:"releaseHoldFor,omitempty"`
}

// MachineSourceStatus is the result of the last enumeration.
type MachineSourceStatus struct {
	LastEnumeration *LastEnumeration   `json:"lastEnumeration,omitempty"`
	Held            *Held              `json:"held,omitempty"`
	Conditions      []metav1.Condition `json:"conditions,omitempty"`
}

// LastEnumeration describes the newest enumeration of a source.
type LastEnumeration struct {
	ID          string        `json:"id"`
	StartedAt   metav1.Time   `json:"startedAt"`
	FinishedAt  metav1.Time   `json:"finishedAt"`
	Complete    bool          `json:"complete"`
	Sightings   int32         `json:"sightings"`
	Created     int32         `json:"created"`
	MarkedStale int32         `json:"markedStale"`
	Scopes      []ScopeStatus `json:"scopes,omitempty"`
}

// ScopeStatus is the result of reading one scope of a source.
type ScopeStatus struct {
	Name     string `json:"name"`
	Readable bool   `json:"readable"`
	Error    string `json:"error,omitempty"`
	Count    int32  `json:"count"`
}

// Held is present while a sweep that would mark too many machines is held.
type Held struct {
	EnumerationID  string      `json:"enumerationId"`
	WouldMarkStale int32       `json:"wouldMarkStale"`
	Live           int32       `json:"live"`
	Since          metav1.Time `json:"since"`
}
