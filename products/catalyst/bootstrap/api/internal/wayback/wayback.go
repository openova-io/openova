// Package wayback takes a cutover back to the parent: the values the flip
// replaced return to Git in one commit for every region, the nodes of every
// region take their own registry files again, and the record of the chain is
// emptied, so that a later start runs the whole chain again.
//
// The way back is desired state in the cutover's status ConfigMap (RequestKey):
// the owner's route asks for it, and only the cutover engine, which holds the
// Lease of the chain, carries it out. Every part may run twice, so an engine
// that ends in the middle is followed by one that starts at the first part.
package wayback

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cutoverreconcile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/registrypivot"
)

const (
	// RequestKey holds "", requested or done; AtKey the time of the last change.
	RequestKey = "wayBack"
	AtKey      = "wayBackAt"
	// Step is the failedStep of a way back that did not succeed.
	Step = "way-back"

	requested = "requested"
	done      = "done"

	container = "upstream-flip"
	backFlag  = "--back"
	ackV1     = "v1"
)

// Pending tells whether a way back is asked for and not finished.
func Pending(status map[string]string) bool { return status[RequestKey] == requested }

// Held tells whether the Sovereign was taken back. It then stays with its
// parent until the owner starts the cutover again: nothing automatic does.
func Held(status map[string]string) bool { return status[RequestKey] == done }

// Refusal says why the cutover cannot be taken back, "" when it can.
func Refusal(status map[string]string) string {
	if status["cutoverComplete"] == "true" {
		return "The cutover is complete: the parent has released this Sovereign, so there is no way back."
	}
	for k, v := range status {
		if v != "" && (strings.HasPrefix(k, "step.parent-release.") || strings.HasPrefix(k, "release.")) {
			return "The release from the parent has started, so there is no way back. Finish the cutover."
		}
	}
	switch {
	case Pending(status):
		return "" // asked for already: the same request
	case Held(status):
		return "The cutover is taken back already."
	case status["cutoverStartedAt"] == "":
		return "The cutover has not started, so there is nothing to take back."
	}
	return ""
}

// Forward adds to the owner's start what lifts the hold of a finished way back.
// One that is only asked for stays: the start then serves it first.
func Forward(status, patch map[string]string) map[string]string {
	if Held(status) {
		patch[RequestKey] = ""
		patch[AtKey] = ""
	}
	return patch
}

// PodSpec is the pod of step upstream-flip, asked for the opposite direction.
func PodSpec(flip *corev1.PodSpec) (*corev1.PodSpec, error) {
	if flip == nil {
		return nil, errors.New("step upstream-flip has no pod to run")
	}
	spec := flip.DeepCopy()
	for i := range spec.Containers {
		if c := &spec.Containers[i]; c.Name == container {
			c.Args = append(slices.Clone(c.Args), backFlag)
			return spec, nil
		}
	}
	return nil, fmt.Errorf("step upstream-flip has no container %q", container)
}

// Run is one attempt of the engine to serve a request.
type Run struct {
	Status  func(context.Context) (map[string]string, error)
	Record  func(context.Context, map[string]string) error
	Regions registrypivot.RegionsFunc
	Timeout time.Duration
	Git     func(context.Context) error // runs PodSpec to its end
	Clear   func(context.Context) error // removes the Jobs of the chain
	Say     func(level, message string)
	Now     func() time.Time
}

// Do serves a pending request. It answers true when the engine's run ends here:
// the cutover is taken back, or the way back failed and is tried again.
func (r Run) Do(ctx context.Context) bool {
	status, err := r.Status(ctx)
	if err != nil || !Pending(status) {
		return false
	}
	if why := Refusal(status); why != "" {
		r.Say("warn", "the cutover is not taken back: "+why)
		r.record(ctx, map[string]string{RequestKey: "", AtKey: ""})
		return false
	}
	r.Say("info", "taking the cutover back: Git first, then the nodes of every region")
	if err := r.back(ctx); err != nil {
		if ctx.Err() == nil { // otherwise another engine goes on
			r.Say("error", "the cutover is not taken back yet: "+err.Error())
			r.record(ctx, map[string]string{"failedStep": Step, "lastError": err.Error()})
		}
		return true
	}
	r.Say("info", "the cutover is taken back: every region follows its parent again")
	return true
}

func (r Run) back(ctx context.Context) error {
	// A region out of reach would stay on the local registry unseen, so none is
	// touched until every one answers.
	if err := registrypivot.Await(ctx, r.Timeout, r.Regions, func(ctx context.Context, g registrypivot.Region) (string, error) {
		if _, err := g.Client.CoreV1().Namespaces().Get(ctx, g.NS, metav1.GetOptions{}); err != nil {
			return "cannot be read: " + err.Error(), nil
		}
		return "", nil
	}); err != nil {
		return err
	}
	if err := r.Git(ctx); err != nil {
		return fmt.Errorf("take the flip back in Git: %w", err)
	}
	if err := registrypivot.Await(ctx, r.Timeout, r.Regions, revert); err != nil {
		return fmt.Errorf("give the nodes their own registry files again: %w", err)
	}
	// The Jobs go before the record: a chain that starts again must run each
	// step, not read the result of the last time.
	if err := r.Clear(ctx); err != nil {
		return fmt.Errorf("remove the Jobs of the chain: %w", err)
	}
	status, err := r.Status(ctx)
	if err != nil {
		return err
	}
	return r.Record(ctx, emptied(status, r.Now()))
}

// revert asks a region's nodes for their own registry files and tells what is
// still missing. A region the registry pivot never reached has nothing to give back.
func revert(ctx context.Context, g registrypivot.Region) (string, error) {
	maps := g.Client.CoreV1().ConfigMaps(g.NS)
	cm, err := maps.Get(ctx, g.Status, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "its registry status cannot be read: " + err.Error(), nil
	}
	if cm.Data["registriesYamlActive"] != ackV1 {
		if _, err := maps.Patch(ctx, g.Status, types.MergePatchType, []byte(`{"data":{"registriesYamlActive":"v1"}}`), metav1.PatchOptions{}); err != nil {
			return "its registry status cannot be written: " + err.Error(), nil
		}
		return "its nodes were just asked", nil
	}
	ds, err := g.Client.AppsV1().DaemonSets(g.NS).Get(ctx, g.DS, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "its registry-pivot DaemonSet cannot be read: " + err.Error(), nil
	}
	want, got := int(ds.Status.DesiredNumberScheduled), registrypivot.Count(cm.Data, []string{ackV1})
	if ds.Status.ObservedGeneration < ds.Generation || want == 0 || got < want {
		return fmt.Sprintf("%d of %d nodes confirmed", got, want), nil
	}
	return "", nil
}

// emptied is the record of a chain that never ran, with the mark that holds it.
func emptied(status map[string]string, now time.Time) map[string]string {
	patch := cutoverreconcile.Cleared()
	for k := range status {
		if strings.HasPrefix(k, "step.") {
			patch[k] = ""
		}
	}
	for _, k := range []string{"cutoverStartedAt", "currentStep", "currentStepIndex", "failedStep", "lastError"} {
		patch[k] = ""
	}
	patch["progressPercent"] = "0"
	patch[RequestKey] = done
	patch[AtKey] = now.UTC().Format(time.RFC3339)
	return patch
}

func (r Run) record(ctx context.Context, patch map[string]string) {
	if err := r.Record(ctx, patch); err != nil {
		r.Say("error", "the cutover status cannot be written: "+err.Error())
	}
}
