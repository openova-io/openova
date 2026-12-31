package wayback

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cutoverreconcile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/registrypivot"
)

const ns = "cutover"

var at = time.Date(2026, 12, 28, 6, 0, 0, 0, time.UTC)

// flipped is the status of a pair whose fourth step has just ended.
func flipped() map[string]string {
	return map[string]string{
		"cutoverComplete": "false", "cutoverStartedAt": "2026-12-28T05:00:00Z", "currentStep": "ownership-pivot",
		"currentStepIndex": "4", "progressPercent": "66", "registriesYamlActive": "v2",
		"step.harbor-prewarm.result": "success", "step.upstream-flip.result": "success", RequestKey: requested,
	}
}

func TestRefusal(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  map[string]string
		want string
	}{
		{"complete", map[string]string{"cutoverComplete": "true"}, "The cutover is complete"},
		{"the release has started", map[string]string{"step.parent-release.startedAt": "2026-12-28T05:30:00Z"}, "The release from the parent has started"},
		{"the release has a record", map[string]string{"release.nonce": "n"}, "The release from the parent has started"},
		{"taken back already", map[string]string{RequestKey: done}, "taken back already"},
		{"never started", map[string]string{RequestKey: "", "cutoverStartedAt": ""}, "has not started"},
		{"asked for", nil, ""},
		{"flipped", map[string]string{RequestKey: ""}, ""},
		{"an empty release key", map[string]string{"step.parent-release.startedAt": ""}, ""},
	} {
		status := flipped()
		maps.Copy(status, tc.set)
		got := Refusal(status)
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: refusal %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestForwardLiftsOnlyAFinishedWayBack(t *testing.T) {
	if got := Forward(map[string]string{RequestKey: done}, map[string]string{"a": "b"}); got["a"] != "b" || !cleared(got, RequestKey) || !cleared(got, AtKey) {
		t.Errorf("a finished way back: patch %v does not lift the hold", got)
	}
	if got := Forward(map[string]string{RequestKey: requested}, map[string]string{}); len(got) != 0 {
		t.Errorf("a request not served yet must stay, patch %v", got)
	}
}

func cleared(m map[string]string, key string) bool {
	v, ok := m[key]
	return ok && v == ""
}

func TestPodSpecAsksTheFlipForTheOtherDirection(t *testing.T) {
	flip := &corev1.PodSpec{Containers: []corev1.Container{{Name: "upstream-flip", Args: []string{"upstream-flip", "--region=a"}}}}
	got, err := PodSpec(flip)
	if err != nil || !slices.Equal(got.Containers[0].Args, []string{"upstream-flip", "--region=a", "--back"}) {
		t.Fatalf("got %v, %v", got, err)
	}
	if len(flip.Containers[0].Args) != 2 {
		t.Error("the step of the way forward was changed")
	}
	for _, bad := range []*corev1.PodSpec{nil, {Containers: []corev1.Container{{Name: "other"}}}} {
		if _, err := PodSpec(bad); err == nil {
			t.Errorf("%v: want an error", bad)
		}
	}
}

// region is one region with two nodes on the local registry.
func region(name string) (registrypivot.Region, *fake.Clientset) {
	c := fake.NewSimpleClientset(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "st", Namespace: ns}, Data: map[string]string{
			"registriesYamlActive": "v2", "node.n1.registriesYaml": "local-only", "node.n2.registriesYaml": "local-only"}},
		&appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Name: "ds", Namespace: ns}, Status: appsv1.DaemonSetStatus{DesiredNumberScheduled: 2}},
	)
	return registrypivot.Region{Name: name, Client: c, NS: ns, DS: "ds", Status: "st"}, c
}

type stand struct {
	run     Run
	status  map[string]string
	order   []string
	dropped []string
	said    []string
	a, b    *fake.Clientset
}

