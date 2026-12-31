package controller

// An Application whose alias reuses the shared instance of an implementation
// (one bucket or database service for every Organization) starts only when that
// implementation has written its binding: the Pod mounts the entry of the secret
// store, and the mount fails until the entry exists. The shared release owns the
// binding and writes it last, after the bucket or the database exists, which on
// a cloud's own database service takes many minutes. So the consumer waits, it
// is not ordered behind the writer: Helm's wait keeps its release from Ready
// until the Pod runs on the mounted binding, and Flux tries a failed install
// again the configured number of times.
//
// A writer slower than all of these tries would leave the release stalled for
// good although the binding came in the end. So once the binding is written, a
// release whose install tries are used up gets its tries anew, one time per
// binding (Flux's resetAt, whose value is the binding's path, so a repeated pass
// asks for nothing). An install that then still fails has another cause: it
// ends Degraded with Flux's own reason after the same number of tries.
//
// The controller reads that a binding is written where its writer reports it,
// in the region the release runs in, never from the secret store: it has no
// right there.

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

// The objects by which the writers of shared bindings report them.
var (
	jobGVR              = schema.GroupVersionResource{Group: "batch", Version: "v1", Resource: "jobs"}
	objectBucketGVR     = schema.GroupVersionResource{Group: "compose.openova.io", Version: "v1alpha1", Resource: "objectbuckets"}
	postgresInstanceGVR = schema.GroupVersionResource{Group: "compose.openova.io", Version: "v1alpha1", Resource: "postgresinstances"}
)

// Flux handles resetAt when requestedAt has the same value: the counts of
// failed tries start at zero and the release is tried again.
const (
	fluxRequestedAt = "reconcile.fluxcd.io/requestedAt"
	fluxResetAt     = "reconcile.fluxcd.io/resetAt"
)

// sharedBinding is one alias of an Application bound to the shared instance of
// an implementation, whose release in HostFluxNamespace carries its name, and
// the path the binding is written to.
type sharedBinding struct{ alias, implementation, path string }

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
		path, _ := b["path"].(string)
		out = append(out, sharedBinding{alias, implementation, path})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].alias < out[j].alias })
	return out
}

// awaitSharedBindings is for an Application that is not Ready. It returns the
// part of its status message that names the shared bindings not written yet and
// what the release that writes each one reports in this region; empty when none
// is missing. With every binding written, it gives each release of refs whose
// install tries are used up its tries anew, once.
func (r *Reconciler) awaitSharedBindings(ctx context.Context, app *unstructured.Unstructured, refs []hrRef) string {
	bindings := sharedBindings(app)
	if len(bindings) == 0 {
		return ""
	}
	var missing, paths []string
	for _, b := range bindings {
		paths = append(paths, b.path)
		written, state, err := r.sharedBindingWritten(ctx, b)
		if err != nil {
			// Not known: neither named as missing nor taken as written.
			r.Log.Warn("application-controller: a shared binding could not be read",
				"app", app.GetNamespace()+"/"+app.GetName(), "alias", b.alias, "implementation", b.implementation, "err", err)
			return ""
		}
		if !written {
			missing = append(missing, fmt.Sprintf("%s, written by the shared release %s (%s)", b.alias, b.implementation, state))
		}
	}
	if len(missing) > 0 {
		return "; it starts only when its shared binding exists, which is not written yet: " + strings.Join(missing, "; ")
	}
	token := fmt.Sprintf("shared-binding-%x", sha256.Sum256([]byte(strings.Join(paths, "\n"))))[:31]
	for _, ref := range refs {
		if err := r.restartInstallTries(ctx, ref, token); err != nil {
			r.Log.Warn("application-controller: the install tries could not be started anew",
				"namespace", ref.namespace, "name", ref.name, "err", err)
		}
	}
	return ""
}

