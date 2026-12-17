package v1alpha1

import (
	"reflect"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestTestScopeRoundTrip(t *testing.T) {
	at := metav1.NewTime(time.Date(2027, 3, 28, 1, 0, 0, 0, time.UTC).Local()) // a decoded time is local
	scope := &TestScope{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "catalyst-infra",
			Annotations: map[string]string{AnnotationKillRequestedAt: "2027-03-28T01:00:00Z"}},
		Spec: TestScopeSpec{
			Enabled:         true,
			Namespaces:      []string{"acme"},
			MachineSelector: metav1.LabelSelector{MatchLabels: map[string]string{LabelClass: ClassVirtualMachine}},
			Ports:           []int32{80, 443, 8443},
			Profiles:        []string{"web-passive", "network-passive"},
			WindowRef:       LocalRef{Name: "nights"},
			ExpiresAt:       at,
			MaxRunDuration:  "2h",
			RateLimit:       &RateLimit{RequestsPerSecond: 20},
			Approvers:       []string{"a@example.org"},
			RearmAfter:      &at,
		},
		Status: TestScopeStatus{KilledAt: &at, ResolvedTargets: 3,
			Conditions: []metav1.Condition{{Type: "Ready", Status: metav1.ConditionFalse, Reason: "Killed", LastTransitionTime: at}}},
	}
	u, err := TestScopeToUnstructured(scope)
	if err != nil || u.GetAPIVersion() != "machines.openova.io/v1alpha1" || u.GetKind() != "TestScope" {
		t.Fatalf("apiVersion %q kind %q: %v", u.GetAPIVersion(), u.GetKind(), err)
	}
	out, err := TestScopeFromUnstructured(u)
	if err != nil {
		t.Fatal(err)
	}
	scope.TypeMeta = out.TypeMeta
	if !reflect.DeepEqual(scope, out) {
		t.Fatalf("round trip changed the TestScope:\n in %+v\nout %+v", scope, out)
	}
	if _, err := PatchPolicyFromUnstructured(u); err == nil {
		t.Fatal("a TestScope was converted as a PatchPolicy")
	}
	policy, err := PatchPolicyToUnstructured(&PatchPolicy{ObjectMeta: metav1.ObjectMeta{Name: "p"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := TestScopeFromUnstructured(policy); err == nil {
		t.Fatal("a PatchPolicy was converted as a TestScope")
	}
}
