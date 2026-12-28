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

// wayBackPair is a pair whose steps end at once and whose nodes confirm the
// files they are asked for at every wait of the engine.
type wayBackPair struct {
	t       *testing.T
	h       *Handler
	client  *fakek8s.Clientset
	regionB *fakek8s.Clientset
	deps    *cutoverDeps
	steps   []cutoverStep

	jobs []string // every Job the engine created, in order
	mark string   // step.upstream-flip.beganAt while the last flip Job is created
	// askAtFlip puts the owner's request into the record at the next flip.
	askAtFlip bool
	// stuck: the nodes of the second region do not take their own files back.
	stuck bool
	// prewarmB: harbor-prewarm asks the second region for the local files.
	prewarmB bool
}

func newWayBackPair(t *testing.T) *wayBackPair {
	t.Helper()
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
	follower := statusCM(registrypivot.FollowerStatusName, map[string]string{"cp-1": "v1"})
	follower.Data["registriesYamlActive"] = "v1"
	regionB := fakek8s.NewSimpleClientset(space.DeepCopy(), pivotDS(1), follower)
	h.coreFactory = func(string) (kubernetes.Interface, error) { return regionB, nil }
	settledRegions(t, h)

	p := &wayBackPair{t: t, h: h, client: client, regionB: regionB, prewarmB: true,
		deps: &cutoverDeps{core: client, ns: cutoverTestNS}}
	ackClock(t, func(int) {
		for name, c := range map[string]kubernetes.Interface{cutoverStatusConfigMapName(): client, registrypivot.FollowerStatusName: regionB} {
			ack := "local-only"
			if p.active(c, name) == "v1" {
				if p.stuck && c == kubernetes.Interface(regionB) {
					continue
				}
				ack = "v1"
			}
			p.put(c, name, map[string]string{"node.cp-1.registriesYaml": ack})
		}
	})
	installJobReactor(t, client, batchv1.JobComplete)
	client.PrependReactor("create", "jobs", p.created)

	steps, err := listCutoverSteps(ctx, p.deps)
	if err != nil {
		t.Fatal(err)
	}
	p.steps = steps
	return p
}

// created records a Job and does what the real step does to the regions.
func (p *wayBackPair) created(action clienttesting.Action) (bool, k8sruntime.Object, error) {
	job := action.(clienttesting.CreateAction).GetObject().(*batchv1.Job)
	c := job.Spec.Template.Spec.Containers[0]
	switch {
	case slices.Contains(c.Args, "--back"):
		p.jobs = append(p.jobs, "back")
	case c.Name == "upstream-flip":
		p.jobs = append(p.jobs, "flip")
		// The fake client is locked while a reactor runs: use its store.
		maps := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
		stored, err := p.client.Tracker().Get(maps, cutoverTestNS, cutoverStatusConfigMapName())
		if err != nil {
			return true, nil, err
		}
		cm := stored.(*corev1.ConfigMap).DeepCopy()
		p.mark = cm.Data["step.upstream-flip.beganAt"]
		if p.askAtFlip {
			p.askAtFlip = false
			cm.Data[wayback.RequestKey] = "requested"
			if err := p.client.Tracker().Update(maps, cm, cutoverTestNS); err != nil {
				return true, nil, err
			}
		}
	case strings.Contains(job.Name, cutoverStepHarborPrewarm):
		p.jobs = append(p.jobs, "prewarm")
		if p.prewarmB {
			p.put(p.regionB, registrypivot.FollowerStatusName, map[string]string{"registriesYamlActive": "v2"})
		}
	default:
		p.jobs = append(p.jobs, "ownership")
	}
	return false, nil, nil
}

func (p *wayBackPair) put(c kubernetes.Interface, name string, data map[string]string) {
	maps := c.CoreV1().ConfigMaps(cutoverTestNS)
	cm, err := maps.Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		p.t.Error(err)
		return
	}
	for k, v := range data {
		cm.Data[k] = v
	}
	if _, err := maps.Update(context.Background(), cm, metav1.UpdateOptions{}); err != nil {
		p.t.Error(err)
	}
}

