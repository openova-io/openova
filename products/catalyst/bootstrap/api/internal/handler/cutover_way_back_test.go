package handler

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	fakek8s "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cutoverready"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cutoverreconcile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/registrypivot"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/wayback"
)

// settledRegions lets the check before the start find both regions on the same
// release, and the second one settled.
func settledRegions(t *testing.T, h *Handler) {
	t.Helper()
	object := func(apiVersion, kind, name string, fields map[string]any) k8sruntime.Object {
		u := &unstructured.Unstructured{Object: fields}
		u.SetAPIVersion(apiVersion)
		u.SetKind(kind)
		u.SetNamespace("flux-system")
		u.SetName(name)
		return u
	}
	region := func() (dynamic.Interface, error) {
		return dynfake.NewSimpleDynamicClientWithCustomListKinds(k8sruntime.NewScheme(), map[schema.GroupVersionResource]string{
			{Group: "source.toolkit.fluxcd.io", Version: "v1", Resource: "ocirepositories"}: "OCIRepositoryList",
			{Group: "helm.toolkit.fluxcd.io", Version: "v2", Resource: "helmreleases"}:      "HelmReleaseList",
		},
			object("v1", "ConfigMap", "sovereign-release", map[string]any{"data": map[string]any{"RELEASE_RUNNING_VERSION": "3.1.0"}}),
			object("source.toolkit.fluxcd.io/v1", "OCIRepository", "catalog", map[string]any{
				"spec":   map[string]any{"ref": map[string]any{"tag": "rc7"}},
				"status": map[string]any{"artifact": map[string]any{"revision": "rc7@sha256:aa"}},
			}),
			object("helm.toolkit.fluxcd.io/v2", "HelmRelease", "bp-a", map[string]any{
				"status": map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True"}}},
			}),
		), nil
	}
	saved := cutoverready.InCluster
	t.Cleanup(func() { cutoverready.InCluster = saved })
	cutoverready.InCluster = region
	h.dynamicFactory = func(string) (dynamic.Interface, error) { return region() }
}

