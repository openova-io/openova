package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// MigrationPhase is the phase of a Migration as a whole.
// +kubebuilder:validation:Enum=Pending;Running;AwaitingCutover;CuttingOver;Landed;Accepted;RollingBack;RolledBack;Failed;Canceled
type MigrationPhase string

const (
	MigrationPhasePending         MigrationPhase = "Pending"
	MigrationPhaseRunning         MigrationPhase = "Running"
	MigrationPhaseAwaitingCutover MigrationPhase = "AwaitingCutover"
	MigrationPhaseCuttingOver     MigrationPhase = "CuttingOver"
	MigrationPhaseLanded          MigrationPhase = "Landed"
	MigrationPhaseAccepted        MigrationPhase = "Accepted"
	MigrationPhaseRollingBack     MigrationPhase = "RollingBack"
	MigrationPhaseRolledBack      MigrationPhase = "RolledBack"
	MigrationPhaseFailed          MigrationPhase = "Failed"
	MigrationPhaseCanceled        MigrationPhase = "Canceled"
)

// MachinePhase is the phase of one machine of a Migration.
// +kubebuilder:validation:Enum=Pending;InitialCopy;Syncing;AwaitingCutover;Fencing;FinalSync;Converting;Landing;Validating;Landed;Accepted;RollingBack;RolledBack;Failed;Canceled
type MachinePhase string

const (
	MachinePhasePending         MachinePhase = "Pending"
	MachinePhaseInitialCopy     MachinePhase = "InitialCopy"
	MachinePhaseSyncing         MachinePhase = "Syncing"
	MachinePhaseAwaitingCutover MachinePhase = "AwaitingCutover"
	MachinePhaseFencing         MachinePhase = "Fencing"
	MachinePhaseFinalSync       MachinePhase = "FinalSync"
	MachinePhaseConverting      MachinePhase = "Converting"
	MachinePhaseLanding         MachinePhase = "Landing"
	MachinePhaseValidating      MachinePhase = "Validating"
	MachinePhaseLanded          MachinePhase = "Landed"
	MachinePhaseAccepted        MachinePhase = "Accepted"
	MachinePhaseRollingBack     MachinePhase = "RollingBack"
	MachinePhaseRolledBack      MachinePhase = "RolledBack"
	MachinePhaseFailed          MachinePhase = "Failed"
	MachinePhaseCanceled        MachinePhase = "Canceled"
)

// FenceState is whether a source machine is fenced.
// +kubebuilder:validation:Enum=None;Fenced;Released
type FenceState string

const (
	// FenceStateNone means the source machine was never fenced.
	FenceStateNone FenceState = "None"
	// FenceStateFenced means the source is powered off with its cards disconnected.
	FenceStateFenced FenceState = "Fenced"
	// FenceStateReleased means a fence was undone.
	FenceStateReleased FenceState = "Released"
)

// HookResult is the outcome of one hook run.
// +kubebuilder:validation:Enum=Passed;Failed;TimedOut
type HookResult string

const (
	HookResultPassed   HookResult = "Passed"
	HookResultFailed   HookResult = "Failed"
	HookResultTimedOut HookResult = "TimedOut"
)

// Condition types of a Migration, besides Ready.
const (
	// ConditionSyncLagging is true when the newest good cycle of a warm
	// migration is older than the plan's lag alarm allows.
	ConditionSyncLagging = "SyncLagging"
	// ConditionRollbackOpen is true from the first Landed machine until the
	// Migration is Accepted or RolledBack.
	ConditionRollbackOpen = "RollbackOpen"
)

// MachineErrorReason is the fixed reason of a machine error. The same values
// are the reasons of a Migration condition, written there as strings.
// +kubebuilder:validation:Enum=MachineBusy;PortFailed;DuplicateAddress;LandingFailed;AddressNotPreserved
type MachineErrorReason string

const (
	ReasonMachineBusy         MachineErrorReason = "MachineBusy"
	ReasonPortFailed          MachineErrorReason = "PortFailed"
	ReasonDuplicateAddress    MachineErrorReason = "DuplicateAddress"
	ReasonLandingFailed       MachineErrorReason = "LandingFailed"
	ReasonAddressNotPreserved MachineErrorReason = "AddressNotPreserved"
)

