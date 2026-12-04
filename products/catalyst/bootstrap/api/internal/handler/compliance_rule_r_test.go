package handler

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance/adapters"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// The wiring of rule R (CMP-101) in the aggregator: on a Sovereign whose
// cache holds the cluster acme, every informer of the Pod, its owner kinds
// and the namespace synced (a list of its own: a kind runtimeSyncKinds
// lacks fails the test), the runtime source reads the stream only once the
// cache has synced, a detection sends a change frame of kind runtime that
// names its workload, and the deletion of its namespace closes the finding
// and sends one again.
func TestComplianceRuleRWiring(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "t99.omani.works")
	reg, lists := k8scache.NewRegistry(), map[schema.GroupVersionResource]string{}
	kinds := []string{"pod", "replicaset", "deployment", "statefulset", "daemonset", "job", "cronjob", "namespace"}
	if !reflect.DeepEqual(runtimeSyncKinds, kinds) {
		t.Fatalf("runtimeSyncKinds %v, want the Pod, every owner kind and the namespace %v", runtimeSyncKinds, kinds)
	}
	for _, k := range kinds {
		group, kind := "apps", map[string]string{"replicaset": "ReplicaSet", "deployment": "Deployment", "statefulset": "StatefulSet", "daemonset": "DaemonSet"}[k]
		switch k {
		case "job", "cronjob":
			group, kind = "batch", map[string]string{"job": "Job", "cronjob": "CronJob"}[k]
		case "pod", "namespace":
			group, kind = "", map[string]string{"pod": "Pod", "namespace": "Namespace"}[k]
		}
		gvr := schema.GroupVersionResource{Group: group, Version: "v1", Resource: k + "s"}
		if err := reg.Add(k8scache.Kind{Name: k, GVR: gvr, Namespaced: k != "namespace"}); err != nil {
			t.Fatal(err)
		}
		lists[gvr] = kind + "List"
	}
	ns := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": "cmp-gate"}}}
	pod := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Pod", "metadata": map[string]any{"name": "shadow-reader", "namespace": "cmp-gate"}}}
	f, err := k8scache.NewFactory(k8scache.Config{Logger: quietComplianceLogger(), Registry: reg,
		Clusters: []k8scache.ClusterRef{{ID: "acme", DynamicClient: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), lists, []runtime.Object{ns, pod}...)}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.Stop)
	c := NewComplianceHandler(ComplianceConfig{}, quietComplianceLogger(), f, nil)
	// The runtime block of the chart's model: this cache holds no model.
	c.runtime.Rules = func(string) *compliance.RuntimeRules {
		return &compliance.RuntimeRules{MinPriority: "warning", OpenDays: 7}
	}
	if c.runtime.Synced == nil || c.runtime.Synced() {
		t.Fatal("the runtime source reads the stream before the cache has synced")
	}
	if err := f.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, c.runtime.Synced)
	c.Start(context.Background())
	t.Cleanup(c.Stop)
	wctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := c.WaitReady(wctx); err != nil {
		t.Fatal(err)
	}
	frames, unsub := c.stream.Subscribe("acme")
	defer unsub()
	frame := func(what, scope string) {
		t.Helper()
		for deadline := time.After(3 * time.Second); ; {
			select {
			case fr := <-frames:
				if fr.Event == compliance.EventChange && strings.Contains(string(fr.Data), `"kinds":["runtime"]`) && strings.Contains(string(fr.Data), scope) {
					return
				}
			case <-deadline:
				t.Fatalf("%s: no change frame of kind runtime named %s within 3s", what, scope)
			}
		}
	}
	c.runtime.Add(adapters.RuntimeEvent{Rule: "Read sensitive file untrusted", Priority: "warning", Time: time.Now(), Namespace: "cmp-gate", Pod: "shadow-reader"})
	frame("a detection", `"id":"acme/cmp-gate/Pod/shadow-reader"`)
	if fs := c.runtime.Findings(); len(fs) != 1 || fs[0].Unattributed {
		t.Fatalf("findings %+v: want the attributed finding of the Pod", fs)
	}
	f.Publish(k8scache.Event{Cluster: "acme", Kind: "namespace", Type: k8scache.EventDeleted, Object: ns})
	frame("the namespace deleted", `"id":"acme/cmp-gate"`)
	if fs := c.runtime.Findings(); len(fs) != 0 {
		t.Fatalf("findings %+v: the namespace deleted leaves none open", fs)
	}
}

// A change of an unattributed finding: publishRuntime names the scopes of its namespace's workloads, none other.
func TestComplianceRuntimeChangeOfAnUnattributedFindingNamesItsNamespace(t *testing.T) {
	_, c, _, f := newComplianceTestRig(t)
	frames, unsub := c.stream.Subscribe("acme")
	defer unsub()
	publishModel(f, k8scache.EventAdded, testComplianceModel(kyverno("p"), 1))
	for _, ns := range []string{"ns1", "ns2"} {
		publishToFactory(f, "policyreport", mkPolicyReport(ns, "x", []map[string]any{{"policy": "p", "rule": "p", "result": "fail", "resources": []any{map[string]any{"kind": "Deployment", "namespace": ns, "name": "x"}}}}))
	}
	waitFor(t, 2*time.Second, func() bool { return len(c.model.Current("acme")) == 2 })
	time.Sleep(2 * compliance.ChangeWindow) // the frames of the reports sent: the next change frame is the runtime change alone
	for len(frames) > 0 {
		<-frames
	}
	c.publishRuntime(adapters.RuntimeChange{Cluster: "acme", Subjects: []compliance.Subject{{Key: compliance.SubjectKey{Cluster: "acme", Namespace: "ns1", Kind: "Pod", Name: "x-1-gone"}}}, Namespaces: []string{"ns1"}})
	time.Sleep(2 * compliance.ChangeWindow)
	d := ""
	for len(frames) > 0 {
		if fr := <-frames; fr.Event == compliance.EventChange {
			d = string(fr.Data)
		}
	}
	if !strings.Contains(d, `"kinds":["runtime"]`) || !strings.Contains(d, `{"scope":"workload","id":"acme/ns1/Deployment/x"}`) || strings.Contains(d, "acme/ns2") {
		t.Fatalf("change frame %s: want kind runtime and the workload of the namespace of the unattributed finding, none of another", d)
	}
}
