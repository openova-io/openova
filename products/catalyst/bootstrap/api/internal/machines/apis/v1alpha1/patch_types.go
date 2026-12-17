package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// The kinds of the patch roll-out.
var (
	MaintenanceWindowKind = GroupVersion.WithKind("MaintenanceWindow")
	PatchPolicyKind       = GroupVersion.WithKind("PatchPolicy")
)

// RunKindPatch is the kind of a MachineRun that patches the machines of one ring of a
// PatchPolicy over SSH.
const RunKindPatch = "patch"

// The phases of a patch run besides the phases of every run. A run waits in
// RunAwaitingApproval until an approver other than its requester approves it;
// RunCancelled is final, like the last three phases of every run.
const (
	RunAwaitingApproval = "AwaitingApproval"
	RunCancelled        = "Cancelled"
)

// The values of PatchPolicy.spec.classifications.
const (
	ClassificationSecurity = "security"
	ClassificationBugfix   = "bugfix"
	ClassificationAll      = "all"
)

// The values of PatchPolicy.spec.reboot.
const (
	RebootIfRequired = "IfRequired"
	RebootNever      = "Never"
)

// The values of PatchPolicy.spec.preSnapshot. IfAvailable patches a machine whose
// snapshot cannot be taken; Required refuses it.
const (
	PreSnapshotNever       = "Never"
	PreSnapshotIfAvailable = "IfAvailable"
	PreSnapshotRequired    = "Required"
)

// The types of a health check.
const (
	HealthCheckTCP  = "tcp"
	HealthCheckHTTP = "http"
)

// Defaults of PatchPolicy.spec; the definition sets the same values.
const (
	DefaultMaxAgeDays     = 30
	DefaultSoak           = "24h"
	DefaultSuccessPercent = 100
)

// MaintenanceWindow says when work that changes machines may start.
type MaintenanceWindow struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MaintenanceWindowSpec   `json:"spec"`
	Status            MaintenanceWindowStatus `json:"status,omitempty"`
}

// MaintenanceWindowSpec is the desired state of a MaintenanceWindow: weekly spans in an
// IANA time zone, and freezes in which nothing starts.
type MaintenanceWindowSpec struct {
	TimeZone string       `json:"timeZone"`
	Spans    []WindowSpan `json:"spans"`
	Freezes  []Freeze     `json:"freezes,omitempty"`
}

// WindowSpan opens the window on each of Days at the local time Start (HH:MM) for
// Duration (a Go duration of hours and minutes).
type WindowSpan struct {
	Days     []string `json:"days"`
	Start    string   `json:"start"`
	Duration string   `json:"duration"`
}

// Freeze keeps the window closed from From until To.
type Freeze struct {
	From   metav1.Time `json:"from"`
	To     metav1.Time `json:"to"`
	Reason string      `json:"reason"`
}

// MaintenanceWindowStatus is what the controller last read from the window.
type MaintenanceWindowStatus struct {
	Open       bool               `json:"open"`
	NextOpen   *metav1.Time       `json:"nextOpen,omitempty"`
	NextClose  *metav1.Time       `json:"nextClose,omitempty"`
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// PatchPolicy says which machines are patched, in which rings and inside which window.
type PatchPolicy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              PatchPolicySpec   `json:"spec"`
	Status            PatchPolicyStatus `json:"status,omitempty"`
}

