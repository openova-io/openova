package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	fakek8s "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cutoverreconcile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/jobs"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/releasehold"
)

// holdBench is one cluster on which several API processes run one after another.
type holdBench struct {
	t       *testing.T
	h       *Handler
	cluster *fakek8s.Clientset
	mu      sync.Mutex
	now     time.Time
	ran     []string // steps in the order in which their Jobs were created
	found   string   // the pivot's fact in the status when the Job of the release began
}

func newHoldBench(t *testing.T, hours string) *holdBench {
	t.Helper()
	t.Setenv(releasehold.EnvHours, hours)
	b := &holdBench{t: t, now: time.Now().UTC().Truncate(time.Second).Add(time.Hour)}
	old := releasehold.Now
	releasehold.Now = func() time.Time { b.mu.Lock(); defer b.mu.Unlock(); return b.now }
	t.Cleanup(func() { releasehold.Now = old })

	b.h, b.cluster = fakeHandlerWithCutover(t,
		makeCutoverStepCM("cutover-step-04-ownership-pivot", cutoverreconcile.PivotStep, 4, cutoverModeJob, minimalPodSpecYAML, ""),
		makeCutoverStepCM("cutover-step-05-parent-release", cutoverreconcile.ReleaseStep, 5, cutoverModeJob, minimalPodSpecYAML, ""),
		makeCutoverStepCM("cutover-step-06-egress-block-test", "egress-block-test", 6, cutoverModeJob, minimalPodSpecYAML, ""),
		&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: cutoverStatusConfigMapName(), Namespace: cutoverTestNS},
			Data:       map[string]string{"cutoverComplete": "false"},
		})
	installJobReactor(t, b.cluster, batchv1.JobComplete)
	b.cluster.PrependReactor("create", "jobs", func(a clienttesting.Action) (bool, k8sruntime.Object, error) {
		job := a.(clienttesting.CreateAction).GetObject().(*batchv1.Job)
		b.mu.Lock()
		defer b.mu.Unlock()
		step := job.Labels[cutoverStepLabelKey]
		b.ran = append(b.ran, step)
		switch step { // what the two steps write and read (core/cmd/sovereign-ops)
		case cutoverreconcile.PivotStep:
			b.edit(func(s map[string]string) { s["pivot.plan-gate"], s["pivotOwed"] = "done", "" })
		case cutoverreconcile.ReleaseStep:
			b.edit(func(s map[string]string) { b.found, s["custodyHolder"] = s["pivot.plan-gate"], "self" })
		}
		return false, nil, nil
	})
	// The fake watch sends the events of every Job; the engine asks for one by its name.
	b.cluster.PrependWatchReactor("jobs", func(a clienttesting.Action) (bool, watch.Interface, error) {
		w, err := b.cluster.Tracker().Watch(a.GetResource(), a.GetNamespace())
		if err != nil {
			return true, nil, err
		}
		wanted := a.(clienttesting.WatchAction).GetWatchRestrictions().Fields
		return true, watch.Filter(w, func(ev watch.Event) (watch.Event, bool) {
			job, ok := ev.Object.(*batchv1.Job)
			return ev, !ok || wanted.Matches(fields.Set{"metadata.name": job.Name})
		}), nil
	})
	return b
}

// edit changes the status past the engine. It goes to the tracker, because the
// fake client is locked while a reactor runs.
func (b *holdBench) edit(change func(map[string]string)) {
	gvr := corev1.SchemeGroupVersion.WithResource("configmaps")
	obj, err := b.cluster.Tracker().Get(gvr, cutoverTestNS, cutoverStatusConfigMapName())
	if err != nil {
		b.t.Error(err)
		return
	}
	cm := obj.DeepCopyObject().(*corev1.ConfigMap)
	if cm.Data == nil {
		cm.Data = map[string]string{}
	}
	change(cm.Data)
	if err := b.cluster.Tracker().Update(gvr, cm, cutoverTestNS); err != nil {
		b.t.Error(err)
	}
}

// empty removes everything from the status, as somebody with rights in the cluster can.
func (b *holdBench) empty() { b.edit(func(s map[string]string) { clear(s) }) }

// restart replaces the process: a new handler on the same cluster.
func (b *holdBench) restart() {
	b.h = NewWithPDM(silentLogger(), &fakePDM{})
	b.h.SetCutoverDepsFactory(func() (*cutoverDeps, error) { return &cutoverDeps{core: b.cluster, ns: cutoverTestNS}, nil })
}

