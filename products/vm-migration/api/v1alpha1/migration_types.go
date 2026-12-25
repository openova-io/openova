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

// RollbackPhase is the position of one machine's rollback. The forward path
// is StoppingTarget, UnfencingSource, Probing, DestroyDecided, Destroying,
// RolledBack. An unfence or probe the source answered with a failure turns to
// the undoing path: Undoing-RefencingSource, Undoing-StartingTarget,
// RollbackFailed. A re-fence the source refused moves to NeedsAPerson, where
// the re-fence is still tried at the longest delay and a person's answer to
// the open question (spec.resolve) leads on: source-is-on to Probing,
// source-is-off to CheckingSourceOff. A source that cannot be reached is no
// answer: the phase stays and its action is tried again. RolledBack and
// RollbackFailed are terminal.
// +kubebuilder:validation:Enum=StoppingTarget;UnfencingSource;Probing;DestroyDecided;Destroying;RolledBack;Undoing-RefencingSource;Undoing-StartingTarget;RollbackFailed;NeedsAPerson;CheckingSourceOff
type RollbackPhase string

const (
	// RollbackPhaseStoppingTarget stops the target machine.
	RollbackPhaseStoppingTarget RollbackPhase = "StoppingTarget"
	// RollbackPhaseUnfencingSource undoes the fence of the source.
	RollbackPhaseUnfencingSource RollbackPhase = "UnfencingSource"
	// RollbackPhaseProbing checks the source answers on its own address.
	RollbackPhaseProbing RollbackPhase = "Probing"
	// RollbackPhaseDestroyDecided records that the target may be destroyed.
	RollbackPhaseDestroyDecided RollbackPhase = "DestroyDecided"
	// RollbackPhaseDestroying destroys the target machine.
	RollbackPhaseDestroying RollbackPhase = "Destroying"
	// RollbackPhaseRolledBack is terminal: the source runs.
	RollbackPhaseRolledBack RollbackPhase = "RolledBack"
	// RollbackPhaseUndoingRefencingSource fences the source again.
	RollbackPhaseUndoingRefencingSource RollbackPhase = "Undoing-RefencingSource"
	// RollbackPhaseUndoingStartingTarget starts the target again.
	RollbackPhaseUndoingStartingTarget RollbackPhase = "Undoing-StartingTarget"
	// RollbackPhaseRollbackFailed is terminal: the target runs again.
	RollbackPhaseRollbackFailed RollbackPhase = "RollbackFailed"
	// RollbackPhaseNeedsAPerson holds the target stopped while the source's
	// state is not known: the re-fence is tried again, and a person decides.
	RollbackPhaseNeedsAPerson RollbackPhase = "NeedsAPerson"
	// RollbackPhaseCheckingSourceOff probes the source's address once after a
	// person answered source-is-off: no answer starts the target again, an
	// answer refuses the entry and asks a new question in NeedsAPerson.
	RollbackPhaseCheckingSourceOff RollbackPhase = "CheckingSourceOff"
)

// RollbackJobOutcome is the outcome of a rollback phase's Job, recorded when
// first seen.
// +kubebuilder:validation:Enum=Succeeded;Failed;Lost
type RollbackJobOutcome string

const (
	// RollbackJobOutcomeSucceeded means the Job succeeded.
	RollbackJobOutcomeSucceeded RollbackJobOutcome = "Succeeded"
	// RollbackJobOutcomeFailed means the source answered and the action failed.
	RollbackJobOutcomeFailed RollbackJobOutcome = "Failed"
	// RollbackJobOutcomeLost means no answer: the Job was gone, could not run
	// or did not reach the source. The phase stays and its Job runs again.
	RollbackJobOutcomeLost RollbackJobOutcome = "Lost"
)

// RollbackDecision is a person's decision on a machine whose rollback needs a
// person.
// +kubebuilder:validation:Enum=source-is-off;source-is-on
type RollbackDecision string

const (
	// RollbackDecisionSourceIsOff: the person says the source is powered off.
	// One probe of the source's address must get no answer; then the target
	// runs again and the Migration ends RollbackFailed. An answer refuses the
	// entry and a new question is asked.
	RollbackDecisionSourceIsOff RollbackDecision = "source-is-off"
	// RollbackDecisionSourceIsOn: the person says the source runs. The probe
	// of the source's address must answer; then the target stays stopped and
	// is destroyed and the Migration ends RolledBack.
	RollbackDecisionSourceIsOn RollbackDecision = "source-is-on"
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

	// Resolve is a person's answer per machine identifier to the question a
	// rollback in NeedsAPerson asks (status rollback.ask). An entry is taken
	// only when its ask is the id of the machine's open question; any other
	// entry (no question open, an older or a future id) is recorded as
	// refused with the reason and a Warning event, and stays refused whatever
	// else changes in the spec.
	// +kubebuilder:validation:MaxProperties=200
	// +optional
	Resolve map[string]RollbackResolve `json:"resolve,omitempty"`

	// Wave is the name of a MigrationWave in the same namespace. The wave
	// adds its window, its limit of machines in flight and its order to the
	// cutover rules above. Absent: the Migration is in no wave.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`
	// +optional
	Wave string `json:"wave,omitempty"`
}