// MigrationSpec is the desired state of a Migration.
//
// +kubebuilder:validation:XValidation:rule="has(self.vms) == has(oldSelf.vms) && (!has(self.vms) || self.vms == oldSelf.vms)",message="spec.vms is immutable"
type MigrationSpec struct {
	// Plan is the name of a MigrationPlan.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec.plan is immutable"
	Plan string `json:"plan"`

	// VMs is a subset of the plan's machine identifiers. Absent means all.
	// +kubebuilder:validation:MaxItems=200
	// +optional
	// +kubebuilder:validation:MinItems=1
	VMs []string `json:"vms,omitempty"`

	// Cutover is when cutover starts. Absent: a warm migration keeps
	// synchronising and a cold one prepares and waits. It may be set, moved
	// or removed until a machine reaches phase Fencing.
	// +optional
	Cutover *metav1.Time `json:"cutover,omitempty"`

	// Rehearsal true lands copies without fencing the source; cutover is
	// ignored.
	// +kubebuilder:default=false
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec.rehearsal is immutable"
	// +optional
	Rehearsal bool `json:"rehearsal,omitempty"`

	// Accept true ends the right to roll back. It is honoured only when every
	// machine is Landed.
	// +kubebuilder:default=false
	// +optional
	Accept bool `json:"accept,omitempty"`

	// Rollback requests a rollback.
	// +optional
	Rollback *MigrationRollback `json:"rollback,omitempty"`

	// Cancel lists machine identifiers to stop before their cutover begins.
	// +kubebuilder:validation:MaxItems=200
	// +kubebuilder:default={}
	// +optional
	Cancel []string `json:"cancel,omitempty"`
}

// MigrationRollback requests a rollback.
//
// +kubebuilder:validation:XValidation:rule="!self.requested || has(self.reason)",message="spec.rollback.reason is required when spec.rollback.requested is true"
type MigrationRollback struct {
	// Requested true starts rollback. It is honoured only before accept is
	// true.
	// +kubebuilder:validation:Required
	Requested bool `json:"requested"`

	// Reason says why.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=200
	// +optional
	Reason string `json:"reason,omitempty"`
}

// MigrationStatus is the observed state of a Migration.
type MigrationStatus struct {
	// ObservedGeneration is the generation the status describes.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions are Ready, SyncLagging and RollbackOpen.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// Phase is the phase of the Migration as a whole.
	// +optional
	Phase MigrationPhase `json:"phase,omitempty"`

	// StartedAt is when the Migration started.
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`

	// CompletedAt is when the Migration reached a terminal phase.
	// +optional
	CompletedAt *metav1.Time `json:"completedAt,omitempty"`

	// AcceptedBy is the Requested-By trailer of the commit that set accept.
	// +optional
	AcceptedBy string `json:"acceptedBy,omitempty"`

	// VMs holds one entry per machine of the Migration.
	// +listType=map
	// +listMapKey=id
	// +optional
	VMs []MachineStatus `json:"vms,omitempty"`
}

// MachineStatus is the state of one machine of a Migration.
type MachineStatus struct {
	// ID is the machine's identifier.
	// +kubebuilder:validation:MinLength=1
	ID string `json:"id"`

	// Name is the machine's display name.
	// +optional
	Name string `json:"name,omitempty"`

	// Phase is the machine's phase.
	// +optional
	Phase MachinePhase `json:"phase,omitempty"`

	// PhaseSince is when the machine entered its phase.
	// +optional
	PhaseSince *metav1.Time `json:"phaseSince,omitempty"`

	// SyncCount is the number of successful copy cycles so far.
	// +optional
	SyncCount int32 `json:"syncCount,omitempty"`

	// LastSyncAt is when the newest good cycle ended.
	// +optional
	LastSyncAt *metav1.Time `json:"lastSyncAt,omitempty"`

	// Downtime is the machine's measured outage.
	// +optional
	Downtime *Downtime `json:"downtime,omitempty"`

	// Workspace is the name of the landing Workspace while it exists.
	// +optional
	Workspace string `json:"workspace,omitempty"`

	// Port is the landed network port.
	// +optional
	Port *LandedPort `json:"port,omitempty"`

	// ServerID is the cloud identifier of the landed server.
	// +optional
	ServerID string `json:"serverId,omitempty"`

	// Fence is the fence state of the source machine.
	// +optional
	Fence *Fence `json:"fence,omitempty"`

	// Disks are the machine's disks on the target.
	// +optional
	Disks []MachineDisk `json:"disks,omitempty"`

	// Hooks are the hook runs of the machine.
	// +optional
	Hooks []HookRun `json:"hooks,omitempty"`

	// Error is the machine's failure, absent when there is none.
	// +optional
	Error *MachineError `json:"error,omitempty"`
}

// Downtime is the outage of one machine.
type Downtime struct {
	// StartedAt is when the source was powered off.
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`

	// EndedAt is when the built-in probe first passed.
	// +optional
	EndedAt *metav1.Time `json:"endedAt,omitempty"`

	// Seconds is the outage in seconds.
	// +optional
	Seconds int64 `json:"seconds,omitempty"`
}

