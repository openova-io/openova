package handler

import (
	"context"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance/decisions"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// TestCompliance_DecisionChangeFrames_CMP081: through the aggregator, the
// event of an active waiver sends a change frame of kind decision that names
// the waived workload, whose check is then waived; when the waiver ends, the
// expiry timer sends another, and the check fails again.
func TestCompliance_DecisionChangeFrames_CMP081(t *testing.T) {
	model := testComplianceModel(kyverno("p"), 1)
	model.Object["spec"].(map[string]any)["waivers"] = map[string]any{"requiredApprovals": int64(1), "maxDays": int64(90), "reasonCodes": []any{"fix-scheduled"}}
	reg, gvrs, lists := k8scache.NewRegistry(), map[string]schema.GroupVersionResource{}, map[schema.GroupVersionResource]string{}
	names := map[string]string{k8scache.KindComplianceModel: "ComplianceModelList", k8scache.KindComplianceDecision: "ComplianceDecisionList"}
	for _, k := range k8scache.DefaultKinds {
		if list, ok := names[k.Name]; ok {
			k.Optional, gvrs[k.Name], lists[k.GVR] = false, k.GVR, list
			if err := reg.Add(k); err != nil {
				t.Fatal(err)
			}
		}
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), lists, model)
	f, err := k8scache.NewFactory(k8scache.Config{Logger: quietComplianceLogger(), Registry: reg, Clusters: []k8scache.ClusterRef{{ID: "acme", DynamicClient: dyn}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.Stop)
	c := NewComplianceHandler(ComplianceConfig{}, quietComplianceLogger(), f, newFakeNATS())
	c.Start(context.Background())
	t.Cleanup(c.Stop)
	wctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := c.WaitReady(wctx); err != nil {
		t.Fatal(err)
	}
	if err := f.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	x := compliance.SubjectKey{Cluster: "acme", Namespace: "ns1", Kind: "Deployment", Name: "x"}
	result := func() compliance.Result {
		v, _ := c.model.Subject(x)
		for _, r := range v.Results {
			if r.Check == "p" {
				return r.Result
			}
		}
		return ""
	}
	publishToFactory(f, "policyreport", mkPolicyReport("ns1", "x", []map[string]any{{"policy": "p", "rule": "p", "result": "fail",
		"resources": []any{map[string]any{"kind": "Deployment", "namespace": "ns1", "name": "x"}}}}))
	waitFor(t, 5*time.Second, func() bool { return result() == compliance.Fail })
	ch, unsub := c.stream.Subscribe("acme")
	defer unsub()
	// decisionFrame waits for a change frame of kind decision that names the workload.
	decisionFrame := func(within time.Duration, what string) {
		t.Helper()
		for deadline := time.After(within); ; {
			select {
			case fr := <-ch:
				if d := string(fr.Data); fr.Event == compliance.EventChange && strings.Contains(d, `"decision"`) && strings.Contains(d, `"id":"acme/ns1/Deployment/x"`) {
					return
				}
			case <-deadline:
				t.Fatalf("%s: no change frame of kind decision named acme/ns1/Deployment/x within %s", what, within)
			}
		}
	}
	now := time.Now().UTC()
	expires := now.Add(3 * time.Second)
	waiver, err := decisions.Decision{Name: "cd-gate", Spec: decisions.Spec{Decision: decisions.Waive, Target: decisions.Target{Check: "p", Namespace: "ns1"},
		Reason: decisions.Reason{Code: "fix-scheduled", Text: "The fix ships with the next release."}, RequestedBy: decisions.Identity{Email: "a@example.org"},
		RequestedAt: now, ExpiresAt: &expires, Approvals: []decisions.Approval{{By: decisions.Identity{Email: "b@example.org"}, At: now, Verdict: decisions.VerdictApprove}}}}.Object()
	if err == nil {
		_, err = dyn.Resource(gvrs[k8scache.KindComplianceDecision]).Create(context.Background(), waiver, metav1.CreateOptions{})
	}
	if err != nil {
		t.Fatal(err)
	}
	decisionFrame(2*time.Second, "the decision event")
	if r := result(); r != compliance.Waived {
		t.Fatalf("after the decision event the check is %s, want waived", r)
	}
	decisionFrame(5*time.Second, "the expiry timer")
	if r := result(); r != compliance.Fail || time.Now().Before(expires) {
		t.Fatalf("after the timer's frame the check is %s at %s, want fail at or after %s", r, time.Now().UTC(), expires)
	}
}