func (b *holdBench) setNow(t time.Time) { b.mu.Lock(); defer b.mu.Unlock(); b.now = t }

func (b *holdBench) steps() string { b.mu.Lock(); defer b.mu.Unlock(); return strings.Join(b.ran, " ") }

func (b *holdBench) status() map[string]string {
	b.t.Helper()
	cm, err := b.cluster.CoreV1().ConfigMaps(cutoverTestNS).Get(context.Background(), cutoverStatusConfigMapName(), metav1.GetOptions{})
	if err != nil {
		b.t.Fatal(err)
	}
	return cm.Data
}

// start calls the owner's start route and waits for the end of the run.
func (b *holdBench) start(want int) string {
	b.t.Helper()
	rec := httptest.NewRecorder()
	b.h.HandleCutoverStart(rec, httptest.NewRequest(http.MethodPost, "/api/v1/sovereign/cutover/start", nil))
	if rec.Code != want {
		b.t.Fatalf("start = %d, want %d; body=%s", rec.Code, want, rec.Body.String())
	}
	waitCutoverIdle(b.t, b.h)
	return rec.Body.String()
}

func (b *holdBench) fire() {
	b.t.Helper()
	ops := cutoverOps(b.h)
	if _, err := ops.Read(context.Background()); err != nil { // Fire uses what Read opened
		b.t.Fatal(err)
	}
	if _, err := ops.Fire(context.Background()); err != nil {
		b.t.Fatal(err)
	}
	waitCutoverIdle(b.t, b.h)
}

const allSteps = "ownership-pivot parent-release egress-block-test"

func TestReleaseHold_NoHoursIsTodaysOrder(t *testing.T) {
	for _, hours := range []string{"", "0"} {
		b := newHoldBench(t, hours)
		b.start(http.StatusOK)
		if b.steps() != allSteps || b.status()["cutoverComplete"] != "true" {
			t.Fatalf("hours %q: steps %q, status %v", hours, b.steps(), b.status())
		}
		for k := range b.status() {
			if strings.HasPrefix(k, "releaseHold.") {
				t.Errorf("hours %q: %s was written", hours, k)
			}
		}
	}
}

// The whole life of a hold: nothing releases before its end, no source, no
// restart and no changed setting moves it, and it then goes on by itself.
func TestReleaseHold_StandsUntilItsEndAndGoesOnByItself(t *testing.T) {
	b := newHoldBench(t, "6")
	b.start(http.StatusOK)
	if b.steps() != "ownership-pivot" {
		t.Fatalf("steps = %q, want the pivot alone", b.steps())
	}
	held := b.status()
	until, err := time.Parse(time.RFC3339, held[cutoverreconcile.HoldUntilKey])
	started, err2 := time.Parse(time.RFC3339, held[cutoverreconcile.HoldStartedKey])
	if err != nil || err2 != nil || until.Sub(started) != 6*time.Hour || held[cutoverreconcile.HoldHoursKey] != "6" {
		t.Fatalf("the record = %v", held)
	}
	if held["failedStep"] != "" || held["currentStep"] != "" || held[cutoverreconcile.CountKey] != "" || held["cutoverComplete"] != "false" {
		t.Errorf("the hold looks like a failure, a running step or an attempt: %v", held)
	}

	t.Setenv(releasehold.EnvHours, "24")
	for _, now := range []time.Time{started.Add(time.Minute), until.Add(-time.Second)} {
		b.setNow(now)
		b.restart()
		b.h.ResumeInterruptedCutover(context.Background())
		waitCutoverIdle(t, b.h)
		b.fire()
		releasehold.Pass(context.Background(), cutoverOps(b.h), b.h.log)
		b.h.runCutoverReconcilePass(context.Background())
		if body := b.start(http.StatusConflict); !strings.Contains(body, "release-hold") || !strings.Contains(body, until.Format(time.RFC3339)) {
			t.Errorf("the refused start says %s", body)
		}
		if b.steps() != "ownership-pivot" || !reflect.DeepEqual(b.status(), held) {
			t.Fatalf("at %s: steps %q, status %v, want unchanged %v", now, b.steps(), b.status(), held)
		}
	}

	b.setNow(until)
	b.restart()
	releasehold.Pass(context.Background(), cutoverOps(b.h), b.h.log) // the pass of a Sovereign whose reconciler is dormant
	waitCutoverIdle(t, b.h)
	done := b.status()
	if b.steps() != allSteps || done["cutoverComplete"] != "true" || done["failedStep"] != "" {
		t.Fatalf("after the end: steps %q, status %v", b.steps(), done)
	}
	for _, k := range []string{cutoverreconcile.HoldStartedKey, cutoverreconcile.HoldUntilKey, cutoverreconcile.HoldHoursKey, "cutoverStartedAt"} {
		if done[k] != held[k] {
			t.Errorf("%s moved from %q to %q", k, held[k], done[k])
		}
	}
}