func (p *wayBackPair) active(c kubernetes.Interface, name string) string {
	cm, err := c.CoreV1().ConfigMaps(cutoverTestNS).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		p.t.Error(err)
		return ""
	}
	return cm.Data["registriesYamlActive"]
}

// asks are the registry files both regions ask their nodes for.
func (p *wayBackPair) asks() [2]string {
	return [2]string{p.active(p.client, cutoverStatusConfigMapName()), p.active(p.regionB, registrypivot.FollowerStatusName)}
}

// run is one run of the engine; it answers the Jobs of that run and the record.
func (p *wayBackPair) run(resume bool) ([]string, map[string]string) {
	p.jobs = nil
	p.h.runCutover(context.Background(), p.deps, p.steps, resume)
	return p.jobs, cutoverStatusOf(p.t, p.client)
}

// ownerStarts writes what the owner's start writes, and runs the engine.
func (p *wayBackPair) ownerStarts() ([]string, map[string]string) {
	p.put(p.client, cutoverStatusConfigMapName(), wayback.Forward(cutoverStatusOf(p.t, p.client), cutoverreconcile.Cleared()))
	return p.run(true)
}

// The way back of a pair, driven by the engine: the owner asks while the flip
// runs, both regions return, no automatic trigger starts the chain again, and
// the owner's own start runs every step a second time.
func TestCutover_FlipWayBackAndSecondFlip(t *testing.T) {
	p := newWayBackPair(t)
	p.askAtFlip = true
	jobs, got := p.run(false)
	if want := []string{"prewarm", "flip", "back"}; !slices.Equal(jobs, want) {
		t.Fatalf("jobs = %v, want %v; status %v", jobs, want, got)
	}
	if !wayback.Held(got) || got["cutoverStartedAt"] != "" || got["step.upstream-flip.result"] != "" || got["lastError"] != "" {
		t.Fatalf("status after the way back = %v", got)
	}
	if asks := p.asks(); asks != [2]string{"v1", "v1"} {
		t.Fatalf("registry files after the way back: %v, want v1 in both regions", asks)
	}
	left, err := p.client.BatchV1().Jobs(cutoverTestNS).List(context.Background(), metav1.ListOptions{})
	if err != nil || len(left.Items) != 0 {
		t.Fatalf("Jobs left after the way back: %d, %v", len(left.Items), err)
	}

	res, err := p.h.spawnCutoverEngine(context.Background(), p.deps, "internal")
	if err != nil || res.outcome != cutoverSpawnHandoverIncomplete {
		t.Fatalf("an automatic trigger after the way back: %+v, %v; want it held", res, err)
	}

	jobs, got = p.ownerStarts()
	if want := []string{"prewarm", "flip", "ownership"}; !slices.Equal(jobs, want) || got["cutoverComplete"] != "true" {
		t.Fatalf("second start: jobs = %v, want %v; status %v", jobs, want, got)
	}
}