// newStand is a pair whose nodes confirm at the second look, unless stuck names their region.
func newStand(t *testing.T, stuck string) *stand {
	t.Helper()
	s := &stand{status: flipped()}
	ra, ca := region("primary")
	rb, cb := region("region-b")
	s.a, s.b = ca, cb
	now, sleeps := at, 0
	savedNow, savedSleep := registrypivot.Now, registrypivot.Sleep
	t.Cleanup(func() { registrypivot.Now, registrypivot.Sleep = savedNow, savedSleep })
	registrypivot.Now = func() time.Time { return now }
	registrypivot.Sleep = func(ctx context.Context, d time.Duration) error {
		now = now.Add(d)
		sleeps++
		for name, c := range map[string]*fake.Clientset{"primary": ca, "region-b": cb} {
			cm := s.registry(t, c)
			if name == stuck || cm.Data["registriesYamlActive"] != "v1" {
				continue
			}
			cm.Data["node.n1.registriesYaml"], cm.Data["node.n2.registriesYaml"] = "v1", "v1"
			if _, err := c.CoreV1().ConfigMaps(ns).Update(context.Background(), cm, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
		}
		return ctx.Err()
	}
	s.run = Run{
		Status: func(context.Context) (map[string]string, error) { return maps.Clone(s.status), nil },
		Record: func(_ context.Context, p map[string]string) error {
			s.order = append(s.order, "record")
			maps.Copy(s.status, p)
			return nil
		},
		Regions: func(context.Context) ([]registrypivot.Region, []string) { return []registrypivot.Region{ra, rb}, nil },
		Timeout: time.Minute,
		Git: func(context.Context) error {
			s.order = append(s.order, "git:"+s.registry(t, ca).Data["registriesYamlActive"])
			return nil
		},
		Clear: func(context.Context) error {
			s.order = append(s.order, "clear:"+s.registry(t, ca).Data["node.n1.registriesYaml"]+":"+s.registry(t, cb).Data["node.n2.registriesYaml"])
			return nil
		},
		Settle: func(context.Context) (bool, error) { return false, nil },
		Drop:   func(_ context.Context, step string) error { s.dropped = append(s.dropped, step); return nil },
		Say:    func(_, m string) { s.said = append(s.said, m) },
		Now:    func() time.Time { return at },
	}
	return s
}

func (s *stand) registry(t *testing.T, c *fake.Clientset) *corev1.ConfigMap {
	t.Helper()
	cm, err := c.CoreV1().ConfigMaps(ns).Get(context.Background(), "st", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return cm
}

// Git comes first, then the result of the prewarm, the nodes of both regions, then the Jobs, then the record.
func TestDoTakesBothRegionsBack(t *testing.T) {
	s := newStand(t, "")
	maps.Copy(s.status, map[string]string{ // the cutover rests before the parent lets go (ADR-0061)
		cutoverreconcile.HoldStartedKey: "2026-12-28T05:50:00Z", cutoverreconcile.HoldUntilKey: "2026-12-28T11:50:00Z", cutoverreconcile.HoldHoursKey: "6"})
	if !s.run.Do(context.Background()) {
		t.Fatal("the run of the engine must end after a way back")
	}
	if want := []string{"record", "git:v2", "record", "clear:v1:v1", "record"}; !slices.Equal(s.order, want) {
		t.Fatalf("order %v, want %v", s.order, want)
	}
	if !Held(s.status) || s.status[AtKey] != "2026-12-28T06:00:00Z" {
		t.Errorf("not held after the way back: %v", s.status)
	}
	for _, k := range []string{"cutoverStartedAt", "currentStep", "failedStep", "lastError", "step.harbor-prewarm.result", "step.upstream-flip.result",
		cutoverreconcile.HoldStartedKey, cutoverreconcile.HoldUntilKey, cutoverreconcile.HoldHoursKey} {
		if !cleared(s.status, k) {
			t.Errorf("%s = %q, want it emptied so that a second cutover runs every step", k, s.status[k])
		}
	}
	if s.status["cutoverComplete"] != "false" || s.status["progressPercent"] != "0" {
		t.Errorf("status %v", s.status)
	}
	if s.run.Do(context.Background()) {
		t.Error("a finished way back runs again")
	}
}

// Each failure is recorded with its reason, keeps the request and touches nothing further.
func TestDoFailureKeepsTheRequest(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stuck string
		harm  func(*stand)
		want  string
		order []string
	}{
		{"a region out of reach", "", func(s *stand) {
			s.b.PrependReactor("get", "namespaces", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, errors.New("no route")
			})
		}, "region region-b: cannot be read: no route", []string{"record"}},
		{"Git", "", func(s *stand) {
			s.run.Git = func(context.Context) error { return errors.New("no record of the values before") }
		}, "take the flip back in Git: no record of the values before", []string{"record", "record"}},
		{"nodes that do not confirm", "region-b", func(*stand) {}, "region region-b: 0 of 2 nodes confirmed", []string{"record", "git:v2", "record", "record"}},
		{"Jobs", "", func(s *stand) {
			s.run.Clear = func(context.Context) error { return errors.New("denied") }
		}, "remove the Jobs of the chain: denied", []string{"record", "git:v2", "record", "record"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStand(t, tc.stuck)
			tc.harm(s)
			if !s.run.Do(context.Background()) {
				t.Fatal("a failed way back must not let the chain go on")
			}
			if !Pending(s.status) || s.status["failedStep"] != Step || !strings.Contains(s.status["lastError"], tc.want) {
				t.Errorf("request %q, failedStep %q, lastError %q, want %q", s.status[RequestKey], s.status["failedStep"], s.status["lastError"], tc.want)
			}
			if !slices.Equal(s.order, tc.order) {
				t.Errorf("order %v, want %v", s.order, tc.order)
			}
		})
	}
}

