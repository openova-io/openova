package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance/decisions"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// TestCompliance_RemediationMeasuredOnTheSubjectRoute_CMP085: through the
// aggregator as catalyst-api wires it, the subject route R5 reads a
// remediation request with the region's own measurement. It is open while
// the region's report reads the check fail, and the check stays fail; it is
// resolved once the report reads pass; and the same request is open again
// when the report reads fail once more.
func TestCompliance_RemediationMeasuredOnTheSubjectRoute_CMP085(t *testing.T) {
	reg, gvrs, lists := k8scache.NewRegistry(), map[string]schema.GroupVersionResource{}, map[schema.GroupVersionResource]string{}
	names := map[string]string{k8scache.KindComplianceModel: "ComplianceModelList", k8scache.KindComplianceDecision: "ComplianceDecisionList",
		"policyreport": "PolicyReportList", "clusterpolicyreport": "ClusterPolicyReportList"}
	for _, k := range k8scache.DefaultKinds {
		if list, ok := names[k.Name]; ok {
			k.Optional, gvrs[k.Name], lists[k.GVR] = false, k.GVR, list
			if err := reg.Add(k); err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(gvrs) != len(names) {
		t.Fatalf("the default kinds hold %d of the %d kinds the region needs", len(gvrs), len(names))
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), lists, testComplianceModel(kyverno("p"), 1))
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
	h := NewWithPDM(quietComplianceLogger(), &fakePDM{})
	h.SetComplianceHandler(c)
	r := chi.NewRouter()
	compliance.Register(r, h.CompliancePosture())
	srv := httptest.NewServer(r)
	defer srv.Close()

	reports := dyn.Resource(gvrs["policyreport"]).Namespace("ns1")
	report := func(result string) {
		t.Helper()
		pr := mkPolicyReport("ns1", "x", []map[string]any{{"policy": "p", "rule": "p", "result": result,
			"resources": []any{map[string]any{"kind": "Deployment", "namespace": "ns1", "name": "x"}}}})
		var err error
		if old, gerr := reports.Get(context.Background(), "x", metav1.GetOptions{}); gerr == nil {
			pr.SetResourceVersion(old.GetResourceVersion())
			_, err = reports.Update(context.Background(), pr, metav1.UpdateOptions{})
		} else {
			_, err = reports.Create(context.Background(), pr, metav1.CreateOptions{})
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	// read is the state of the request cd-fix and the result of the check p on route R5.
	read := func() (state, result string) {
		resp, err := http.Get(srv.URL + "/api/v1/sovereigns/acme/compliance/subjects/acme/ns1/Deployment/x")
		if err != nil {
			return "", ""
		}
		defer func() { _ = resp.Body.Close() }()
		var body struct {
			Findings  []struct{ Check, Result string } `json:"findings"`
			Decisions []struct{ Name, State string }   `json:"decisions"`
		}
		if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&body) != nil {
			return "", ""
		}
		for _, d := range body.Decisions {
			if d.Name == "cd-fix" {
				state = d.State
			}
		}
		for _, f := range body.Findings {
			if f.Check == "p" {
				result = f.Result
			}
		}
		return state, result
	}
	want := func(what, state, result string) {
		t.Helper()
		var s, res string
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if s, res = read(); s == state && res == result {
				return
			}
		}
		t.Fatalf("%s: route R5 reads the request %q and the check %q, want %q and %q", what, s, res, state, result)
	}

	report("fail")
	now := time.Now().UTC().Truncate(time.Second)
	due := now.Add(time.Hour)
	fix, err := decisions.Decision{Name: "cd-fix", Spec: decisions.Spec{Decision: decisions.Remediate, Target: decisions.Target{Check: "p", Namespace: "ns1"},
		Reason: decisions.Reason{Code: decisions.RemediationReason, Text: "The probe is added in the next release."}, RequestedBy: decisions.Identity{Email: "a@example.org"},
		RequestedAt: now, DueAt: &due}}.Object()
	if err == nil {
		_, err = dyn.Resource(gvrs[k8scache.KindComplianceDecision]).Create(context.Background(), fix, metav1.CreateOptions{})
	}
	if err != nil {
		t.Fatal(err)
	}
	want("the request while the check fails", decisions.StateOpen, "fail")
	report("pass")
	want("the request once the region measures the check pass", decisions.StateResolved, "pass")
	report("fail")
	want("the request when the finding returns", decisions.StateOpen, "fail")
}