// RollbackResolve is a person's answer to one question of a rollback.
type RollbackResolve struct {
	// Choice is the answer.
	// +kubebuilder:validation:Required
	Choice RollbackDecision `json:"choice"`

	// Ask is the id of the question answered, read from the machine's
	// status rollback.ask.id.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Minimum=1
	Ask int64 `json:"ask"`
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

	// Rollback is the position of the machine's rollback, absent until a
	// rollback has decided where it starts.
	// +optional
	Rollback *MachineRollback `json:"rollback,omitempty"`
}

// MachineRollback is the position of one machine's rollback. A reconcile reads
// the phase, does that phase's one action and moves the phase by a status
// write; the Jobs are effects of the phases and never decide the position.
type MachineRollback struct {
	// Phase is the rollback's position.
	// +optional
	Phase RollbackPhase `json:"phase,omitempty"`

	// Since is when the rollback entered its phase.
	// +optional
	Since *metav1.Time `json:"since,omitempty"`

	// Job is the Job of the current phase, or of the last phase that had one,
	// with its outcome once seen.
	// +optional
	Job *RollbackJob `json:"job,omitempty"`

	// Attempts counts the tries of the current phase that got no answer: the
	// provider or the source could not be reached, or the Job could not run.
	// In NeedsAPerson it counts the refences tried again, failed ones too.
	// +optional
	Attempts int32 `json:"attempts,omitempty"`

	// LastError is the newest failure of the current phase while it retries.
	// +optional
	LastError string `json:"lastError,omitempty"`

	// FailingSince is when the current phase first got no answer.
	// +optional
	FailingSince *metav1.Time `json:"failingSince,omitempty"`

	// NextAttemptAt is when the current phase's action is tried again; the
	// delay doubles with each try, up to ten minutes.
	// +optional
	NextAttemptAt *metav1.Time `json:"nextAttemptAt,omitempty"`

	// Generation counts the phases the rollback entered; the Job of a phase
	// carries it, so a Job of an earlier phase can be told apart.
	// +optional
	Generation int32 `json:"generation,omitempty"`

	// MigrationGeneration is the Migration's generation when the rollback
	// began; the Jobs of the rollback carry it.
	// +optional
	MigrationGeneration int64 `json:"migrationGeneration,omitempty"`

	// Ask is the question open while the machine is in NeedsAPerson; each
	// entry into NeedsAPerson asks a new one with a new id.
	// +optional
	Ask *RollbackQuestion `json:"ask,omitempty"`

	// Decision is the person's answer taken for the open question, kept while
	// the phases it led to run.
	// +optional
	Decision *RollbackDecisionRecord `json:"decision,omitempty"`

	// Refused is the last spec.resolve entry for the machine that was not
	// followed, with the reason: it named no open question, an older or a
	// future one, or the probe of the source's address contradicted it. It
	// changes nothing and is cleared when the entry is removed or an entry
	// that replaced it is taken.
	// +optional
	Refused *RollbackDecisionRecord `json:"refused,omitempty"`

	// Message says why the rollback turned to undoing, or what kept it from
	// ending clean.
	// +optional
	Message string `json:"message,omitempty"`
}

// RollbackQuestion is the question a rollback in NeedsAPerson asks a person.
type RollbackQuestion struct {
	// ID names the question; an answer in spec.resolve carries it.
	// +kubebuilder:validation:Required
	ID int64 `json:"id"`

	// What is asked.
	// +optional
	What string `json:"what,omitempty"`

	// Since is when the question was asked.
	// +optional
	Since *metav1.Time `json:"since,omitempty"`
}

// RollbackDecisionRecord is a person's answer as the controller read it.
type RollbackDecisionRecord struct {
	// Choice is the answer.
	// +kubebuilder:validation:Required
	Choice RollbackDecision `json:"choice"`

	// Ask is the id of the question the entry named.
	// +optional
	Ask int64 `json:"ask,omitempty"`

	// By is who wrote spec.resolve, from the managed fields; an annotation's
	// name stands beside it, marked not attested.
	// +optional
	By string `json:"by,omitempty"`

	// At is when the controller read the entry.
	// +optional
	At *metav1.Time `json:"at,omitempty"`

	// Reason says why a refused entry was not followed.
	// +optional
	Reason string `json:"reason,omitempty"`
}

// RollbackJob is the Job a rollback phase started.
type RollbackJob struct {
	// Phase is the rollback phase that started the Job.
	// +optional
	Phase RollbackPhase `json:"phase,omitempty"`

	// Generation is the rollback's generation when the Job started.
	// +optional
	Generation int32 `json:"generation,omitempty"`

	// Name is the Job's name.
	// +optional
	Name string `json:"name,omitempty"`

	// StartedAt is when the controller started the Job: while Outcome is
	// absent, a try runs since then.
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`

	// Outcome is the Job's outcome, absent until first seen.
	// +optional
	Outcome RollbackJobOutcome `json:"outcome,omitempty"`

	// Message describes the outcome.
	// +optional
	Message string `json:"message,omitempty"`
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
