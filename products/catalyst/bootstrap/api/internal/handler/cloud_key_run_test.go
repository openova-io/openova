package handler

import (
	"context"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/helmwatch"
)

// TestTheKeyReplacementRunsFromItsCronJob: an act of the owner on the cloud
// key starts one run as "Run now" does. The labels of the template are what
// admission lets the Job in by, the owner reference is what Running sees it
// by, and the beginning of its name is what tells the run that the owner
// asked for it (ckManual of sovereign-ops).
func TestTheKeyReplacementRunsFromItsCronJob(t *testing.T) {
	ctx := context.Background()
	meta := metav1.ObjectMeta{Namespace: "catalyst", Name: "cloud-key-replacement", UID: "u1"}
	raw := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "batch/v1", "kind": "CronJob",
		"metadata": map[string]any{"namespace": meta.Namespace, "name": meta.Name, "uid": string(meta.UID)},
		"spec": map[string]any{"jobTemplate": map[string]any{
			"metadata": map[string]any{"labels": map[string]any{"app.kubernetes.io/managed-by": "flux"}},
			"spec":     map[string]any{"activeDeadlineSeconds": int64(7)},
		}},
	}}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{helmwatch.CronJobGVR: "CronJobList", helmwatch.JobGVR: "JobList"}, raw)
	h := &Handler{
		cutoverDepsFactory: func() (*cutoverDeps, error) {
			return &cutoverDeps{core: fake.NewSimpleClientset(&batchv1.CronJob{ObjectMeta: meta}), ns: "catalyst"}, nil
		},
		endpointDeps: EndpointPrecheckDeps{DynamicClient: func() (dynamic.Interface, error) { return dyn, nil }},
	}
	start := OwnerKeyDeps(h).Replacement.Start
	// Two acts of one second ask for the same run: neither fails.
	for range 2 {
		if err := start(ctx); err != nil {
			t.Fatal(err)
		}
	}
	jobs, err := dyn.Resource(helmwatch.JobGVR).Namespace("catalyst").List(ctx, metav1.ListOptions{})
	if err != nil || len(jobs.Items) == 0 {
		t.Fatalf("%d runs, %v", len(jobs.Items), err)
	}
	job := jobs.Items[0]
	owners := job.GetOwnerReferences()
	limit, _, _ := unstructured.NestedInt64(job.Object, "spec", "activeDeadlineSeconds")
	if !strings.HasPrefix(job.GetName(), "cloud-key-replacement-manual-") || job.GetLabels()["app.kubernetes.io/managed-by"] != "flux" ||
		len(owners) != 1 || owners[0].Kind != "CronJob" || owners[0].Name != meta.Name || limit != 7 {
		t.Errorf("%+v", job.Object)
	}
}