// A region the registry pivot never reached has nothing to give back.
func TestDoBeforeTheRegistryPivot(t *testing.T) {
	s := newStand(t, "")
	if err := s.b.CoreV1().ConfigMaps(ns).Delete(context.Background(), "st", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	s.run.Clear = func(context.Context) error { return nil }
	registrypivot.Sleep = func(ctx context.Context, _ time.Duration) error {
		cm := s.registry(t, s.a)
		cm.Data["node.n1.registriesYaml"], cm.Data["node.n2.registriesYaml"] = "v1", "v1"
		_, err := s.a.CoreV1().ConfigMaps(ns).Update(ctx, cm, metav1.UpdateOptions{})
		return err
	}
	if !s.run.Do(context.Background()) || !Held(s.status) {
		t.Errorf("status %v, said %v", s.status, s.said)
	}
}

func TestDoWithoutOrPastTheRequest(t *testing.T) {
	s := newStand(t, "")
	s.status[RequestKey] = ""
	if s.run.Do(context.Background()) || len(s.order) != 0 {
		t.Errorf("no request: order %v", s.order)
	}
	// The release began between the request and this look: the chain goes on.
	s.status[RequestKey], s.status["step.parent-release.startedAt"] = requested, "now"
	if s.run.Do(context.Background()) {
		t.Error("the chain must go on to finish the release")
	}
	if Pending(s.status) || !slices.Equal(s.order, []string{"record"}) {
		t.Errorf("the request must be withdrawn and nothing touched: %v %v", s.status, s.order)
	}
}

// An engine that has to stop leaves the request to the next one, unrecorded.
func TestDoYieldsWhenTheEngineStops(t *testing.T) {
	s := newStand(t, "")
	ctx, stop := context.WithCancel(context.Background())
	s.run.Git = func(ctx context.Context) error { stop(); return ctx.Err() }
	if !s.run.Do(ctx) || !Pending(s.status) || s.status["failedStep"] != "" {
		t.Errorf("status %v, order %v", s.status, s.order)
	}
}

// A way back that failed does not keep the cutover from its end: the owner's
// start withdraws it, and every step it took back runs again.
func TestForwardAfterAFailedWayBack(t *testing.T) {
	s := newStand(t, "")
	s.run.Git = func(context.Context) error { return errors.New("the flip left no record") }
	if !s.run.Do(context.Background()) || !Failed(s.status) {
		t.Fatalf("status %v", s.status)
	}
	if want := []string{"registry-pivot", "upstream-flip", "ownership-pivot", GitStep}; !slices.Equal(s.dropped, want) {
		t.Errorf("Jobs removed: %v, want %v", s.dropped, want)
	}
	if s.status["step.upstream-flip.result"] != "" || !FlipBegan(s.status) || s.status["step.harbor-prewarm.result"] != "success" {
		t.Errorf("status %v: want the flip to run again, known as begun, and the prewarm kept", s.status)
	}
	patch := Forward(s.status, map[string]string{})
	if !cleared(patch, RequestKey) || !cleared(patch, AtKey) {
		t.Errorf("patch %v: want the request withdrawn", patch)
	}
	maps.Copy(s.status, patch)
	if s.run.Do(context.Background()) {
		t.Error("the way back runs again after the owner went forward")
	}
}

// The Job of the failed attempt may still run and commit: while it cannot be
// removed the owner's start serves the way back again instead of the chain.
func TestNoWayForwardWhileTheJobOfTheWayBackMayRun(t *testing.T) {
	s := newStand(t, "")
	s.run.Git = func(context.Context) error { return errors.New("the watch was lost") }
	s.run.Drop = func(_ context.Context, step string) error {
		if step == GitStep {
			return errors.New("denied")
		}
		return nil
	}
	if !s.run.Do(context.Background()) || Failed(s.status) || !Pending(s.status) || !strings.Contains(s.status["lastError"], "the watch was lost") {
		t.Fatalf("status %v", s.status)
	}
	if patch := Forward(s.status, map[string]string{}); cleared(patch, RequestKey) {
		t.Errorf("patch %v withdraws the request", patch)
	}
}

// Nothing is touched while a step runs, and nothing at all once the release has begun.
func TestDoLooksAtTheJobsFirst(t *testing.T) {
	s := newStand(t, "")
	s.run.Settle = func(context.Context) (bool, error) { return false, errors.New("step upstream-flip still runs") }
	if !s.run.Do(context.Background()) || !Failed(s.status) || !slices.Equal(s.order, []string{"record"}) || !slices.Equal(s.dropped, []string{GitStep}) {
		t.Errorf("a running step: status %v, order %v, dropped %v", s.status, s.order, s.dropped)
	}
	s = newStand(t, "")
	s.run.Settle = func(context.Context) (bool, error) { return true, nil }
	if s.run.Do(context.Background()) || Pending(s.status) || !slices.Equal(s.order, []string{"record"}) {
		t.Errorf("a release under way: status %v, order %v", s.status, s.order)
	}
}

func TestJobsSettle(t *testing.T) {
	saved := settlePoll
	t.Cleanup(func() { settlePoll = saved })
	settlePoll = time.Millisecond
	job := func(step string, over batchv1.JobConditionType) *batchv1.Job {
		j := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "cutover-" + step, Namespace: ns, Labels: map[string]string{StepLabel: step}}}
		if over != "" {
			j.Status.Conditions = []batchv1.JobCondition{{Type: over, Status: corev1.ConditionTrue}}
		}
		return j
	}
	for _, tc := range []struct {
		name     string
		jobs     []runtime.Object
		released bool
		want     string
	}{
		{name: "nothing runs", jobs: []runtime.Object{job("harbor-prewarm", batchv1.JobComplete), job(flipStep, batchv1.JobFailed)}},
		{name: "the way back's own Job", jobs: []runtime.Object{job(GitStep, "")}},
		{name: "the flip runs", jobs: []runtime.Object{job(flipStep, "")}, want: "step upstream-flip still runs"},
		{name: "the release runs", jobs: []runtime.Object{job(releaseStep, "")}, released: true},
		{name: "the release failed", jobs: []runtime.Object{job(releaseStep, batchv1.JobFailed)}, released: true},
	} {
		j := Jobs{Core: fake.NewSimpleClientset(tc.jobs...), NS: ns, Bound: 20 * time.Millisecond}
		released, err := j.Settle(context.Background())
		if released != tc.released || (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, %v", tc.name, released, err)
		}
	}
	// The running step ends while the way back waits.
	c := fake.NewSimpleClientset(job(flipStep, ""))
	looks := 0
	c.PrependReactor("list", "jobs", func(k8stesting.Action) (bool, runtime.Object, error) {
		looks++
		if looks < 3 {
			return false, nil, nil
		}
		return true, &batchv1.JobList{Items: []batchv1.Job{*job(flipStep, batchv1.JobComplete)}}, nil
	})
	if released, err := (Jobs{Core: c, NS: ns, Bound: time.Minute}).Settle(context.Background()); released || err != nil || looks != 3 {
		t.Errorf("%v, %v after %d looks", released, err, looks)
	}
	// Jobs that cannot be read are no proof that none runs.
	c = fake.NewSimpleClientset()
	c.PrependReactor("list", "jobs", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("denied") })
	if _, err := (Jobs{Core: c, NS: ns}).Settle(context.Background()); err == nil {
		t.Error("want an error when the Jobs cannot be read")
	}
}