// The restricted pass starts nothing where no hold is asked for.
func TestReleaseHold_DormantPassStartsNothingWithoutAHold(t *testing.T) {
	b := newHoldBench(t, "0")
	for _, data := range []map[string]string{
		{"cutoverComplete": "false"},
		{"cutoverComplete": "false", "cutoverStartedAt": "2031-03-04T05:00:00Z", "step.ownership-pivot.result": "success"},
	} {
		cm, _ := b.cluster.CoreV1().ConfigMaps(cutoverTestNS).Get(context.Background(), cutoverStatusConfigMapName(), metav1.GetOptions{})
		cm.Data = data
		if _, err := b.cluster.CoreV1().ConfigMaps(cutoverTestNS).Update(context.Background(), cm, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		releasehold.Pass(context.Background(), cutoverOps(b.h), b.h.log)
		waitCutoverIdle(t, b.h)
		if b.steps() != "" {
			t.Fatalf("steps %q ran on %v", b.steps(), data)
		}
	}
}

// A setting nobody can read must not end the parent's access.
func TestReleaseHold_UnreadableHoursFailTheStep(t *testing.T) {
	b := newHoldBench(t, "soon")
	b.start(http.StatusOK)
	s := b.status()
	if b.steps() != "ownership-pivot" || s["failedStep"] != cutoverreconcile.ReleaseStep || !strings.Contains(s["lastError"], "not a whole number") {
		t.Fatalf("steps %q, status %v", b.steps(), s)
	}
}

func TestReleaseHold_StatusRouteAndOperationState(t *testing.T) {
	b := newHoldBench(t, "6")
	b.start(http.StatusOK)
	rec := httptest.NewRecorder()
	b.h.HandleCutoverStatus(rec, httptest.NewRequest(http.MethodGet, "/api/v1/sovereign/cutover/status", nil))
	var got struct {
		ReleaseHold *releasehold.View `json:"releaseHold"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	s := b.status()
	want := &releasehold.View{StartedAt: s[cutoverreconcile.HoldStartedKey], Until: s[cutoverreconcile.HoldUntilKey], RequestedHours: 6}
	if !reflect.DeepEqual(got.ReleaseHold, want) || want.Until == "" {
		t.Errorf("releaseHold = %+v, want %+v", got.ReleaseHold, want)
	}

	h, st := newOpStateHandler(t)
	h.SetCutoverDepsFactory(func() (*cutoverDeps, error) { return &cutoverDeps{core: b.cluster, ns: cutoverTestNS}, nil })
	const id = "dep-hold"
	group := jobs.JobID(id, jobs.GroupCutover)
	for name, status := range map[string]string{"cutover-step-04-ownership-pivot": jobs.StatusSucceeded, "cutover-step-05-parent-release": jobs.StatusPending} {
		if err := st.UpsertJob(jobs.Job{DeploymentID: id, JobName: name, Type: jobs.JobTypeInstall, Kind: jobs.KindStep, ParentID: group, Status: status}); err != nil {
			t.Fatal(err)
		}
	}
	if h.operationInProgress(id) {
		t.Error("an operation is reported in progress during the hold")
	}
	b.setNow(b.now.Add(7 * time.Hour))
	if !h.operationInProgress(id) {
		t.Error("after the hold's end the open chain is an operation in progress")
	}
}

// The two doors beside the start route refuse on their own, before a run: a run
// that Before stops would already have recorded an attempt.
func TestReleaseHold_StepRetryAndTheEngineDoorRefuse(t *testing.T) {
	b := newHoldBench(t, "6")
	b.start(http.StatusOK)
	held := b.status()
	unchanged := func(door string) {
		t.Helper()
		waitCutoverIdle(t, b.h)
		if b.steps() != "ownership-pivot" || !reflect.DeepEqual(b.status(), held) {
			t.Fatalf("%s: steps %q, status %v, want unchanged %v", door, b.steps(), b.status(), held)
		}
	}

	for _, slug := range []string{cutoverreconcile.PivotStep, cutoverreconcile.ReleaseStep} {
		_, err := b.h.retryCutoverStep(context.Background(), slug)
		unchanged("a re-run of " + slug)
		if !errors.Is(err, errNotDirectlyRetryable) || !strings.Contains(err.Error(), held[cutoverreconcile.HoldUntilKey]) {
			t.Errorf("a re-run of %s: %v, want a refusal that names the end", slug, err)
		}
	}
	deps, err := b.h.cutoverDepsFor()
	if err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{"operator", "handover", "reconcile"} {
		res, err := b.h.spawnCutoverEngine(context.Background(), deps, source)
		unchanged("the engine, asked by " + source)
		if err != nil || res.outcome != cutoverSpawnReleaseHold {
			t.Errorf("the engine, asked by %s: outcome %v, %v; want the hold", source, res.outcome, err)
		}
	}
}

// The status is emptied during the hold: the reconciler goes on by itself, also
// where it is dormant, and the hold keeps the end it had. The facts that the
// pivot's Job had written are gone with the status, so the pivot runs once more,
// and the release finds them.
func TestReleaseHold_AnEmptiedStatusIsRecordedAnewAndNeverEndsEarlier(t *testing.T) {
	for name, pass := range map[string]func(*holdBench){
		"reconciler": func(b *holdBench) { b.h.runCutoverReconcilePass(context.Background()) },
		"dormant":    func(b *holdBench) { releasehold.Pass(context.Background(), cutoverOps(b.h), b.h.log) },
	} {
		t.Run(name, func(t *testing.T) {
			b := newHoldBench(t, "6")
			b.start(http.StatusOK)
			until, err := time.Parse(time.RFC3339, b.status()[cutoverreconcile.HoldUntilKey])
			if err != nil {
				t.Fatal(err)
			}
			b.empty()
			b.restart()
			step := func(now time.Time) map[string]string {
				b.setNow(now)
				pass(b)
				waitCutoverIdle(t, b.h)
				return b.status()
			}

			s := step(until.Add(-5 * time.Hour))
			again, err := time.Parse(time.RFC3339, s[cutoverreconcile.HoldUntilKey])
			if err != nil || again.Before(until) || s["phase"] != "HandedOver" || s["failedStep"] != "" {
				t.Fatalf("the status after the pass is %v (%v), want a hold that ends at %s or later", s, err, until)
			}
			for _, now := range []time.Time{until.Add(-4 * time.Hour), until.Add(-time.Second)} {
				if s = step(now); b.steps() != "ownership-pivot ownership-pivot" || s["pivot.plan-gate"] != "done" || s["pivotOwed"] != "" || s[cutoverreconcile.HoldUntilKey] != again.Format(time.RFC3339) {
					t.Fatalf("at %s: steps %q, status %v; want the pivot once more, its facts and the same end %s", now, b.steps(), s, again)
				}
			}
			if s = step(again); b.steps() != "ownership-pivot "+allSteps || s["cutoverComplete"] != "true" {
				t.Fatalf("after the end: steps %q, status %v", b.steps(), s)
			}
			if b.found != "done" {
				t.Fatalf("the release began without the facts of the pivot")
			}
		})
	}
}

// The status is emptied after the parent let go: neither the pivot nor the
// release runs again, and the Sovereign's own custody stands in the status before
// the last step, which asks for it.
func TestReleaseHold_AStatusEmptiedAfterTheReleaseNamesTheCustodyAgain(t *testing.T) {
	b := newHoldBench(t, "6")
	b.start(http.StatusOK)
	until, err := time.Parse(time.RFC3339, b.status()[cutoverreconcile.HoldUntilKey])
	if err != nil {
		t.Fatal(err)
	}
	b.setNow(until)
	holder, first := "", true
	b.cluster.PrependReactor("create", "jobs", func(a clienttesting.Action) (bool, k8sruntime.Object, error) {
		if a.(clienttesting.CreateAction).GetObject().(*batchv1.Job).Labels[cutoverStepLabelKey] != "egress-block-test" {
			return false, nil, nil
		}
		if first { // the last step cannot start; the status is emptied before it is repeated
			first = false
			return true, nil, errors.New("the API server is away")
		}
		b.edit(func(s map[string]string) { holder = s["custodyHolder"] })
		return false, nil, nil
	})
	b.fire()
	if b.steps() != "ownership-pivot parent-release" || b.status()["failedStep"] != "egress-block-test" {
		t.Fatalf("before the loss: steps %q, status %v", b.steps(), b.status())
	}
	b.empty()
	b.setNow(until.Add(time.Minute)) // the end recorded anew may be a moment later
	b.restart()
	b.h.runCutoverReconcilePass(context.Background())
	waitCutoverIdle(t, b.h)
	if s := b.status(); b.steps() != allSteps || holder != "self" || s["custodyHolder"] != "self" || s["pivotOwed"] != "" || s["cutoverComplete"] != "true" {
		t.Fatalf("steps %q, custody at the last step %q, status %v", b.steps(), holder, s)
	}
}

// The status was emptied while the release ran, and the row of the release does
// not say yet how its Job stands. The owed pivot runs again only where that Job
// failed: never beside a release that runs, never after one that ended well.
func TestReleaseHold_AnOwedPivotNeverRunsBesideOrAfterTheRelease(t *testing.T) {
	for name, c := range map[string]struct {
		cond batchv1.JobConditionType // of the release's Job; "" = it runs
		want string
	}{
		"running":  {"", "ownership-pivot egress-block-test"},
		"complete": {batchv1.JobComplete, "ownership-pivot egress-block-test"},
		"failed":   {batchv1.JobFailed, "ownership-pivot " + allSteps},
	} {
		t.Run(name, func(t *testing.T) {
			b := newHoldBench(t, "6")
			b.start(http.StatusOK)
			until, err := time.Parse(time.RFC3339, b.status()[cutoverreconcile.HoldUntilKey])
			if err != nil {
				t.Fatal(err)
			}
			b.edit(func(s map[string]string) { s["pivotOwed"] = "true" })
			release := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "cutover-parent-release-earlier", Namespace: cutoverTestNS,
				Labels: map[string]string{cutoverStepLabelKey: cutoverreconcile.ReleaseStep}}}
			end := func(cond batchv1.JobConditionType) {
				release.Status.Conditions = []batchv1.JobCondition{{Type: cond, Status: corev1.ConditionTrue, Reason: "Test"}}
			}
			if c.cond != "" {
				end(c.cond)
			}
			if err := b.cluster.Tracker().Add(release); err != nil {
				t.Fatal(err)
			}
			waited := make(chan bool, 1)
			if c.cond == "" { // it ends well once the engine waits for it
				end(batchv1.JobComplete)
				go func() {
					seen, done := false, false
					for deadline := time.Now().Add(10 * time.Second); !done && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
						cm, err := b.cluster.CoreV1().ConfigMaps(cutoverTestNS).Get(context.Background(), cutoverStatusConfigMapName(), metav1.GetOptions{})
						if err != nil || cm.Data["step.parent-release.jobName"] != release.Name {
							continue
						}
						seen, done = true, cm.Data["step.parent-release.result"] == "success"
						_, _ = b.cluster.BatchV1().Jobs(cutoverTestNS).UpdateStatus(context.Background(), release, metav1.UpdateOptions{})
					}
					waited <- seen && done
				}()
			} else {
				waited <- true
			}
			b.setNow(until.Add(time.Minute))
			b.restart()
			b.fire()
			if !<-waited {
				t.Error("the engine did not wait for the Job of the release that ran")
			}
			if s := b.status(); b.steps() != c.want || s["cutoverComplete"] != "true" {
				t.Fatalf("steps %q, want %q; status %v", b.steps(), c.want, s)
			}
		})
	}
}

// A run whose prior status cannot be read starts nothing: unread, a recorded
// hold would look like none.
func TestReleaseHold_AnUnreadableStatusStartsNoRun(t *testing.T) {
	b := newHoldBench(t, "0")
	deps, err := b.h.cutoverDepsFor()
	if err != nil {
		t.Fatal(err)
	}
	steps, err := listCutoverSteps(context.Background(), deps)
	if err != nil {
		t.Fatal(err)
	}
	b.cluster.PrependReactor("get", "configmaps", func(a clienttesting.Action) (bool, k8sruntime.Object, error) {
		if a.(clienttesting.GetAction).GetName() != cutoverStatusConfigMapName() {
			return false, nil, nil
		}
		return true, nil, errors.New("the API server is away")
	})
	if !b.h.cutoverBusFor().tryStartRun() {
		t.Fatal("a run is in flight")
	}
	b.h.runCutover(context.Background(), deps, steps, false)
	if b.steps() != "" {
		t.Fatalf("steps %q ran", b.steps())
	}
}
