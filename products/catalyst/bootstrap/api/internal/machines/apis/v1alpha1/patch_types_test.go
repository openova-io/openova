package v1alpha1

import (
	"reflect"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestMaintenanceWindowAndPatchPolicyRoundTrip(t *testing.T) {
	at := metav1.NewTime(time.Date(2027, 3, 28, 1, 0, 0, 0, time.UTC).Local()) // a decoded time is local
	window := &MaintenanceWindow{
		ObjectMeta: metav1.ObjectMeta{Name: "nights", Namespace: "catalyst-infra"},
		Spec: MaintenanceWindowSpec{
			TimeZone: "Europe/Berlin",
			Spans:    []WindowSpan{{Days: []string{"sa", "su"}, Start: "01:00", Duration: "3h"}},
			Freezes:  []Freeze{{From: at, To: at, Reason: "year end"}},
		},
		Status: MaintenanceWindowStatus{Open: true, NextClose: &at},
	}
	wu, err := MaintenanceWindowToUnstructured(window)
	if err != nil || wu.GetAPIVersion() != "machines.openova.io/v1alpha1" || wu.GetKind() != "MaintenanceWindow" {
		t.Fatalf("apiVersion %q kind %q: %v", wu.GetAPIVersion(), wu.GetKind(), err)
	}
	windowOut, err := MaintenanceWindowFromUnstructured(wu)
	if err != nil {
		t.Fatal(err)
	}
	window.TypeMeta = windowOut.TypeMeta
	if !reflect.DeepEqual(window, windowOut) {
		t.Fatalf("round trip changed the MaintenanceWindow:\n in %+v\nout %+v", window, windowOut)
	}
	if _, err := PatchPolicyFromUnstructured(wu); err == nil {
		t.Fatal("a MaintenanceWindow was converted as a PatchPolicy")
	}

	days, percent, parallel := int32(14), int32(90), int32(2)
	policy := &PatchPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "fleet", Namespace: "catalyst-infra"},
		Spec: PatchPolicySpec{
			Namespaces:      []string{"acme"},
			MachineSelector: metav1.LabelSelector{MatchLabels: map[string]string{LabelClass: ClassVirtualMachine}},
			WindowRef:       LocalRef{Name: "nights"},
			Classifications: []string{ClassificationSecurity, ClassificationBugfix},
			MaxAgeDays:      &days,
			Rings: []Ring{
				{Name: "canary", MatchLabels: map[string]string{LabelRing: "canary"}, Soak: "2h", SuccessPercent: &percent},
				{Name: "rest", MatchLabels: map[string]string{}},
			},
			SerialBy:     "app",
			MaxParallel:  &parallel,
			Reboot:       RebootNever,
			HealthChecks: []HealthCheck{{Type: HealthCheckTCP, Port: 22}, {Type: HealthCheckHTTP, Port: 80, Path: "/", ExpectStatus: 200, Timeout: "5m"}},
			Approval:     &ApprovalRule{Required: true, Approvers: []string{"a@example.org"}},
		},
		Status: PatchPolicyStatus{Cycle: "01jq0000000000000000000000", CurrentRing: "canary", LastRunName: "fleet-01",
			Conditions: []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "RollingOut", LastTransitionTime: at}}},
	}
	pu, err := PatchPolicyToUnstructured(policy)
	if err != nil || pu.GetKind() != "PatchPolicy" {
		t.Fatalf("kind %q: %v", pu.GetKind(), err)
	}
	policyOut, err := PatchPolicyFromUnstructured(pu)
	if err != nil {
		t.Fatal(err)
	}
	policy.TypeMeta = policyOut.TypeMeta
	if !reflect.DeepEqual(policy, policyOut) {
		t.Fatalf("round trip changed the PatchPolicy:\n in %+v\nout %+v", policy, policyOut)
	}

	run := &MachineRun{
		ObjectMeta: metav1.ObjectMeta{Name: "fleet-01", Namespace: "catalyst-infra"},
		Spec: MachineRunSpec{Kind: RunKindPatch, PolicyRef: PolicyRef{Kind: "PatchPolicy", Name: "fleet"}, RequestedBy: RequestedByController,
			Ring: "canary", Approvals: []Approval{{By: "a@example.org", At: at}}, CancelRequested: true},
		Status: MachineRunStatus{Phase: RunCancelled},
	}
	ru, err := MachineRunToUnstructured(run)
	if err != nil {
		t.Fatal(err)
	}
	if by, _, _ := unstructured.NestedSlice(ru.Object, "spec", "approvals"); len(by) != 1 {
		t.Fatalf("spec.approvals %v", by)
	}
	runOut, err := MachineRunFromUnstructured(ru)
	if err != nil {
		t.Fatal(err)
	}
	run.TypeMeta = runOut.TypeMeta
	if !reflect.DeepEqual(run, runOut) {
		t.Fatalf("round trip changed the MachineRun:\n in %+v\nout %+v", run, runOut)
	}
}

// TestPatchStatusWritesRebootPending: a false rebootPending is written, so a later patch
// that rebooted clears an earlier true.
func TestPatchStatusWritesRebootPending(t *testing.T) {
	m := &Machine{ObjectMeta: metav1.ObjectMeta{Name: "vm-1", Namespace: "acme"}, Status: MachineStatus{Patch: &PatchStatus{LastRunName: "fleet-01"}}}
	u, err := MachineToUnstructured(m)
	if err != nil {
		t.Fatal(err)
	}
	if v, found, _ := unstructured.NestedBool(u.Object, "status", "patch", "rebootPending"); !found || v {
		t.Fatalf("status.patch.rebootPending found %v value %v", found, v)
	}
}