// LandedPort is the network port of a landed machine, from the outputs of the
// landing Workspace.
type LandedPort struct {
	// ID is the port's cloud identifier.
	// +optional
	ID string `json:"id,omitempty"`

	// MAC is the port's hardware address.
	// +optional
	MAC string `json:"mac,omitempty"`

	// IP is the port's private address.
	// +optional
	IP string `json:"ip,omitempty"`
}

// Fence is the fence state of a source machine.
type Fence struct {
	// State is the fence state.
	// +optional
	State FenceState `json:"state,omitempty"`

	// At is when the state was entered.
	// +optional
	At *metav1.Time `json:"at,omitempty"`
}

// MachineDisk is one disk of a machine on the target.
type MachineDisk struct {
	// Key is the vSphere device key (0, 1, ... for an image provider).
	Key int32 `json:"key"`

	// CapacityBytes is the disk's size in bytes.
	// +optional
	CapacityBytes int64 `json:"capacityBytes,omitempty"`

	// Claim is the PersistentVolumeClaim name while it exists.
	// +optional
	Claim string `json:"claim,omitempty"`

	// Volume is the PersistentVolume name; it outlives the claim until
	// acceptance or rollback.
	// +optional
	Volume string `json:"volume,omitempty"`

	// VolumeID is the cloud volume identifier.
	// +optional
	VolumeID string `json:"volumeId,omitempty"`

	// ChangeID is the change identifier after the newest good cycle, ""
	// before the first.
	// +optional
	ChangeID string `json:"changeId,omitempty"`

	// CopiedBytes is the sum over all cycles.
	// +optional
	CopiedBytes int64 `json:"copiedBytes,omitempty"`

	// FullResyncs counts the times a rejected change identifier forced a
	// full copy.
	// +optional
	FullResyncs int32 `json:"fullResyncs,omitempty"`
}

// HookRun is one run of a plan hook.
type HookRun struct {
	// Name is the hook's name.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Phase is the hook's phase.
	// +optional
	Phase HookPhase `json:"phase,omitempty"`

	// Result is the run's outcome.
	// +optional
	Result HookResult `json:"result,omitempty"`

	// StartedAt is when the run started.
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`

	// FinishedAt is when the run ended.
	// +optional
	FinishedAt *metav1.Time `json:"finishedAt,omitempty"`

	// Job is the name of the run's Job.
	// +optional
	Job string `json:"job,omitempty"`
}

// MachineError is the failure of one machine.
type MachineError struct {
	// Phase is the machine phase the failure happened in.
	// +optional
	Phase MachinePhase `json:"phase,omitempty"`

	// Reason is one of the fixed reasons.
	// +optional
	Reason MachineErrorReason `json:"reason,omitempty"`

	// Message explains the failure.
	// +optional
	Message string `json:"message,omitempty"`
}

// Migration is one execution of one MigrationPlan. At most one Migration per
// machine is active at a time.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:path=migrations,scope=Namespaced,shortName=mig
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Cutover",type=string,JSONPath=`.spec.cutover`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="self.metadata.name.matches('^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$')",message="metadata.name must match ^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$"
type Migration struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +kubebuilder:validation:Required
	Spec   MigrationSpec   `json:"spec"`
	Status MigrationStatus `json:"status,omitempty"`
}

// MigrationList is a list of Migration.
//
// +kubebuilder:object:root=true
type MigrationList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Migration `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Migration{}, &MigrationList{})
}
