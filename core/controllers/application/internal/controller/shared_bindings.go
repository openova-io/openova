package controller

// An Application whose alias reuses the shared instance of an implementation
// (one bucket or database service for every Organization) starts only when that
// implementation has written its binding: the Pod mounts the entry of the secret
// store, and the mount fails until the entry exists. The shared release owns the
// binding and writes it last, after the bucket or the database exists, which on
// a cloud's own database service takes many minutes. So the consumer waits, it
// is not ordered behind the writer: Helm's wait keeps its release from Ready
// until the Pod runs on the mounted binding, each attempt is the same install
// again, and no number of attempts ends it. A writer that failed and was
// repaired hours later is picked up without a hand.

import (
	"context"
	"fmt"
	"sort"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// retryWithoutEnd is Flux's remediation.retries for "never give up".
const retryWithoutEnd = -1

// sharedBinding is one alias of an Application bound to the shared instance of
// an implementation, whose release in HostFluxNamespace carries its name.
type sharedBinding struct{ alias, implementation string }

// sharedBindings returns the shared bindings of app, by alias. The install route
// records such a binding with the Context the implementation serves
// (spec.parameters.bindings.<alias>.context); a binding to an instance of the
// Organization's own has none.
func sharedBindings(app *unstructured.Unstructured) []sharedBinding {
	bindings, _, _ := unstructured.NestedMap(app.Object, "spec", "parameters", "bindings")
	var out []sharedBinding
	for alias, v := range bindings {
		b, _ := v.(map[string]interface{})
		implementation, _ := b["implementation"].(string)
		if served, _ := b["context"].(map[string]interface{}); implementation == "" || len(served) == 0 {
			continue
		}
		out = append(out, sharedBinding{alias, implementation})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].alias < out[j].alias })
	return out
}

// installRetries is how often a failed install of app is tried again: the
// configured number, and without end when app waits for a shared binding. With a
// number, a writer slower than all attempts leaves the release stalled for good
// although the binding is there.
func (r *Reconciler) installRetries(app *unstructured.Unstructured) int {
	if len(sharedBindings(app)) > 0 {
		return retryWithoutEnd
	}
	return r.Cfg.HelmReleaseInstallRetries
}

// sharedBindingNote names, in the status of an Application that is not Ready,
// the shared bindings it starts on and what the release that writes each one
// reports in this region. Empty for an Application without one.
func (r *Reconciler) sharedBindingNote(ctx context.Context, app *unstructured.Unstructured) string {
	var parts []string
	for _, b := range sharedBindings(app) {
		state := "Ready not reported"
		hr, err := r.Dynamic.Resource(FluxHelmReleaseGVR).Namespace(r.Cfg.HostFluxNamespace).
			Get(ctx, b.implementation, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
			state = "not installed in this region"
		case err != nil:
			state = "could not be read"
		default:
			if status, reason, _ := readReadyCondition(hr); status != "" {
				state = strings.TrimSpace("Ready=" + status + " " + reason)
			}
		}
		parts = append(parts, fmt.Sprintf("%s, written by the shared release %s (%s)", b.alias, b.implementation, state))
	}
	if len(parts) == 0 {
		return ""
	}
	return "; it starts only when its shared binding exists: " + strings.Join(parts, "; ")
}
