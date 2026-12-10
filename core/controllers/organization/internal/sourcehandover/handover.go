// Package sourcehandover hands the per-Organization objects over from the
// retired org-tenants Flux source to the organization-controller without
// removing anything an existing Organization runs (CTL-208).
//
// Until CTL-208 the catalyst-api committed one overlay per Organization under
// clusters/<sovereign>/org-tenants/, and the Flux Kustomization
// flux-system/org-tenants (prune: true) applied it: the per-Organization
// HelmRelease bp-keycloak-<org> and the Certificate of an own domain. The
// controller now renders the same-named objects into the shared host apps
// tree, and the chart no longer ships the org-tenants GitRepository and
// Kustomization, so the upgrade deletes them.
//
// What the pinned Flux does on that deletion (flux2 v2.8.8 installs
// kustomize-controller v1.8.5; internal/controller/kustomization_controller.go):
//
//   - line 168: a Kustomization with a deletionTimestamp goes to finalize
//     before the suspend check, so a deleted Kustomization is finalized
//     whether it is suspended or not;
//   - lines 1087-1106 (finalizerShouldDeleteResources): it returns false when
//     spec.suspend is true or the inventory is empty; under the default
//     deletionPolicy MirrorPrune it returns spec.prune;
//   - line 1117 (finalize): the inventory objects are deleted only when that
//     function returns true; otherwise they are left in place (orphaned).
//
// The chart rendered the Kustomization with prune: true and no
// deletionPolicy, so a plain deletion removes every bp-keycloak-<org>
// HelmRelease and every own-domain Certificate. Release therefore stores
// spec.prune=false and spec.suspend=true BEFORE the deletion, and waits until
// kustomize-controller has handled a reconcile of the stored object:
//
//   - lines 139-151: the deferred finalizeStatus runs on every reconcile,
//     including the suspended path that returns before applying anything;
//   - lines 1224-1236 (finalizeStatus): status.lastHandledReconcileAt is set
//     to the reconcile.fluxcd.io/requestedAt annotation unconditionally, and
//     status.observedGeneration to metadata.generation only when Ready.
//
// One merge patch carries prune, suspend and a fresh requestedAt token, so a
// status that shows the token (or the patched generation) proves that the
// controller has read the patched spec. kustomize-controller never runs two
// reconciles of one key at once, so it also proves that a reconcile started
// under the old spec has finished: from then on the old writer applies
// nothing, and the finalizer orphans the objects when Helm deletes the source.
//
// The order against Helm: Release runs in a pre-upgrade hook Job, and Helm
// deletes the dropped templates only after every pre-upgrade hook has
// completed (helm v3.18.4 pkg/action/upgrade.go: the pre-upgrade hooks at
// line 421, then KubeClient.Update at line 429, which deletes the resources
// of the old release that the new one lacks at pkg/kube/client.go line 436;
// helm v4.1.3 has the same order at upgrade.go lines 457 and 466). So the
// suspended Kustomization and its GitRepository are deleted by Helm after
// the hook has seen the controller handle the patched spec, and their
// objects stay. An upgrade run without hooks (helm --no-hooks) skips Release
// and is not supported for this release: Helm then deletes the source while
// spec.prune is true and kustomize-controller removes its objects. While the
// source is live the controller writes nothing for a funnel Organization and
// says so in the Organization's Ready condition; once it is gone the
// controller writes the objects again.
//
// A failed hand-over never leaves the source half-retired. Before its patch
// Release records the spec.prune and spec.suspend it read, in the annotation
// OriginalAnnotation of the same patch. On every error after it has read the
// object (a refused patch, a read that fails, kustomize-controller down or too
// slow for the timeout, a cancel such as the SIGTERM of the Job's deadline,
// a second writer) it patches both fields back to those values and removes
// the annotation, with a context of its own, and returns the error: the hook
// exits non-zero, the upgrade fails, and the old release's source is again
// the one writer of the per-Organization objects. A run that finds the
// annotation (an earlier run that was killed before it could restore) takes
// the originals from it, not from the half-retired spec, so running the hook
// again any number of times is safe.
package sourcehandover

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// Command is the organization-controller subcommand the chart's
	// pre-upgrade hook runs.
	Command = "release-org-tenants-source"
	// Namespace and Name address the retired Kustomization.
	Namespace = "flux-system"
	Name      = "org-tenants"
	// RequestedAtAnnotation is Flux's reconcile-request annotation.
	RequestedAtAnnotation = "reconcile.fluxcd.io/requestedAt"
	// OriginalAnnotation holds, from the hand-over patch until a restore,
	// the spec.prune and spec.suspend the Kustomization had before the first
	// run changed them, as JSON; a field that was not set is left out.
	OriginalAnnotation = "openova.io/source-handover-original"
)