// A way back that fails after it asked the nodes leaves both regions on their
// own registry files. The owner's next start asks every region for the local
// ones again before it flips, and completes.
func TestCutover_StartAfterALateWayBackFailure(t *testing.T) {
	for name, fail := range map[string]func(t *testing.T, p *wayBackPair) (repair func()){
		"the nodes of the second region do not confirm": func(t *testing.T, p *wayBackPair) func() {
			p.stuck = true
			return func() { p.stuck = false }
		},
		"the Jobs of the chain cannot be removed": func(t *testing.T, p *wayBackPair) func() {
			refused := false
			p.client.PrependReactor("delete", "jobs", func(clienttesting.Action) (bool, k8sruntime.Object, error) {
				// Once, after every region was asked: only the last part fails.
				if !refused && p.active(p.regionB, registrypivot.FollowerStatusName) == "v1" {
					refused = true
					return true, nil, errors.New("refused")
				}
				return false, nil, nil
			})
			return func() {
				if !refused {
					t.Error("no removal of a Job was refused")
				}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := newWayBackPair(t)
			p.askAtFlip = true
			repair := fail(t, p)
			_, got := p.run(false)
			if !wayback.Failed(got) {
				t.Fatalf("the way back did not fail: %v", got)
			}
			if asks := p.asks(); asks != [2]string{"v1", "v1"} {
				t.Fatalf("the failure was not a late one: the regions ask for %v", asks)
			}
			repair()
			jobs, got := p.ownerStarts()
			if want := []string{"prewarm", "flip", "ownership"}; !slices.Equal(jobs, want) {
				t.Errorf("jobs of the owner's start = %v, want %v", jobs, want)
			}
			if asks := p.asks(); asks != [2]string{"v2", "v2"} {
				t.Errorf("the regions ask for %v, want v2 in both", asks)
			}
			if got["cutoverComplete"] != "true" {
				t.Errorf("the cutover did not complete: %s: %s", got["failedStep"], got["lastError"])
			}
		})
	}
}

// The flip commits for every region at once, so it waits until every region
// asks its nodes for the local registry and they confirm.
func TestCutover_NoFlipWhileARegionKeepsItsOwnFiles(t *testing.T) {
	p := newWayBackPair(t)
	p.prewarmB = false
	jobs, got := p.run(false)
	if want := []string{"prewarm"}; !slices.Equal(jobs, want) {
		t.Errorf("jobs = %v, want %v: the flip is committed before the second region is ready", jobs, want)
	}
	if got["failedStep"] != cutoverStepRegistryPivot {
		t.Errorf("failedStep = %q (%s), want %q", got["failedStep"], got["lastError"], cutoverStepRegistryPivot)
	}
}

// An engine that ends between the result of harbor-prewarm and the request for
// the local files leaves the request to the next one, which skips the step. It
// does not touch the operator's own setting.
func TestCutover_ResumeAsksForTheLocalFilesAfterASkippedPrewarm(t *testing.T) {
	for active, completes := range map[string]bool{"v1": true, "": true, "rollback": false} {
		t.Run("active="+active, func(t *testing.T) {
			p := newWayBackPair(t)
			p.put(p.client, cutoverStatusConfigMapName(), map[string]string{
				"cutoverStartedAt":           "2026-01-01T00:00:00Z",
				"step.harbor-prewarm.result": "success",
				"registriesYamlActive":       active,
			})
			p.put(p.regionB, registrypivot.FollowerStatusName, map[string]string{"registriesYamlActive": "v2"})
			jobs, got := p.run(true)
			if (got["cutoverComplete"] == "true") != completes {
				t.Errorf("cutoverComplete = %q, want it complete: %v: %s: %s", got["cutoverComplete"], completes, got["failedStep"], got["lastError"])
			}
			if slices.Contains(jobs, "prewarm") {
				t.Errorf("jobs = %v: the finished step ran again", jobs)
			}
			if !completes && got["registriesYamlActive"] != active {
				t.Errorf("registriesYamlActive = %q, want the operator's %q", got["registriesYamlActive"], active)
			}
		})
	}
}

// The engine itself leaves the mark that the flip began, before the Job of the
// flip exists, and a restart that empties the row of the step keeps it.
func TestCutover_EngineMarksTheFlipBeforeItsJob(t *testing.T) {
	p := newWayBackPair(t)
	_, got := p.run(false)
	if p.mark == "" {
		t.Error("the Job of the flip was created without step.upstream-flip.beganAt in the record")
	}
	for _, field := range []string{"result", "startedAt", "finishedAt", "jobName"} {
		got["step.upstream-flip."+field] = ""
	}
	if !wayback.FlipBegan(got) {
		t.Error("once its row is emptied, nothing in the record says that the flip began")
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
