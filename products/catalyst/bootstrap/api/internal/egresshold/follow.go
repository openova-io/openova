package egresshold

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
)

// WatchJob waits for the end of the step's Job.
type WatchJob func(ctx context.Context) (batchv1.JobConditionType, error)

// Follow is watch with an earlier end. A Pod of the step that was killed leaves
// the regions closed, and the Job counts as running until its next Pod has
// opened them. When no next Pod starts within Times.Next, the Job is removed
// first, so that no late Pod closes a region again, and the step ends with the
// next Pod's own words; StepEnded then opens the regions. remove takes away the
// Jobs of the step.
//
// The Pods are watched, not polled. Pods that cannot be read are not judged: the
// step then ends as it did before, with its Job.
func (k *Keeper) Follow(core kubernetes.Interface, ns, job string, remove func(ctx context.Context) error, watch WatchJob) WatchJob {
	return func(ctx context.Context) (batchv1.JobConditionType, error) {
		t := k.Times.withDefaults()
		fctx, stop := context.WithCancelCause(ctx)
		defer stop(nil)
		f := &follower{core: core, ns: ns, job: job, times: t, stop: stop}
		go f.run(fctx)

		cond, err := watch(fctx)
		var stuck *stuckError
		if err == nil || !errors.As(context.Cause(fctx), &stuck) {
			return cond, err
		}
		if err := bounded(ctx, t.Call, remove); err != nil {
			return "", fmt.Errorf("%w; the regions are opened, but the Job %s could not be removed, so a late Pod of it may close them again: %w", stuck, job, err)
		}
		return "", fmt.Errorf("%w; the Job %s was removed and the regions are opened", stuck, job)
	}
}

// stuckError says that a Pod of the step was ended and why no other one starts.
type stuckError struct {
	after time.Duration
	why   string
}

func (e *stuckError) Error() string {
	return fmt.Sprintf("a Pod of the independence proof was ended and no other one has started for %s: %s", e.after, e.why)
}

// follower judges the Pods of one Job at each of their changes.
type follower struct {
	core  kubernetes.Interface
	ns    string
	job   string
	times Times
	stop  context.CancelCauseFunc
	pods  listers.PodLister

	mu    sync.Mutex
	ended bool        // a Pod of the Job was ended, perhaps before this engine began
	timer *time.Timer // runs while a Pod was ended and none works
}

func (f *follower) run(ctx context.Context) {
	if job, err := f.readJob(ctx); err == nil && job.Status.Failed > 0 {
		f.ended = true // its Pod may be gone with its node
	}
	factory := informers.NewSharedInformerFactoryWithOptions(f.core, 0, informers.WithNamespace(f.ns),
		informers.WithTweakListOptions(func(o *metav1.ListOptions) { o.LabelSelector = "job-name=" + f.job }))
	pods := factory.Core().V1().Pods()
	f.pods = pods.Lister()
	informer := pods.Informer()
	if _, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(any) { f.judge(ctx, false) },
		UpdateFunc: func(any, any) { f.judge(ctx, false) },
		DeleteFunc: func(any) { f.judge(ctx, true) },
	}); err != nil {
		return
	}
	factory.Start(ctx.Done())
	if cache.WaitForCacheSync(ctx.Done(), informer.HasSynced) {
		f.judge(ctx, false) // a Job without any Pod sends no event
	}
}

func (f *follower) readJob(ctx context.Context) (job *batchv1.Job, err error) {
	err = bounded(ctx, f.times.Call, func(cctx context.Context) error {
		job, err = f.core.BatchV1().Jobs(f.ns).Get(cctx, f.job, metav1.GetOptions{})
		return err
	})
	return job, err
}

// judge starts the clock when a Pod was ended and none works, and stops it when
// one does.
func (f *follower) judge(ctx context.Context, removed bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ended = f.ended || removed
	works := false
	for _, p := range f.list() {
		over, running := stateOf(p)
		f.ended = f.ended || over
		works = works || running
	}
	switch {
	case ctx.Err() != nil || works || !f.ended:
		if f.timer != nil {
			f.timer.Stop()
			f.timer = nil
		}
	case f.timer == nil:
		f.timer = time.AfterFunc(f.times.Next, func() { f.late(ctx) })
	}
}

// late ends the wait, unless the Job is over or cannot be read, or a Pod
// started in the last moment.
func (f *follower) late(ctx context.Context) {
	job, err := f.readJob(ctx)
	f.mu.Lock()
	f.timer = nil
	pods := f.list()
	f.mu.Unlock()
	works := slices.ContainsFunc(pods, func(p *corev1.Pod) bool { _, running := stateOf(p); return running })
	switch {
	case ctx.Err() != nil || works || err == nil && over(job):
	case err != nil && !apierrors.IsNotFound(err):
		f.judge(ctx, false) // not measured: the clock runs once more
	default:
		f.stop(&stuckError{after: f.times.Next, why: whyNone(pods)})
	}
}

func (f *follower) list() []*corev1.Pod {
	pods, _ := f.pods.List(labels.Everything()) // from memory, it cannot fail
	return pods
}

// stateOf: a Pod that is over cannot open a region any more, one that works can.
func stateOf(p *corev1.Pod) (over, works bool) {
	switch {
	case p.Status.Phase == corev1.PodSucceeded:
		return false, true // the Job's own end follows
	case p.Status.Phase == corev1.PodFailed || p.DeletionTimestamp != nil:
		return true, false
	}
	return false, p.Status.Phase == corev1.PodRunning
}

func over(job *batchv1.Job) bool {
	return slices.ContainsFunc(job.Status.Conditions, func(c batchv1.JobCondition) bool {
		return c.Status == corev1.ConditionTrue && (c.Type == batchv1.JobComplete || c.Type == batchv1.JobFailed || c.Type == batchv1.JobSuccessCriteriaMet)
	})
}

// whyNone gives the words of the Pod that should have started.
func whyNone(pods []*corev1.Pod) string {
	var next *corev1.Pod
	for _, p := range pods {
		if gone, _ := stateOf(p); !gone && (next == nil || next.CreationTimestamp.Before(&p.CreationTimestamp)) {
			next = p
		}
	}
	if next == nil {
		return "its Job has no other Pod (the events of the Job say why)"
	}
	for _, c := range next.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse {
			return short(fmt.Errorf("its Pod %s is on no node: %s: %s", next.Name, c.Reason, c.Message))
		}
	}
	for _, c := range slices.Concat(next.Status.InitContainerStatuses, next.Status.ContainerStatuses) {
		if w := c.State.Waiting; w != nil {
			return short(fmt.Errorf("its Pod %s on node %s cannot start its container %s: %s: %s", next.Name, next.Spec.NodeName, c.Name, w.Reason, w.Message))
		}
	}
	return fmt.Sprintf("its Pod %s on node %q is %s", next.Name, next.Spec.NodeName, next.Status.Phase)
}