// original is the spec.prune and spec.suspend Release found; nil is a field
// that was not set.
type original struct {
	Prune   *bool `json:"prune,omitempty"`
	Suspend *bool `json:"suspend,omitempty"`
}

func (o original) String() string {
	show := func(b *bool) string {
		if b == nil {
			return "unset"
		}
		return fmt.Sprint(*b)
	}
	return "prune=" + show(o.Prune) + ", suspend=" + show(o.Suspend)
}

// originalOf returns the fields to restore: those an earlier run recorded in
// OriginalAnnotation, else the stored spec.
func originalOf(obj *unstructured.Unstructured) (original, error) {
	var o original
	if v, ok := obj.GetAnnotations()[OriginalAnnotation]; ok {
		if err := json.Unmarshal([]byte(v), &o); err != nil {
			return original{}, fmt.Errorf("read the originals an earlier run recorded in %s: %w", OriginalAnnotation, err)
		}
		return o, nil
	}
	if p, set, err := unstructured.NestedBool(obj.Object, "spec", "prune"); err == nil && set {
		o.Prune = &p
	}
	if s, set, err := unstructured.NestedBool(obj.Object, "spec", "suspend"); err == nil && set {
		o.Suspend = &s
	}
	return o, nil
}

// GVK is the Flux Kustomization kind the pinned Flux serves.
var GVK = schema.GroupVersionKind{Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Kind: "Kustomization"}

// Outcome says what Release found.
type Outcome string

const (
	// Absent: no org-tenants Kustomization (or no Kustomization kind at
	// all) — nothing to hand over.
	Absent Outcome = "absent"
	// Released: prune and suspend are stored and kustomize-controller has
	// handled the request.
	Released Outcome = "released"
)

// Releaser stores prune=false and suspend=true on flux-system/org-tenants and
// waits until kustomize-controller has handled that spec.
type Releaser struct {
	Client   client.Client
	Interval time.Duration
	Timeout  time.Duration
	// Token is the requestedAt value; empty means the current time.
	Token string
	// RestoreTimeout bounds the restore after an error; zero means 20s,
	// inside the 30s a Pod is given after SIGTERM.
	RestoreTimeout time.Duration
	Log            func(format string, args ...any)
}

func (r *Releaser) logf(format string, args ...any) {
	if r.Log != nil {
		r.Log(format, args...)
	}
}

func newObject() *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(GVK)
	return u
}

// get reads the Kustomization; found is false when it or its kind is absent.
func get(ctx context.Context, c client.Client) (obj *unstructured.Unstructured, found bool, err error) {
	obj = newObject()
	err = c.Get(ctx, types.NamespacedName{Namespace: Namespace, Name: Name}, obj)
	switch {
	case err == nil:
		return obj, true, nil
	case apierrors.IsNotFound(err), meta.IsNoMatchError(err):
		return nil, false, nil
	default:
		return nil, false, err
	}
}

// Live reports whether flux-system/org-tenants exists and is not suspended,
// that is whether the retired source may still apply the per-Organization
// objects. An error is returned as is: the caller holds its own writes then.
func Live(ctx context.Context, c client.Client) (bool, error) {
	obj, found, err := get(ctx, c)
	if err != nil || !found {
		return false, err
	}
	suspended, _, _ := unstructured.NestedBool(obj.Object, "spec", "suspend")
	return !suspended, nil
}

