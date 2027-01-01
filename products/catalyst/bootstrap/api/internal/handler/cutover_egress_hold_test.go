package handler

// SOV-694: the network the independence proof closed is open again shortly
// after it, also where the step was killed and could not open it itself.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	fakek8s "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/egresshold"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

const holdLeftKey = "egressHoldRegionsLeft"

// closedRegion is one region whose network the killed step left closed.
type closedRegion struct {
	mu     sync.Mutex
	closed bool
	silent bool // it accepts a call and never answers
	opened chan struct{}
}

func newClosedRegion() *closedRegion {
	return &closedRegion{closed: true, opened: make(chan struct{})}
}

func (r *closedRegion) setSilent(silent bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.silent = silent
}

// remove answers a removal of the hold, or waits as long as the caller does.
func (r *closedRegion) remove(ctx context.Context) error {
	r.mu.Lock()
	silent := r.silent
	r.mu.Unlock()
	if silent {
		<-ctx.Done()
		return ctx.Err()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		r.closed = false
		close(r.opened)
	}
	return nil
}

func (r *closedRegion) isClosed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closed
}

func (r *closedRegion) waitOpen(t *testing.T, name string, limit time.Duration) {
	t.Helper()
	select {
	case <-r.opened:
	case <-time.After(limit):
		t.Fatalf("the network of region %s is still closed %s after it could be opened", name, limit)
	}
}

