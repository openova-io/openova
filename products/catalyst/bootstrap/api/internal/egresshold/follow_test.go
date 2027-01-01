package egresshold

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

const (
	testNS  = "catalyst"
	testJob = "cutover-egress-block-test-1"
)

func pod(name string, phase corev1.PodPhase) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNS, Labels: map[string]string{"job-name": testJob}},
		Status:     corev1.PodStatus{Phase: phase},
	}
}

func jobWith(failed int32, conditions ...batchv1.JobCondition) *batchv1.Job {
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: testJob, Namespace: testNS},
		Status:     batchv1.JobStatus{Failed: failed, Conditions: conditions},
	}
}

// follow runs Follow over a watch that only ends with its context.
func follow(t *testing.T, core *fake.Clientset, limit time.Duration, during func()) error {
	t.Helper()
	k := &Keeper{Times: Times{Call: 200 * time.Millisecond, Next: 200 * time.Millisecond}}
	ctx, cancel := context.WithTimeout(t.Context(), limit)
	defer cancel()
	if during != nil {
		go during()
	}
	remove := func(ctx context.Context) error {
		return core.BatchV1().Jobs(testNS).Delete(ctx, testJob, metav1.DeleteOptions{})
	}
	_, err := k.Follow(core, testNS, testJob, remove, func(ctx context.Context) (batchv1.JobConditionType, error) {
		<-ctx.Done()
		return "", ctx.Err()
	})(ctx)
	return err
}

func gone(t *testing.T, core *fake.Clientset) bool {
	t.Helper()
	_, err := core.Tracker().Get(batchv1.SchemeGroupVersion.WithResource("jobs"), testNS, testJob)
	return apierrors.IsNotFound(err)
}

func TestFollow_EndsTheStepWithTheWordsOfThePodThatDoesNotStart(t *testing.T) {
	noImage := pod("next", corev1.PodPending)
	noImage.Spec.NodeName = "node-2"
	noImage.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "step", State: corev1.ContainerState{
		Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: "no such image"}}}}
	for name, tc := range map[string]struct {
		objects []runtime.Object
		want    string
	}{
		"the next Pod has no image":                {[]runtime.Object{jobWith(1), pod("old", corev1.PodFailed), noImage}, "ImagePullBackOff"},
		"no next Pod is made":                      {[]runtime.Object{jobWith(0), pod("old", corev1.PodFailed)}, "no other Pod"},
		"the ended Pod is gone, the Job counts it": {[]runtime.Object{jobWith(1)}, "no other Pod"},
	} {
		t.Run(name, func(t *testing.T) {
			core := fake.NewClientset(tc.objects...)
			err := follow(t, core, 5*time.Second, nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("the step says %v, want %q", err, tc.want)
			}
			if !gone(t, core) {
				t.Error("the Job is still there: a late Pod would close a region again")
			}
		})
	}
}

func TestFollow_LeavesAProofThatWorks(t *testing.T) {
	failed := batchv1.JobCondition{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}
	for name, objects := range map[string][]runtime.Object{
		"the next Pod runs":                  {jobWith(1), pod("old", corev1.PodFailed), pod("next", corev1.PodRunning)},
		"no Pod was ended yet":               {jobWith(0), pod("first", corev1.PodPending)},
		"the Job is over: its watch says so": {jobWith(1, failed), pod("old", corev1.PodFailed)},
	} {
		t.Run(name, func(t *testing.T) {
			core := fake.NewClientset(objects...)
			if err := follow(t, core, 700*time.Millisecond, nil); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("the step ended with %v", err)
			}
			if gone(t, core) {
				t.Error("the Job of a proof that works was removed")
			}
		})
	}
}

func TestFollow_APodThatStartsInTimeStopsTheClock(t *testing.T) {
	core := fake.NewClientset(jobWith(1), pod("old", corev1.PodFailed), pod("next", corev1.PodPending))
	err := follow(t, core, 900*time.Millisecond, func() {
		time.Sleep(80 * time.Millisecond)
		_, _ = core.CoreV1().Pods(testNS).UpdateStatus(context.Background(), pod("next", corev1.PodRunning), metav1.UpdateOptions{})
	})
	if !errors.Is(err, context.DeadlineExceeded) || gone(t, core) {
		t.Errorf("a Pod that started was not given its time: %v", err)
	}
}

func TestFollow_AJobThatCannotBeReadIsNotJudged(t *testing.T) {
	core := fake.NewClientset(jobWith(1), pod("old", corev1.PodFailed))
	core.PrependReactor("get", "jobs", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("no answer")
	})
	if err := follow(t, core, 900*time.Millisecond, nil); !errors.Is(err, context.DeadlineExceeded) || gone(t, core) {
		t.Errorf("a Job nobody could read was ended: %v", err)
	}
}

func TestFollow_AJobThatCannotBeRemovedIsNamed(t *testing.T) {
	core := fake.NewClientset(jobWith(1))
	core.PrependReactor("delete", "jobs", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("refused")
	})
	if err := follow(t, core, 5*time.Second, nil); err == nil || !strings.Contains(err.Error(), "could not be removed") {
		t.Errorf("the step says %v", err)
	}
}