// Release hands the objects over; see the package comment. It returns Absent
// when there is nothing to hand over and an error whenever it cannot make sure
// that the controller handled the patched spec.
func (r *Releaser) Release(ctx context.Context) (Outcome, error) {
	if r.Client == nil {
		return "", errors.New("sourcehandover: no Kubernetes client")
	}
	interval, timeout := r.Interval, r.Timeout
	if interval <= 0 {
		interval = 2 * time.Second
	}
	if timeout <= 0 {
		timeout = 3 * time.Minute
	}
	token := r.Token
	if token == "" {
		token = time.Now().UTC().Format(time.RFC3339Nano)
	}

	obj, found, err := get(ctx, r.Client)
	if err != nil {
		return "", fmt.Errorf("read %s/%s: %w", Namespace, Name, err)
	}
	if !found {
		r.logf("%s/%s is absent: nothing to hand over", Namespace, Name)
		return Absent, nil
	}

	orig, err := originalOf(obj)
	if err != nil {
		return "", err
	}
	recorded, err := json.Marshal(orig)
	if err != nil {
		return "", err
	}
	patch, err := json.Marshal(map[string]any{
		"metadata": map[string]any{"annotations": map[string]any{RequestedAtAnnotation: token, OriginalAnnotation: string(recorded)}},
		"spec":     map[string]any{"prune": false, "suspend": true},
	})
	if err != nil {
		return "", err
	}
	if err := r.Client.Patch(ctx, obj, client.RawPatch(types.MergePatchType, patch)); err != nil {
		if apierrors.IsNotFound(err) {
			r.logf("%s/%s went away before the patch: nothing to hand over", Namespace, Name)
			return Absent, nil
		}
		return "", r.restore(fmt.Errorf("store prune=false and suspend=true on %s/%s: %w", Namespace, Name, err), orig, interval)
	}
	patchedGen := obj.GetGeneration()
	r.logf("stored prune=false and suspend=true on %s/%s (generation %d, requestedAt %s; to restore on an error: %s); waiting for kustomize-controller", Namespace, Name, patchedGen, token, orig)

	deadline := time.Now().Add(timeout)
	var last string // every pass of the loop sets it before the deadline reads it
	for {
		cur, found, err := get(ctx, r.Client)
		switch {
		case err != nil:
			last = "read failed: " + err.Error()
		case !found:
			// Deleted after the patch: the finalizer read the stored spec.
			r.logf("%s/%s is gone after the patch: handed over", Namespace, Name)
			return Released, nil
		default:
			if ok, why := handled(cur, token, patchedGen); ok {
				r.logf("kustomize-controller handled %s/%s: %s", Namespace, Name, why)
				return Released, nil
			} else {
				last = why
			}
		}
		if !time.Now().Before(deadline) {
			return "", r.restore(fmt.Errorf("kustomize-controller did not handle the patched %s/%s within %s (%s), so the upgrade stops here", Namespace, Name, timeout, last), orig, interval)
		}
		select {
		case <-ctx.Done():
			return "", r.restore(fmt.Errorf("waiting for kustomize-controller on %s/%s: %w (%s)", Namespace, Name, ctx.Err(), last), orig, interval)
		case <-time.After(interval):
		}
	}
}

// restore patches spec.prune and spec.suspend back to orig and removes
// OriginalAnnotation, retrying every interval until RestoreTimeout, with a
// context of its own so a cancelled run still restores. It returns cause
// with the restore's result appended; the caller exits non-zero either way.
func (r *Releaser) restore(cause error, orig original, interval time.Duration) error {
	wait := r.RestoreTimeout
	if wait <= 0 {
		wait = 20 * time.Second
	}
	spec := map[string]any{"prune": nil, "suspend": nil}
	if orig.Prune != nil {
		spec["prune"] = *orig.Prune
	}
	if orig.Suspend != nil {
		spec["suspend"] = *orig.Suspend
	}
	patch, err := json.Marshal(map[string]any{
		"metadata": map[string]any{"annotations": map[string]any{OriginalAnnotation: nil}},
		"spec":     spec,
	})
	if err != nil {
		return fmt.Errorf("%w; restore %s: %v", cause, orig, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	for {
		obj := newObject()
		obj.SetNamespace(Namespace)
		obj.SetName(Name)
		err = r.Client.Patch(ctx, obj, client.RawPatch(types.MergePatchType, patch))
		switch {
		case err == nil:
			r.logf("restored %s on %s/%s: the old source is the one writer again", orig, Namespace, Name)
			return fmt.Errorf("%w; restored %s on %s/%s", cause, orig, Namespace, Name)
		case apierrors.IsNotFound(err):
			return fmt.Errorf("%w; %s/%s is gone, nothing to restore", cause, Namespace, Name)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w; restoring %s on %s/%s failed too, the source stays suspended with prune=false until a run of the hook succeeds or restores it: %v", cause, orig, Namespace, Name, err)
		case <-time.After(interval):
		}
	}
}

// handled reports whether the stored object shows that kustomize-controller
// reconciled the patched spec: prune false and suspend true are stored, and
// the status carries the request token or a generation at least the patched
// one.
func handled(obj *unstructured.Unstructured, token string, patchedGen int64) (bool, string) {
	prune, pruneSet, _ := unstructured.NestedBool(obj.Object, "spec", "prune")
	suspend, _, _ := unstructured.NestedBool(obj.Object, "spec", "suspend")
	if !pruneSet || prune || !suspend {
		return false, fmt.Sprintf("the stored spec is prune=%t (set %t), suspend=%t: another writer changed it", prune, pruneSet, suspend)
	}
	lastHandled, _, _ := unstructured.NestedString(obj.Object, "status", "lastHandledReconcileAt")
	if lastHandled == token {
		return true, "status.lastHandledReconcileAt carries the request " + token
	}
	observed, _, _ := unstructured.NestedInt64(obj.Object, "status", "observedGeneration")
	if patchedGen > 0 && observed >= patchedGen {
		return true, fmt.Sprintf("status.observedGeneration %d reached the patched generation %d", observed, patchedGen)
	}
	return false, fmt.Sprintf("status.lastHandledReconcileAt=%q, status.observedGeneration=%d, patched generation %d", lastHandled, observed, patchedGen)
}