// ServeHTTP is the Kubernetes API of a region other than the engine's own.
func (r *closedRegion) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if !strings.HasSuffix(req.URL.Path, "/ciliumclusterwidenetworkpolicies/cutover-egress-block") {
		http.Error(w, "unexpected "+req.URL.Path, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if req.Method == http.MethodDelete {
		if r.remove(req.Context()) != nil {
			return
		}
		_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Success"}`))
		return
	}
	if r.isClosed() {
		_, _ = w.Write([]byte(`{"kind":"CiliumClusterwideNetworkPolicy","apiVersion":"cilium.io/v2","metadata":{"name":"cutover-egress-block"}}`))
		return
	}
	w.WriteHeader(http.StatusNotFound)
	_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`))
}

// serverLine is the API server a kubeconfig names.
var serverLine = regexp.MustCompile(`server: \S+`)

// killedProof is a Sovereign of two regions whose proof's Job ended Failed
// after it had closed both.
type killedProof struct {
	client          *fakek8s.Clientset
	first, second   *closedRegion
	dir             string
	secondRegionKey string
}

func newKilledProof(t *testing.T) *killedProof {
	t.Helper()
	p := &killedProof{first: newClosedRegion(), second: newClosedRegion(), dir: t.TempDir(), secondRegionKey: "first-cloud-b"}
	t.Setenv("CATALYST_K8SCACHE_KUBECONFIGS_DIR", p.dir)
	t.Setenv("SOVEREIGN_FQDN", "sovereign.example.org")
	t.Setenv("CATALYST_CONFIGURED_REGIONS", "first-cloud-a,first-cloud-b")
	t.Setenv("CATALYST_CUTOVER_RECONCILER_ENABLED", "false")

	prior := reapCutoverEgressPolicy
	reapCutoverEgressPolicy = func(ctx context.Context, _ *cutoverDeps) error { return p.first.remove(ctx) }
	t.Cleanup(func() { reapCutoverEgressPolicy = prior })

	api := httptest.NewServer(p.second)
	t.Cleanup(func() { api.CloseClientConnections(); api.Close() })
	_, p.client = fakeHandlerWithCutover(t,
		makeCutoverStepCM("cutover-step-08-egress-block-test", "egress-block-test", 8, cutoverModeJob, minimalPodSpecYAML, ""),
		egressReapPreStatus(),
		makeFailedJobForStep("egress-block-test"),
		p.access(api.URL))
	return p
}

// access is the Secret the step mounts: it names the second region and holds its
// kubeconfig. No file lies on the engine's own disk (SOV-733).
func (p *killedProof) access(server string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: cutoverSecondaryKubeconfigsSecretName(), Namespace: cutoverTestNS},
		Data: map[string][]byte{
			p.secondRegionKey + ".yaml": []byte(serverLine.ReplaceAllString(completeKubeconfigSameCluster, "server: "+server)),
		},
	}
}

func (p *killedProof) killedJob(t *testing.T) *batchv1.Job {
	t.Helper()
	list, err := p.client.BatchV1().Jobs(cutoverTestNS).List(context.Background(), metav1.ListOptions{})
	if err != nil || len(list.Items) != 1 {
		t.Fatalf("jobs = %v, %v", list, err)
	}
	return &list.Items[0]
}

// engine is a fresh catalyst-api process on the same cluster.
func (p *killedProof) engine(t *testing.T) *Handler {
	t.Helper()
	h := NewWithPDM(silentLogger(), &fakePDM{})
	h.SetCutoverDepsFactory(func() (*cutoverDeps, error) { return &cutoverDeps{core: p.client, ns: cutoverTestNS}, nil })
	h.deployments.Store("dep694", &Deployment{ID: "dep694", Request: provisioner.Request{
		SovereignFQDN: "sovereign.example.org",
		Regions: []provisioner.RegionSpec{
			{Provider: "huawei", CloudRegion: "first-cloud-a"},
			{Provider: "huawei", CloudRegion: "first-cloud-b"},
		},
	}})
	shortEgressHoldTimes(h)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		h.StopCutoverEngine(ctx)
	})
	return h
}

// runStep lets the engine run the proof's step, which finds the killed Job. The
// result closes when the step has returned.
func (p *killedProof) runStep(t *testing.T, h *Handler) <-chan struct{} {
	t.Helper()
	done := make(chan struct{})
	result := p.stepResult(t, h)
	go func() { defer close(done); <-result }()
	return done
}

// stepResult is runStep with the step's own error.
func (p *killedProof) stepResult(t *testing.T, h *Handler) <-chan error {
	t.Helper()
	deps, err := h.cutoverDepsFor()
	if err != nil {
		t.Fatal(err)
	}
	steps, err := listCutoverSteps(context.Background(), deps)
	if err != nil || len(steps) != 1 {
		t.Fatalf("steps = %v, %v", steps, err)
	}
	result := make(chan error, 1)
	go func() {
		err := h.runCutoverStep(h.cutoverEngineContext(), deps, steps[0], 1, false, false)
		if err == nil {
			t.Error("a killed proof counts as a success")
		}
		result <- err
	}()
	return result
}

func (p *killedProof) waitLeft(t *testing.T, want string) {
	t.Helper()
	got := "unread"
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		cm, err := p.client.CoreV1().ConfigMaps(cutoverTestNS).Get(context.Background(), cutoverStatusConfigMapName(), metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if got = cm.Data[holdLeftKey]; got == want {
			return
		}
	}
	t.Fatalf("the status names %q as the regions left, want %q", got, want)
}

func TestKilledProof_ASilentRegionTakesNoTimeFromTheOthers(t *testing.T) {
	for _, silentIsFirst := range []bool{true, false} {
		name, silentKey := "the first region is silent", "primary"
		if !silentIsFirst {
			name, silentKey = "the second region is silent", "first-cloud-b"
		}
		t.Run(name, func(t *testing.T) {
			p := newKilledProof(t)
			silent, other := p.first, p.second
			if !silentIsFirst {
				silent, other = other, silent
			}
			silent.setSilent(true)

			h := p.engine(t)
			ended := p.runStep(t, h)
			other.waitOpen(t, "that answers", 3*time.Second)
			p.waitLeft(t, silentKey)
			if !silent.isClosed() {
				t.Fatal("the silent region is open although it never answered (harness)")
			}
			select {
			case <-ended:
			case <-time.After(5 * time.Second):
				t.Fatal("the step waits for a region that never answers")
			}

			silent.setSilent(false)
			silent.waitOpen(t, silentKey, 5*time.Second)
			p.waitLeft(t, "")
		})
	}
}

func TestKilledProof_ARestartedEngineOpensWhatIsLeft(t *testing.T) {
	p := newKilledProof(t)
	p.second.setSilent(true)

	first := p.engine(t)
	ended := p.runStep(t, first)
	p.first.waitOpen(t, "primary", 3*time.Second)
	p.waitLeft(t, p.secondRegionKey)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	first.StopCutoverEngine(ctx)
	if ctx.Err() != nil {
		t.Fatal("the engine did not stop")
	}
	<-ended
	time.Sleep(200 * time.Millisecond)
	p.second.setSilent(false)
	time.Sleep(500 * time.Millisecond)
	if !p.second.isClosed() {
		t.Fatal("the stopped engine opened the region (harness)")
	}

	next, stop := context.WithCancel(context.Background())
	defer stop()
	p.engine(t).StartCutoverReconciler(next)
	p.second.waitOpen(t, p.secondRegionKey, 5*time.Second)
	p.waitLeft(t, "")
}

// An engine that dies while the step's Job runs leaves nothing but the status:
// the regions are in it before there is a Job that can close one.
func TestProof_TheRegionsAreInTheStatusBeforeItsJobIsCreated(t *testing.T) {
	p := newKilledProof(t)
	if err := p.client.Tracker().Delete(batchv1.SchemeGroupVersion.WithResource("jobs"), cutoverTestNS, p.killedJob(t).Name); err != nil {
		t.Fatal(err)
	}
	atCreate := make(chan string, 1)
	installJobReactor(t, p.client, batchv1.JobFailed)
	p.client.PrependReactor("create", "jobs", func(clienttesting.Action) (bool, k8sruntime.Object, error) {
		// By the tracker: the client is locked while it answers this call.
		obj, err := p.client.Tracker().Get(corev1.SchemeGroupVersion.WithResource("configmaps"), cutoverTestNS, cutoverStatusConfigMapName())
		if err != nil {
			atCreate <- err.Error()
		} else {
			atCreate <- obj.(*corev1.ConfigMap).Data[holdLeftKey]
		}
		return false, nil, nil
	})
	<-p.runStep(t, p.engine(t))
	select {
	case got := <-atCreate:
		if want := p.secondRegionKey + ",primary"; got != want {
			t.Errorf("the status names %q when the Job is created, want %q", got, want)
		}
	default:
		t.Fatal("the step created no Job (harness)")
	}
	p.waitLeft(t, "")
}

// The step's Job runs: the hold is the proof itself, a restarted engine leaves
// it alone.
func TestRunningProof_ARestartedEngineLeavesTheHold(t *testing.T) {
	p := newKilledProof(t)
	job := p.killedJob(t)
	job.Status.Conditions = nil
	if _, err := p.client.BatchV1().Jobs(cutoverTestNS).UpdateStatus(context.Background(), job, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	h := p.engine(t)
	deps, _ := h.cutoverDepsFor()
	if err := patchCutoverStatus(context.Background(), deps, map[string]string{holdLeftKey: "first-cloud-b,primary"}); err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	h.StartCutoverReconciler(ctx)
	time.Sleep(600 * time.Millisecond)
	if !p.first.isClosed() || !p.second.isClosed() {
		t.Fatal("a region was opened under the running proof")
	}
	p.waitLeft(t, "first-cloud-b,primary")
}

// SOV-733: the engine of another Pod is in the step and has no Job at this
// moment: the hold is still its own, until its Lease has run out.
func TestRunningProof_AnotherEngineInTheStepKeepsTheHold(t *testing.T) {
	p := newKilledProof(t)
	h := p.engine(t)
	deps, _ := h.cutoverDepsFor()
	result := "step." + cutoverStepEgressBlockTest + ".result"
	if err := patchCutoverStatus(t.Context(), deps, map[string]string{holdLeftKey: "first-cloud-b,primary", result: "running"}); err != nil {
		t.Fatal(err)
	}
	leases := p.client.CoordinationV1().Leases(cutoverTestNS)
	if _, err := leases.Create(t.Context(), leaseHeldBy("another-pod", 0, 600), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	h.StartCutoverReconciler(t.Context())
	time.Sleep(600 * time.Millisecond)
	if !p.first.isClosed() || !p.second.isClosed() {
		t.Fatal("a region was opened under the proof of another engine")
	}
	p.waitLeft(t, "first-cloud-b,primary")

	if _, err := leases.Update(t.Context(), leaseHeldBy("another-pod", time.Hour, 600), metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	p.first.waitOpen(t, "primary", 5*time.Second)
	p.second.waitOpen(t, p.secondRegionKey, 5*time.Second)
	p.waitLeft(t, "")
}

// A region counts as open only once it was read back.
func TestEgressHoldOf_ARegionStillClosedAfterItsRemovalIsLeft(t *testing.T) {
	p := newKilledProof(t)
	h := p.engine(t)
	deps, _ := h.cutoverDepsFor()
	inst := egressHoldOf(h, deps)
	stuck := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Success"}`))
	}))
	defer stuck.Close()
	if _, err := p.client.CoreV1().Secrets(cutoverTestNS).Update(context.Background(), p.access(stuck.URL), metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := inst.Open(context.Background(), p.secondRegionKey); err == nil {
		t.Error("the removal was accepted, the hold still answers, and the region counts as open")
	}
	if err := inst.Open(context.Background(), "gone"); err == nil || errors.Is(err, context.Canceled) {
		t.Errorf("a region without a kubeconfig: %v, want an error", err)
	}
}