func TestBeganMarksTheTwoStepsThatCannotBeUnseen(t *testing.T) {
	for step, want := range map[string]bool{flipStep: true, releaseStep: true, "ownership-pivot": false} {
		if got := Began(step, at, map[string]string{})["step."+step+".beganAt"]; (got != "") != want {
			t.Errorf("%s: mark %q", step, got)
		}
	}
	if FlipBegan(map[string]string{"step.registry-pivot.result": "success"}) {
		t.Error("a flip never started counts as begun")
	}
	// A restart of the engine empties the row, not the mark.
	if Refusal(map[string]string{"cutoverStartedAt": "x", "step.parent-release.beganAt": "x"}) == "" {
		t.Error("a begun release does not refuse the way back")
	}
}

// Once a node was asked for its own registry files, only the prewarm can ask the
// nodes of every region for the local ones and prove it: it is no longer done,
// and going forward claims nothing in its place.
func TestLateFailureOpensThePrewarm(t *testing.T) {
	all := []string{"registry-pivot", "upstream-flip", "ownership-pivot", "harbor-prewarm", GitStep}
	for _, tc := range []struct {
		name  string
		stuck string
		harm  func(*stand)
		done  bool
		asked string
	}{
		{"nodes that do not confirm", "region-b", func(*stand) {}, false, "v1"},
		{"Jobs", "", func(s *stand) {
			s.run.Clear = func(context.Context) error { return errors.New("denied") }
		}, false, "v1"},
		{"the Job of the prewarm stays", "", func(s *stand) {
			drop := s.run.Drop
			s.run.Drop = func(ctx context.Context, step string) error {
				_ = drop(ctx, step)
				if step == "harbor-prewarm" {
					return errors.New("denied")
				}
				return nil
			}
		}, true, "v2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStand(t, tc.stuck)
			tc.harm(s)
			if !s.run.Do(context.Background()) || !Failed(s.status) {
				t.Fatalf("status %v", s.status)
			}
			if !slices.Equal(s.dropped, all) {
				t.Errorf("Jobs removed: %v, want %v", s.dropped, all)
			}
			if done := s.status["step.harbor-prewarm.result"] == "success"; done != tc.done {
				t.Errorf("prewarm done = %v, want %v", done, tc.done)
			}
			for name, c := range map[string]*fake.Clientset{"primary": s.a, "region-b": s.b} {
				if got := s.registry(t, c).Data[registriesKey]; got != tc.asked {
					t.Errorf("%s asks %q, want %q", name, got, tc.asked)
				}
			}
			if patch := Forward(s.status, map[string]string{}); patch[registriesKey] != "" {
				t.Errorf("going forward writes %q without a proof of the nodes", patch[registriesKey])
			}
		})
	}
}