// PatchPolicySpec is the desired state of a PatchPolicy. A nil pointer and an empty
// string take the default of the definition.
type PatchPolicySpec struct {
	Suspended       bool                 `json:"suspended,omitempty"`
	Namespaces      []string             `json:"namespaces,omitempty"`
	MachineSelector metav1.LabelSelector `json:"machineSelector"`
	WindowRef       LocalRef             `json:"windowRef"`
	Classifications []string             `json:"classifications,omitempty"`
	MaxAgeDays      *int32               `json:"maxAgeDays,omitempty"`
	Rings           []Ring               `json:"rings"`
	SerialBy        string               `json:"serialBy,omitempty"`
	MaxParallel     *int32               `json:"maxParallel,omitempty"`
	Reboot          string               `json:"reboot,omitempty"`
	HealthChecks    []HealthCheck        `json:"healthChecks,omitempty"`
	Approval        *ApprovalRule        `json:"approval,omitempty"`
	// HardeningBaselineRef names a HardeningBaseline in the namespace of the policy. In
	// the mode enforce the Job of a target applies its remediation after the patch.
	HardeningBaselineRef *LocalRef `json:"hardeningBaselineRef,omitempty"`
	// PreSnapshot says whether a VirtualMachineSnapshot of each target's machine is
	// taken before its patch Job: Never (the default, also when empty), IfAvailable or
	// Required.
	PreSnapshot string `json:"preSnapshot,omitempty"`
}

// Ring is one step of a roll-out: the machines that carry MatchLabels, the time the
// cycle waits after the ring's run has ended, and the share of its targets that must
// succeed.
type Ring struct {
	Name           string            `json:"name"`
	MatchLabels    map[string]string `json:"matchLabels"`
	Soak           string            `json:"soak,omitempty"`
	SuccessPercent *int32            `json:"successPercent,omitempty"`
}

// HealthCheck is one check the runner makes after patching. Its JSON form is the form the
// runner reads from --health-checks.
type HealthCheck struct {
	Type         string `json:"type"`
	Port         int32  `json:"port"`
	Path         string `json:"path,omitempty"`
	ExpectStatus int32  `json:"expectStatus,omitempty"`
	Timeout      string `json:"timeout,omitempty"`
}

// ApprovalRule says whether a run waits for approval and who may give it.
type ApprovalRule struct {
	Required  bool     `json:"required,omitempty"`
	Approvers []string `json:"approvers,omitempty"`
}

// PatchPolicyStatus is what the roll-out last did.
type PatchPolicyStatus struct {
	Cycle          string             `json:"cycle,omitempty"`
	CurrentRing    string             `json:"currentRing,omitempty"`
	LastRunName    string             `json:"lastRunName,omitempty"`
	RingFinishedAt *metav1.Time       `json:"ringFinishedAt,omitempty"`
	Conditions     []metav1.Condition `json:"conditions,omitempty"`
}

// Approval is one approval of a patch run: who gave it and when.
type Approval struct {
	By string      `json:"by"`
	At metav1.Time `json:"at"`
}

// PatchStatus is the patch state of a Machine: Machine.status.patch.
type PatchStatus struct {
	LastSuccessAt *metav1.Time `json:"lastSuccessAt,omitempty"`
	RebootPending bool         `json:"rebootPending"`
	LastRunName   string       `json:"lastRunName,omitempty"`
}

// MaintenanceWindowFromUnstructured converts an unstructured object of kind
// MaintenanceWindow.
func MaintenanceWindowFromUnstructured(u *unstructured.Unstructured) (*MaintenanceWindow, error) {
	w := &MaintenanceWindow{}
	return w, fromUnstructured(u, MaintenanceWindowKind, w)
}

// MaintenanceWindowToUnstructured converts a MaintenanceWindow and sets its apiVersion
// and kind.
func MaintenanceWindowToUnstructured(w *MaintenanceWindow) (*unstructured.Unstructured, error) {
	return toUnstructured(w, MaintenanceWindowKind)
}

// PatchPolicyFromUnstructured converts an unstructured object of kind PatchPolicy.
func PatchPolicyFromUnstructured(u *unstructured.Unstructured) (*PatchPolicy, error) {
	p := &PatchPolicy{}
	return p, fromUnstructured(u, PatchPolicyKind, p)
}

// PatchPolicyToUnstructured converts a PatchPolicy and sets its apiVersion and kind.
func PatchPolicyToUnstructured(p *PatchPolicy) (*unstructured.Unstructured, error) {
	return toUnstructured(p, PatchPolicyKind)
}