// sharedBindingWritten reports whether the writer of b says in this region that
// b is written, and the Ready condition of its release.
func (r *Reconciler) sharedBindingWritten(ctx context.Context, b sharedBinding) (written bool, state string, err error) {
	hr, err := r.Dynamic.Resource(FluxHelmReleaseGVR).Namespace(r.Cfg.HostFluxNamespace).
		Get(ctx, b.implementation, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, "not installed in this region", nil
	}
	if err != nil {
		return false, "", err
	}
	state = "Ready not reported"
	if status, reason, _ := readReadyCondition(hr); status != "" {
		state = strings.TrimSpace("Ready=" + status + " " + reason)
	}
	ns, _, _ := unstructured.NestedString(hr.Object, "spec", "targetNamespace")
	if ns == "" {
		ns = hr.GetNamespace()
	}
	for _, w := range []struct {
		gvr    schema.GroupVersionResource
		writes func(o *unstructured.Unstructured, path string) bool
	}{{jobGVR, jobWrote}, {objectBucketGVR, bucketWrote}, {postgresInstanceGVR, databaseWrote}} {
		l, err := r.Dynamic.Resource(w.gvr).Namespace(ns).List(ctx, metav1.ListOptions{})
		if apierrors.IsNotFound(err) {
			continue // the region has no definition of the kind
		}
		if err != nil {
			return false, "", fmt.Errorf("list %s in %s: %w", w.gvr.Resource, ns, err)
		}
		for i := range l.Items {
			if w.writes(&l.Items[i], b.path) {
				return true, state, nil
			}
		}
	}
	return false, state, nil
}

// jobWrote: the Job of bp-object-bucket that writes the binding to path has
// succeeded (platform/object-bucket, objectBucket.job in mode create).
func jobWrote(o *unstructured.Unstructured, path string) bool {
	if n, _, _ := unstructured.NestedInt64(o.Object, "status", "succeeded"); n < 1 {
		return false
	}
	containers, _, _ := unstructured.NestedSlice(o.Object, "spec", "template", "spec", "containers")
	for _, c := range containers {
		cm, _ := c.(map[string]interface{})
		env, _ := cm["env"].([]interface{})
		values := map[string]string{}
		for _, e := range env {
			em, _ := e.(map[string]interface{})
			name, _ := em["name"].(string)
			values[name], _ = em["value"].(string)
		}
		if values["MODE"] == "create" && path != "" && values["BINDING_PATH"] == path {
			return true
		}
	}
	return false
}

// bucketWrote: the ObjectBucket of bp-object-bucket-managed names path as written.
func bucketWrote(o *unstructured.Unstructured, path string) bool {
	got, _, _ := unstructured.NestedString(o.Object, "status", "bindingPath")
	return path != "" && got == path
}

// databaseWrote: the PostgresInstance of bp-postgres-managed names path as written.
func databaseWrote(o *unstructured.Unstructured, path string) bool {
	databases, _, _ := unstructured.NestedSlice(o.Object, "status", "databases")
	for _, d := range databases {
		if dm, _ := d.(map[string]interface{}); path != "" && dm["bindingPath"] == path {
			return true
		}
	}
	return false
}

// restartInstallTries asks Flux to count the failed installs of the release ref
// from zero, when Flux has given up on them and was not asked with token before.
func (r *Reconciler) restartInstallTries(ctx context.Context, ref hrRef, token string) error {
	res := r.Dynamic.Resource(FluxHelmReleaseGVR).Namespace(ref.namespace)
	hr, err := res.Get(ctx, ref.name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if hr.GetAnnotations()[fluxResetAt] == token || !installGivenUp(hr) {
		return nil
	}
	patch, err := json.Marshal(map[string]interface{}{"metadata": map[string]interface{}{
		"annotations": map[string]string{fluxRequestedAt: token, fluxResetAt: token}}})
	if err != nil {
		return err
	}
	if _, err := res.Patch(ctx, ref.name, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
		return err
	}
	r.Log.Info("the shared bindings are written: the install of the release starts its tries anew",
		"namespace", ref.namespace, "name", ref.name)
	return nil
}

// installGivenUp: Flux has stalled hr after failed installs.
func installGivenUp(hr *unstructured.Unstructured) bool {
	if n, _, _ := unstructured.NestedInt64(hr.Object, "status", "installFailures"); n < 1 {
		return false
	}
	conds, _, _ := unstructured.NestedSlice(hr.Object, "status", "conditions")
	for _, c := range conds {
		if cm, _ := c.(map[string]interface{}); cm["type"] == "Stalled" && cm["status"] == "True" {
			return true
		}
	}
	return false
}
