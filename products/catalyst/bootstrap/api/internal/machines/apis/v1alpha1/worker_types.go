package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// MachineWorkerKind is the kind that makes one enrolled machine a worker of the
// cluster. Deleting it takes the machine out of the cluster again.
var MachineWorkerKind = GroupVersion.WithKind("MachineWorker")

// WorkerFinalizer holds a deleted MachineWorker until its machine left.
const WorkerFinalizer = "machines.openova.io/worker"

// The phases of a MachineWorker.
const (
	WorkerChecking = "Checking" // the machine is read; nothing is changed on it
	WorkerRefused  = "Refused"  // the machine does not join, the condition Ready says why
	WorkerJoining  = "Joining"  // the agent is installed, or its Node is not ready yet
	WorkerReady    = "Ready"    // the Node and the parts that run on every node are ready
	WorkerNotReady = "NotReady" // the Node was ready and is not now
	WorkerRemoving = "Removing" // the machine leaves the cluster
)

// MachineWorker is one machine the Sovereign did not create and that works in
// its cluster. The Node has the name of the MachineWorker.
type MachineWorker struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   MachineWorkerSpec   `json:"spec"`
	Status MachineWorkerStatus `json:"status,omitempty"`
}

// MachineWorkerSpec names the machine. It never changes: another machine is
// another MachineWorker.
type MachineWorkerSpec struct {
	MachineRef MachineRef `json:"machineRef"`
}

// MachineRef names a Machine in any namespace.
type MachineRef struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// MachineWorkerStatus is what the operations controller observed.
type MachineWorkerStatus struct {
	Phase string `json:"phase,omitempty"`
	// Attempt counts the Jobs made for the machine; Job is the one that runs.
	Attempt int64      `json:"attempt,omitempty"`
	Job     *WorkerJob `json:"job,omitempty"`
	// RetryAt is when the next Job may start after one that did not succeed.
	RetryAt *metav1.Time `json:"retryAt,omitempty"`
	// Facts is what the last check read of a machine that fits.
	Facts *WorkerFacts `json:"facts,omitempty"`
	// JoinRequestedAt is when the operations controller asked for a join secret of
	// this machine; nil while it wants none. The controller join-tokens makes and
	// takes back the secret after it.
	JoinRequestedAt *metav1.Time `json:"joinRequestedAt,omitempty"`
	// Grant is the join secret made for this machine; nil when there is none.
	// The controller join-tokens alone writes it.
	Grant *WorkerGrant `json:"grant,omitempty"`
	// JoinStarted is set before the first Job that changes the machine is made.
	JoinStarted bool `json:"joinStarted,omitempty"`
	// JoinedAt is when the agent was installed.
	JoinedAt *metav1.Time `json:"joinedAt,omitempty"`
	// Left is set when nothing of the cluster is on the machine any more.
	Left bool `json:"left,omitempty"`
	// ForgetBroken is set when a Job that takes the login off the machine logged
	// in and did not end well: a login that no longer opens after it is gone.
	ForgetBroken bool               `json:"forgetBroken,omitempty"`
	Conditions   []metav1.Condition `json:"conditions,omitempty"`
}

// WorkerJob is one runner Job on the machine.
type WorkerJob struct {
	Name      string      `json:"name"`
	Task      string      `json:"task"`
	StartedAt metav1.Time `json:"startedAt"`
}

// WorkerFacts is what the platform read of the machine.
type WorkerFacts struct {
	System       string `json:"system"`
	Architecture string `json:"architecture"`
	CPUs         int64  `json:"cpus"`
	MemoryMiB    int64  `json:"memoryMiB"`
	DiskMiB      int64  `json:"diskMiB"`
	MachineID    string `json:"machineID"`
	K3sVersion   string `json:"k3sVersion"`
}

// WorkerGrant names a join secret and when it ends; it never holds the secret.
// Version 0 is one that is being made, or whose making broke off.
type WorkerGrant struct {
	// TokenID is the id of the cluster's bootstrap token, which opens nothing.
	TokenID   string      `json:"tokenID"`
	Version   int64       `json:"version"`
	ExpiresAt metav1.Time `json:"expiresAt"`
}

// MachineWorkerFromUnstructured converts an unstructured object of kind MachineWorker.
func MachineWorkerFromUnstructured(u *unstructured.Unstructured) (*MachineWorker, error) {
	w := &MachineWorker{}
	return w, fromUnstructured(u, MachineWorkerKind, w)
}

// MachineWorkerToUnstructured converts a MachineWorker and sets its apiVersion and kind.
func MachineWorkerToUnstructured(w *MachineWorker) (*unstructured.Unstructured, error) {
	return toUnstructured(w, MachineWorkerKind)
}