// SOV-733: the step's Pod was ended and the next one finds no node. The Job is
// not over and says nothing for hours: the engine ends it, opens the regions and
// says why.
func TestKilledProof_ANextPodThatCannotStartDoesNotKeepTheRegionsClosed(t *testing.T) {
	p := newKilledProof(t)
	job := p.killedJob(t)
	job.Status = batchv1.JobStatus{Failed: 1, Active: 1}
	if _, err := p.client.BatchV1().Jobs(cutoverTestNS).UpdateStatus(t.Context(), job, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	next := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: job.Name + "-next", Namespace: cutoverTestNS, Labels: map[string]string{"job-name": job.Name}},
		Status: corev1.PodStatus{Phase: corev1.PodPending, Conditions: []corev1.PodCondition{{
			Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: "Unschedulable", Message: "0/3 nodes are available",
		}}},
	}
	if _, err := p.client.CoreV1().Pods(cutoverTestNS).Create(t.Context(), next, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	result := p.stepResult(t, p.engine(t))
	p.first.waitOpen(t, "primary", 5*time.Second)
	p.second.waitOpen(t, p.secondRegionKey, 5*time.Second)
	select {
	case err := <-result:
		if err == nil || !strings.Contains(err.Error(), next.Name) || !strings.Contains(err.Error(), "0/3 nodes are available") {
			t.Errorf("the step says %v, want the next Pod and why it does not start", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the step still waits for its Job")
	}
	p.waitLeft(t, "")
	if list, err := p.client.BatchV1().Jobs(cutoverTestNS).List(t.Context(), metav1.ListOptions{}); err != nil || len(list.Items) != 0 {
		t.Errorf("the Job is still there and may start a Pod that closes a region again: %v, %v", list, err)
	}
}

// SOV-733: a list of the further regions that cannot be read is not an empty
// one: no proof begins, and the regions of an earlier one are opened later.
func TestProof_FurtherRegionsThatCannotBeReadAreNotMeasured(t *testing.T) {
	p := newKilledProof(t)
	if err := p.client.Tracker().Delete(batchv1.SchemeGroupVersion.WithResource("jobs"), cutoverTestNS, p.killedJob(t).Name); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	unread := true
	p.client.PrependReactor("get", "secrets", func(clienttesting.Action) (bool, k8sruntime.Object, error) {
		mu.Lock()
		defer mu.Unlock()
		if unread {
			return true, nil, errors.New("the API gives no answer")
		}
		return false, nil, nil
	})
	created := make(chan struct{}, 8)
	p.client.PrependReactor("create", "jobs", func(clienttesting.Action) (bool, k8sruntime.Object, error) {
		created <- struct{}{}
		return false, nil, nil
	})

	var err error
	select {
	case err = <-p.stepResult(t, p.engine(t)):
	case <-created:
		t.Fatal("the proof begins although its further regions are not measured")
	}
	if err == nil || !strings.Contains(err.Error(), "not measured") || !strings.Contains(err.Error(), "the API gives no answer") {
		t.Errorf("the step says %v, want that the regions are not measured and why", err)
	}
	p.waitLeft(t, egresshold.Unread)
	mu.Lock()
	unread = false
	mu.Unlock()
	p.second.waitOpen(t, p.secondRegionKey, 5*time.Second)
	p.waitLeft(t, "")
}