// The way back of a pair, driven by the engine: the owner asks while the flip
// runs, both regions return, no automatic trigger starts the chain again, and
// the owner's own start runs every step a second time.
func TestCutover_FlipWayBackAndSecondFlip(t *testing.T) {
	ctx := context.Background()
	kc := regexp.MustCompile(`https://[0-9.]+:6443`).ReplaceAllString(completeKubeconfigSameCluster, "https://127.0.0.1:1")
	dir := t.TempDir()
	t.Setenv("CATALYST_K8SCACHE_KUBECONFIGS_DIR", dir)
	t.Setenv("SOVEREIGN_FQDN", recordWaitFQDN)
	t.Setenv("CATALYST_OTECH_FQDN", recordWaitFQDN)
	t.Setenv("CATALYST_CONFIGURED_REGIONS", twoRegions)
	t.Setenv("CATALYST_HANDOVER_EXPORT_BUDGET_SECONDS", "1")
	t.Setenv(envCutoverAckTolerance, "")
	if err := os.WriteFile(filepath.Join(dir, recordWaitDepID+"-"+recordWaitKey+".yaml"), []byte(kc), 0o600); err != nil {
		t.Fatal(err)
	}

	status := localOnlyStatusCM(map[string]string{"cp-1": "v1"})
	status.Data["registriesYamlActive"] = "v1"
	status.Data["phase"] = "HandedOver"
	flipPod := strings.ReplaceAll(minimalPodSpecYAML, "name: cutover-step", "name: upstream-flip")
	space := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: cutoverTestNS}}
	home := []k8sruntime.Object{
		makeCutoverStepCM("cutover-step-03-harbor-prewarm", cutoverStepHarborPrewarm, 1, cutoverModeJob, minimalPodSpecYAML, ""),
		makeCutoverStepCM("cutover-step-04-registry-pivot", cutoverStepRegistryPivot, 2, cutoverModeDaemonSetWait, "", registrypivot.DaemonSetName),
		makeCutoverStepCM("cutover-step-05-upstream-flip", cutoverStepUpstreamFlip, 3, cutoverModeJob, flipPod, ""),
		makeCutoverStepCM("cutover-step-06-ownership-pivot", "ownership-pivot", 4, cutoverModeJob, minimalPodSpecYAML, ""),
		pivotDS(1), status, space,
	}
	h, client := fakeHandlerWithCutover(t, home...)
	h.deployments.Store(recordWaitDepID, &Deployment{
		ID:      recordWaitDepID,
		Request: provisioner.Request{SovereignFQDN: recordWaitFQDN, Regions: recordWaitRegions()},
	})
	regionB := fakek8s.NewSimpleClientset(space.DeepCopy(), pivotDS(1), statusCM(registrypivot.FollowerStatusName, map[string]string{"cp-1": "v1"}))
	h.coreFactory = func(string) (kubernetes.Interface, error) { return regionB, nil }
	settledRegions(t, h)

	put := func(c kubernetes.Interface, name string, data map[string]string) {
		cm, err := c.CoreV1().ConfigMaps(cutoverTestNS).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Error(err)
			return
		}
		for k, v := range data {
			cm.Data[k] = v
		}
		if _, err := c.CoreV1().ConfigMaps(cutoverTestNS).Update(ctx, cm, metav1.UpdateOptions{}); err != nil {
			t.Error(err)
		}
	}
	active := func(c kubernetes.Interface, name string) string {
		cm, err := c.CoreV1().ConfigMaps(cutoverTestNS).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return cm.Data["registriesYamlActive"]
	}
	// Each wait gives the nodes their turn: they confirm the files asked for.
	ackClock(t, func(int) {
		for name, c := range map[string]kubernetes.Interface{cutoverStatusConfigMapName(): client, registrypivot.FollowerStatusName: regionB} {
			ack := "local-only"
			if active(c, name) == "v1" {
				ack = "v1"
			}
			put(c, name, map[string]string{"node.cp-1.registriesYaml": ack})
		}
	})

	installJobReactor(t, client, batchv1.JobComplete)
	asked := false
	var jobs []string
	client.PrependReactor("create", "jobs", func(action clienttesting.Action) (bool, k8sruntime.Object, error) {
		job := action.(clienttesting.CreateAction).GetObject().(*batchv1.Job)
		c := job.Spec.Template.Spec.Containers[0]
		switch {
		case slices.Contains(c.Args, "--back"):
			jobs = append(jobs, "back")
		case c.Name == "upstream-flip":
			jobs = append(jobs, "flip")
			if !asked {
				asked = true
				// The fake client is locked while a reactor runs: write to its store.
				maps := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
				stored, err := client.Tracker().Get(maps, cutoverTestNS, cutoverStatusConfigMapName())
				if err != nil {
					return true, nil, err
				}
				cm := stored.(*corev1.ConfigMap).DeepCopy()
				cm.Data[wayback.RequestKey] = "requested"
				if err := client.Tracker().Update(maps, cm, cutoverTestNS); err != nil {
					return true, nil, err
				}
			}
		case strings.Contains(job.Name, cutoverStepHarborPrewarm):
			jobs = append(jobs, "prewarm")
			put(regionB, registrypivot.FollowerStatusName, map[string]string{"registriesYamlActive": "v2"})
		default:
			jobs = append(jobs, "ownership")
		}
		return false, nil, nil
	})

	deps := &cutoverDeps{core: client, ns: cutoverTestNS}
	steps, err := listCutoverSteps(ctx, deps)
	if err != nil {
		t.Fatal(err)
	}
	h.runCutover(ctx, deps, steps, false)

	got := cutoverStatusOf(t, client)
	if want := []string{"prewarm", "flip", "back"}; !slices.Equal(jobs, want) {
		t.Fatalf("jobs = %v, want %v; status %v", jobs, want, got)
	}
	if !wayback.Held(got) || got["cutoverStartedAt"] != "" || got["step.upstream-flip.result"] != "" || got["lastError"] != "" {
		t.Fatalf("status after the way back = %v", got)
	}
	if a, b := active(client, cutoverStatusConfigMapName()), active(regionB, registrypivot.FollowerStatusName); a != "v1" || b != "v1" {
		t.Fatalf("registry files after the way back: %s and %s, want v1 in both regions", a, b)
	}
	left, err := client.BatchV1().Jobs(cutoverTestNS).List(ctx, metav1.ListOptions{})
	if err != nil || len(left.Items) != 0 {
		t.Fatalf("Jobs left after the way back: %d, %v", len(left.Items), err)
	}

	res, err := h.spawnCutoverEngine(ctx, deps, "internal")
	if err != nil || res.outcome != cutoverSpawnHandoverIncomplete {
		t.Fatalf("an automatic trigger after the way back: %+v, %v; want it held", res, err)
	}

	jobs = nil
	put(client, cutoverStatusConfigMapName(), wayback.Forward(got, cutoverreconcile.Cleared()))
	h.runCutover(ctx, deps, steps, true)
	got = cutoverStatusOf(t, client)
	if want := []string{"prewarm", "flip", "ownership"}; !slices.Equal(jobs, want) || got["cutoverComplete"] != "true" {
		t.Fatalf("second start: jobs = %v, want %v; status %v", jobs, want, got)
	}
}

// Without access to the second region the chain does not start: no Job runs,
// and the status says which region and why.
func TestCutover_DoesNotStartWithoutTheSecondRegion(t *testing.T) {
	h, client, deps, steps := recordWaitFixture(t, "1")
	h.deployments.Store(recordWaitDepID, &Deployment{
		ID:      recordWaitDepID,
		Request: provisioner.Request{SovereignFQDN: recordWaitFQDN, Regions: recordWaitRegions()},
	})
	h.coreFactory = func(string) (kubernetes.Interface, error) { return nil, errors.New("no route") }
	h.runCutover(context.Background(), deps, steps, false)

	got := cutoverStatusOf(t, client)
	if got["failedStep"] != cutoverready.StepSecondRegion || !strings.Contains(got["lastError"], "no route") {
		t.Errorf("failedStep = %q, lastError = %q; want %q with the reason", got["failedStep"], got["lastError"], cutoverready.StepSecondRegion)
	}
	jobs, err := client.BatchV1().Jobs(cutoverTestNS).List(context.Background(), metav1.ListOptions{})
	if err != nil || len(jobs.Items) != 0 {
		t.Errorf("%d Jobs were started, %v; want none", len(jobs.Items), err)
	}
}
