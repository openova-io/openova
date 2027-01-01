package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// TestScopeKind is the kind of the scope a test run must name: the machines, ports and
// profiles a sovereign-admin allows to be tested, and until when.
var TestScopeKind = GroupVersion.WithKind("TestScope")

// RunKindTest is the kind of a MachineRun that tests the reachable services of the
// machines of one TestScope from the cluster, one Job per machine.
const RunKindTest = "test"

// RunKilled is the final phase of a test run, and the outcome of each of its targets, that
// a kill stopped before it finished.
const RunKilled = "Killed"

// AnnotationKillRequestedAt on a TestScope asks the controller to stop every unfinished
// run of the scope at once: its Jobs and their egress policies are deleted and the runs
// end Killed. The scope starts nothing more until spec.rearmAfter is later than the kill.
// The controller only reads it: the kill route writes status.killedAt instead.
const AnnotationKillRequestedAt = "machines.openova.io/kill-requested-at"

// The defaults and limits of a TestScope.
const (
	DefaultTestMaxRunDuration    = "1h"
	MaxTestRunDurationSeconds    = 4 * 3600
	DefaultTestRequestsPerSecond = 10
	MaxTestRequestsPerSecond     = 50
)

// DefaultTestPorts are the ports a TestScope allows when it names none.
var DefaultTestPorts = []int32{80, 443}

// TestScope is what one test run may reach: the selected machines, the listed ports, the
// named profiles, during the named window, until expiresAt.
type TestScope struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   TestScopeSpec   `json:"spec"`
	Status TestScopeStatus `json:"status,omitempty"`
}

// TestScopeSpec is what a sovereign-admin declares. Every field that bounds a test is
// required or has a default: a scope that leaves one out allows less, never more.
type TestScopeSpec struct {
	// Enabled is off by default: a scope allows nothing until it is switched on.
	Enabled bool `json:"enabled,omitempty"`
	// Namespaces are the namespaces whose Machines the scope may select; empty means the
	// scope's own namespace.
	Namespaces      []string             `json:"namespaces,omitempty"`
	MachineSelector metav1.LabelSelector `json:"machineSelector"`
	// Ports are the ports a test may reach; empty means DefaultTestPorts.
	Ports []int32 `json:"ports,omitempty"`
	// Profiles are the test profiles the scope allows.
	Profiles  []string    `json:"profiles"`
	WindowRef LocalRef    `json:"windowRef"`
	ExpiresAt metav1.Time `json:"expiresAt"`
	// MaxRunDuration bounds each Job of a run; empty means DefaultTestMaxRunDuration.
	MaxRunDuration string     `json:"maxRunDuration,omitempty"`
	RateLimit      *RateLimit `json:"rateLimit,omitempty"`
	// Approvers may approve a run of the scope; the requester never approves their own.
	Approvers []string `json:"approvers"`
	// RearmAfter, when later than status.killedAt, lets the scope start runs again from
	// that time on.
	RearmAfter *metav1.Time `json:"rearmAfter,omitempty"`
}

// RateLimit bounds the requests a test sends to one machine.
type RateLimit struct {
	RequestsPerSecond int32 `json:"requestsPerSecond,omitempty"`
}

// TestScopeStatus is what the controller observed. KilledAt is the time of the last kill,
// written by the kill route, or by the controller for a kill asked by the annotation.
type TestScopeStatus struct {
	KilledAt        *metav1.Time       `json:"killedAt,omitempty"`
	ResolvedTargets int32              `json:"resolvedTargets,omitempty"`
	Conditions      []metav1.Condition `json:"conditions,omitempty"`
}

// TestScopeFromUnstructured converts an unstructured object of kind TestScope.
func TestScopeFromUnstructured(u *unstructured.Unstructured) (*TestScope, error) {
	s := &TestScope{}
	return s, fromUnstructured(u, TestScopeKind, s)
}

// TestScopeToUnstructured converts a TestScope and sets its apiVersion and kind.
func TestScopeToUnstructured(s *TestScope) (*unstructured.Unstructured, error) {
	return toUnstructured(s, TestScopeKind)
}
