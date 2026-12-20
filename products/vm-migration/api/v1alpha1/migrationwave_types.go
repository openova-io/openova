package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Condition types and reasons of a MigrationWave. ConditionReady is shared
// with the other kinds.
const (
	// ConditionWindowMissed is True when the window closed while a machine
	// of the wave had not begun its cutover.
	ConditionWindowMissed = "WindowMissed"

	// ReasonWaveReady: every order entry names a Migration of the wave.
	ReasonWaveReady = "Ready"
	// ReasonOrderUnknown: an order entry names no Migration of the wave.
	ReasonOrderUnknown = "OrderUnknown"
	// ReasonWindowMissed: the window closed before every machine began its
	// cutover.
	ReasonWindowMissed = "WindowMissed"
	// ReasonWindowKept: no machine of the wave was left before its cutover
	// when the window closed, or the window is still open.
	ReasonWindowKept = "WindowKept"
)

// MigrationWaveSpec is the desired state of a MigrationWave.
//
// A Migration joins a wave by naming it in spec.wave. The wave is an extra
// gate on the Migration's own cutover: spec.cutover must still be reached and
// a rehearsal never cuts over. Inside the window at most maxInFlight machines
// of the wave are cutting over at once, a group of a plan is admitted whole,
// and the Migrations go in the order of spec.order. A Migration without a
// wave cuts over as it did before.
type MigrationWaveSpec struct {
	// Window is when the wave may begin cutovers.
	// +kubebuilder:validation:Required
	Window WaveWindow `json:"window"`

	// MaxInFlight is the most machines of the wave cutting over at once,
	// from Fencing to Validating. A group larger than it goes alone.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=50
	// +kubebuilder:default=5
	// +optional
	MaxInFlight int32 `json:"maxInFlight,omitempty"`

	// Order lists the Migrations of the wave in cutover order. A Migration
	// of the wave the list does not name goes after the listed ones, by name.
	// A Migration does not begin while one before it has a machine still
	// waiting for its cutover.
	// +kubebuilder:validation:MaxItems=200
	// +listType=set
	// +optional
	Order []WaveMember `json:"order,omitempty"`

	// ExtensionRef names the NetworkExtension whose gateway moves to the
	// Sovereign once the wave is accepted. status.readyForGatewayMove reports
	// when that is safe.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`
	// +optional
	ExtensionRef string `json:"extensionRef,omitempty"`
}

// WaveMember is the name of a Migration.
//
// +kubebuilder:validation:MaxLength=63
// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`
type WaveMember string

// WaveWindow is the time range in which a wave may begin cutovers.
//
// +kubebuilder:validation:XValidation:rule="self.notAfter > self.notBefore",message="spec.window.notAfter must be later than spec.window.notBefore"
type WaveWindow struct {
	// NotBefore is the earliest time a cutover of the wave may begin.
	// +kubebuilder:validation:Required
	NotBefore metav1.Time `json:"notBefore"`

	// NotAfter is the time after which no cutover of the wave begins.
	// +kubebuilder:validation:Required
	NotAfter metav1.Time `json:"notAfter"`
}

// MigrationWaveStatus is the observed state of a MigrationWave.
type MigrationWaveStatus struct {
	// ObservedGeneration is the generation the status describes.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions are Ready and WindowMissed.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// Counts are the machines of the wave's Migrations by stage.
	// +optional
	Counts WaveCounts `json:"counts,omitempty"`

	// ReadyForGatewayMove is true when every machine mapped onto the
	// extension's network is Accepted and no machine of a running Migration
	// still has a source address inside that network.
	// +optional
	ReadyForGatewayMove bool `json:"readyForGatewayMove,omitempty"`
}

// WaveCounts are the machines of a wave by stage.
type WaveCounts struct {
	// Total is every machine of the wave's Migrations.
	Total int32 `json:"total"`
	// Awaiting is the machines from Pending to AwaitingCutover.
	Awaiting int32 `json:"awaiting"`
	// CuttingOver is the machines from Fencing to Validating.
	CuttingOver int32 `json:"cuttingOver"`
	// Landed is the machines in Landed.
	Landed int32 `json:"landed"`
	// Accepted is the machines in Accepted.
	Accepted int32 `json:"accepted"`
	// Failed is the machines in Failed.
	Failed int32 `json:"failed"`
	// RolledBack is the machines in RolledBack.
	RolledBack int32 `json:"rolledBack"`
}

// MigrationWave groups Migrations into one cutover window with a limit on
// machines in flight and an order.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:path=migrationwaves,scope=Namespaced,shortName=mwave
// +kubebuilder:printcolumn:name="Not before",type=string,JSONPath=`.spec.window.notBefore`
// +kubebuilder:printcolumn:name="Not after",type=string,JSONPath=`.spec.window.notAfter`
// +kubebuilder:printcolumn:name="In flight",type=integer,JSONPath=`.status.counts.cuttingOver`
// +kubebuilder:printcolumn:name="Accepted",type=integer,JSONPath=`.status.counts.accepted`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="self.metadata.name.matches('^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$')",message="metadata.name must match ^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$"
type MigrationWave struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +kubebuilder:validation:Required
	Spec   MigrationWaveSpec   `json:"spec"`
	Status MigrationWaveStatus `json:"status,omitempty"`
}

// MigrationWaveList is a list of MigrationWave.
//
// +kubebuilder:object:root=true
type MigrationWaveList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []MigrationWave `json:"items"`
}

func init() {
	SchemeBuilder.Register(&MigrationWave{}, &MigrationWaveList{})
}
