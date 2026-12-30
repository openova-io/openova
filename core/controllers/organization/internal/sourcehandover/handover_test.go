package sourcehandover

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const testRequestedAt = "2026-12-10T00:00:00Z"

// seed is the org-tenants Kustomization as the retired chart rendered it,
// Ready at generation 3.
func seed() *unstructured.Unstructured {
	u := newObject()
	u.SetNamespace(Namespace)
	u.SetName(Name)
	u.SetGeneration(3)
	u.Object["spec"] = map[string]any{
		"interval": "1m",
		"path":     "./clusters/t1.omani.works/org-tenants",
		"prune":    true,
		"wait":     false,
		"sourceRef": map[string]any{
			"kind": "GitRepository",
			"name": "openova-org-tenants",
		},
	}
	u.Object["status"] = map[string]any{"observedGeneration": int64(3)}
	return u
}

// controller emulates kustomize-controller v1.8.5 on every read that follows
// the patch: mode "token" copies the requestedAt annotation into
// status.lastHandledReconcileAt (finalizeStatus, any Ready state); mode
// "generation" sets status.observedGeneration to metadata.generation (the
// Ready path); "stale" writes an older token; "revert" stores prune=true as a
// second writer would; "delete" removes the object; "none" never reconciles.
func newClient(t *testing.T, mode string, objs ...client.Object) client.WithWatch {
	t.Helper()
	b := fake.NewClientBuilder().WithObjects(objs...)
	return b.WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			u, ok := obj.(*unstructured.Unstructured)
			if !ok || u.GetAnnotations()[RequestedAtAnnotation] == "" {
				return nil
			}
			switch mode {
			case "token":
				_ = unstructured.SetNestedField(u.Object, u.GetAnnotations()[RequestedAtAnnotation], "status", "lastHandledReconcileAt")
			case "generation":
				_ = unstructured.SetNestedField(u.Object, u.GetGeneration(), "status", "observedGeneration")
			case "stale":
				_ = unstructured.SetNestedField(u.Object, "2020-01-01T00:00:00Z", "status", "lastHandledReconcileAt")
			case "revert":
				_ = unstructured.SetNestedField(u.Object, true, "spec", "prune")
				_ = unstructured.SetNestedField(u.Object, u.GetAnnotations()[RequestedAtAnnotation], "status", "lastHandledReconcileAt")
			case "readfail":
				// The API server stops answering reads after the patch,
				// until the restore removes the originals annotation.
				if u.GetAnnotations()[OriginalAnnotation] != "" {
					return apierrors.NewServiceUnavailable("the API server is down")
				}
				return nil
			case "delete":
				if err := c.Delete(ctx, u); err != nil {
					return err
				}
				return c.Get(ctx, key, obj, opts...)
			default:
				return nil
			}
			return c.Update(ctx, u)
		},
	}).Build()
}

func release(t *testing.T, c client.Client) (Outcome, error) {
	t.Helper()
	r := &Releaser{Client: c, Interval: time.Millisecond, Timeout: 100 * time.Millisecond, Token: testRequestedAt, Log: t.Logf}
	return r.Release(context.Background())
}

func stored(t *testing.T, c client.Client) *unstructured.Unstructured {
	t.Helper()
	u, found, err := get(context.Background(), c)
	if err != nil || !found {
		t.Fatalf("read back the Kustomization: found=%t err=%v", found, err)
	}
	return u
}

// The patch stores prune=false and suspend=true and the request token, and
// touches nothing else of the spec.
func TestReleaseStoresPruneFalseSuspendTrueAndToken(t *testing.T) {
	c := newClient(t, "token", seed())
	out, err := release(t, c)
	if err != nil || out != Released {
		t.Fatalf("Release = %q, %v; want released", out, err)
	}
	u := stored(t, c)
	if prune, set, _ := unstructured.NestedBool(u.Object, "spec", "prune"); !set || prune {
		t.Errorf("spec.prune = %t (set %t), want false: a deletion would prune every per-Organization object", prune, set)
	}
	if suspend, _, _ := unstructured.NestedBool(u.Object, "spec", "suspend"); !suspend {
		t.Errorf("spec.suspend is not true: the old source would keep applying next to the controller")
	}
	if got := u.GetAnnotations()[RequestedAtAnnotation]; got != testRequestedAt {
		t.Errorf("requestedAt = %q, want %q", got, testRequestedAt)
	}
	if p, _, _ := unstructured.NestedString(u.Object, "spec", "path"); p != "./clusters/t1.omani.works/org-tenants" {
		t.Errorf("spec.path changed to %q: the patch must touch only prune and suspend", p)
	}
}

// Sure through status.lastHandledReconcileAt (the suspended path, any Ready).
func TestReleaseSureByRequestToken(t *testing.T) {
	if out, err := release(t, newClient(t, "token", seed())); err != nil || out != Released {
		t.Fatalf("Release = %q, %v; want released", out, err)
	}
}

// Sure through status.observedGeneration reaching the patched generation.
func TestReleaseSureByObservedGeneration(t *testing.T) {
	u := seed()
	u.Object["status"] = map[string]any{"observedGeneration": int64(2)}
	if out, err := release(t, newClient(t, "generation", u)); err != nil || out != Released {
		t.Fatalf("Release = %q, %v; want released", out, err)
	}
}

// Deleted after the patch: the finalizer read the stored spec.
func TestReleaseGoneAfterPatchIsReleased(t *testing.T) {
	if out, err := release(t, newClient(t, "delete", seed())); err != nil || out != Released {
		t.Fatalf("Release = %q, %v; want released", out, err)
	}
}

// Not sure: the controller never handles the request, handles an older one,
// or a second writer stores prune=true again. Each fails plainly.
func TestReleaseFailsWhenNotSure(t *testing.T) {
	for _, mode := range []string{"none", "stale", "revert"} {
		t.Run(mode, func(t *testing.T) {
			u := seed()
			u.Object["status"] = map[string]any{"observedGeneration": int64(2)}
			out, err := release(t, newClient(t, mode, u))
			if err == nil || out != "" {
				t.Fatalf("Release = %q, %v; want an error", out, err)
			}
			if !strings.Contains(err.Error(), "did not handle") {
				t.Errorf("error %q does not say kustomize-controller did not handle the request", err)
			}
		})
	}
}

// Nothing to hand over: no object, or no Kustomization kind on the cluster.
func TestReleaseAbsentExitsClean(t *testing.T) {
	if out, err := release(t, newClient(t, "token")); err != nil || out != Absent {
		t.Fatalf("no object: Release = %q, %v; want absent", out, err)
	}
	noKind := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return &meta.NoKindMatchError{GroupKind: GVK.GroupKind(), SearchedVersions: []string{GVK.Version}}
		},
	}).Build()
	if out, err := release(t, noKind); err != nil || out != Absent {
		t.Fatalf("no kind: Release = %q, %v; want absent", out, err)
	}
}

func ptr(b bool) *bool { return &b }

// pending is seed with an observedGeneration below the generation, so only
// the token can prove the hand-over.
func pending() *unstructured.Unstructured {
	u := seed()
	u.Object["status"] = map[string]any{"observedGeneration": int64(2)}
	return u
}

// restoredTo asserts that the stored spec.prune and spec.suspend are want
// (nil: not set) and that the originals annotation is gone.
func restoredTo(t *testing.T, c client.Client, prune, suspend *bool) {
	t.Helper()
	u := stored(t, c)
	for _, f := range []struct {
		name string
		want *bool
	}{{"prune", prune}, {"suspend", suspend}} {
		got, set, _ := unstructured.NestedBool(u.Object, "spec", f.name)
		switch {
		case f.want == nil && set:
			t.Errorf("spec.%s = %t, want it unset as before the run", f.name, got)
		case f.want != nil && (!set || got != *f.want):
			t.Errorf("spec.%s = %t (set %t), want %t as before the run: the source stays half-retired", f.name, got, set, *f.want)
		}
	}
	if v, ok := u.GetAnnotations()[OriginalAnnotation]; ok {
		t.Errorf("the originals annotation is still there (%s) after the restore", v)
	}
}

// Every error after the read puts prune and suspend back to what the run read
// and fails: kustomize-controller down (it never reconciles), too slow for
// the timeout (it has handled only an older request), a second writer, and
// reads that fail during the wait.
func TestReleaseRestoresOnEveryErrorPath(t *testing.T) {
	unset := pending()
	unstructured.RemoveNestedField(unset.Object, "spec", "prune")
	for _, tc := range []struct {
		name, mode     string
		obj            *unstructured.Unstructured
		prune, suspend *bool
	}{
		{"controller down", "none", pending(), ptr(true), nil},
		{"controller down, prune never set", "none", unset, nil, nil},
		{"timeout", "stale", pending(), ptr(true), nil},
		{"second writer", "revert", pending(), ptr(true), nil},
		{"reads fail during the wait", "readfail", pending(), ptr(true), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newClient(t, tc.mode, tc.obj)
			out, err := release(t, c)
			if err == nil || out != "" {
				t.Fatalf("Release = %q, %v; want an error, so the hook exits non-zero", out, err)
			}
			if !strings.Contains(err.Error(), "did not handle") || !strings.Contains(err.Error(), "restored") {
				t.Errorf("error %q does not say the request was not handled and the spec was restored", err)
			}
			restoredTo(t, c, tc.prune, tc.suspend)
		})
	}
}

// A cancel during the wait (the Job's deadline sends SIGTERM) restores with a
// context of its own.
func TestReleaseRestoresOnCancel(t *testing.T) {
	c := newClient(t, "none", pending())
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	r := &Releaser{Client: c, Interval: time.Millisecond, Timeout: time.Minute, Token: testRequestedAt, Log: t.Logf}
	out, err := r.Release(ctx)
	if err == nil || out != "" {
		t.Fatalf("Release = %q, %v; want an error", out, err)
	}
	if !strings.Contains(err.Error(), "deadline exceeded") || !strings.Contains(err.Error(), "restored") {
		t.Errorf("error %q does not name the cancel and the restore", err)
	}
	restoredTo(t, c, ptr(true), nil)
}

// refusing is a client whose API server refuses the hand-over patch (a patch
// that stores suspend=true) and accepts every other.
func refusing(t *testing.T, objs ...client.Object) client.WithWatch {
	t.Helper()
	return fake.NewClientBuilder().WithObjects(objs...).WithInterceptorFuncs(interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			data, err := patch.Data(obj)
			if err != nil {
				return err
			}
			if strings.Contains(string(data), `"suspend":true`) {
				return apierrors.NewForbidden(schema.GroupResource{Group: GVK.Group, Resource: "kustomizations"}, Name, errors.New("the hook's Role does not grant patch"))
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	}).Build()
}

// When the restore itself cannot be stored, the error says so and the
// originals stay recorded on the object, so the next run restores them.
func TestReleaseFailedRestoreKeepsTheOriginals(t *testing.T) {
	c := fake.NewClientBuilder().WithObjects(pending()).WithInterceptorFuncs(interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			data, err := patch.Data(obj)
			if err != nil {
				return err
			}
			if !strings.Contains(string(data), `"suspend":true`) {
				return apierrors.NewServiceUnavailable("the API server is down")
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	}).Build()
	r := &Releaser{Client: c, Interval: time.Millisecond, Timeout: 20 * time.Millisecond, RestoreTimeout: 20 * time.Millisecond, Token: testRequestedAt, Log: t.Logf}
	out, err := r.Release(context.Background())
	if err == nil || out != "" || !strings.Contains(err.Error(), "failed too") {
		t.Fatalf("Release = %q, %v; want an error that says the restore failed too", out, err)
	}
	if got := stored(t, c).GetAnnotations()[OriginalAnnotation]; got != `{"prune":true}` {
		t.Errorf("the originals annotation is %q after a failed restore, want {\"prune\":true}", got)
	}
}

// A refused patch fails the run and leaves the spec as it was read; when an
// earlier run was killed before it could restore, the refused run restores
// the originals that run recorded.
func TestReleaseRestoresAfterARefusedPatch(t *testing.T) {
	c := refusing(t, pending())
	if out, err := release(t, c); err == nil || out != "" || !strings.Contains(err.Error(), "forbidden") {
		t.Fatalf("Release = %q, %v; want the refusal as an error", out, err)
	}
	restoredTo(t, c, ptr(true), nil)

	killed := pending()
	_ = unstructured.SetNestedField(killed.Object, false, "spec", "prune")
	_ = unstructured.SetNestedField(killed.Object, true, "spec", "suspend")
	killed.SetAnnotations(map[string]string{OriginalAnnotation: `{"prune":true}`})
	c = refusing(t, killed)
	if out, err := release(t, c); err == nil || out != "" {
		t.Fatalf("Release = %q, %v; want an error", out, err)
	}
	restoredTo(t, c, ptr(true), nil)
}

// Safe to run repeatedly: failed runs in a row each restore the originals; a
// run that finds the spec a killed run left takes the originals from the
// annotation, not from the half-retired spec; a run that then succeeds
// records the true originals again.
func TestReleaseRerunIsSafe(t *testing.T) {
	u := pending()
	_ = unstructured.SetNestedField(u.Object, false, "spec", "suspend")
	c := newClient(t, "none", u)
	for run := 1; run <= 2; run++ {
		if _, err := release(t, c); err == nil {
			t.Fatalf("run %d: want an error", run)
		}
		restoredTo(t, c, ptr(true), ptr(false))
	}

	killed := pending()
	_ = unstructured.SetNestedField(killed.Object, false, "spec", "prune")
	_ = unstructured.SetNestedField(killed.Object, true, "spec", "suspend")
	killed.SetAnnotations(map[string]string{OriginalAnnotation: `{"prune":true,"suspend":false}`})
	c = newClient(t, "none", killed)
	if _, err := release(t, c); err == nil {
		t.Fatal("after a killed run: want an error")
	}
	restoredTo(t, c, ptr(true), ptr(false))

	killed.SetResourceVersion("")
	c = newClient(t, "token", killed)
	if out, err := release(t, c); err != nil || out != Released {
		t.Fatalf("Release = %q, %v; want released", out, err)
	}
	if got := stored(t, c).GetAnnotations()[OriginalAnnotation]; got != `{"prune":true,"suspend":false}` {
		t.Errorf("the successful run recorded the originals %s, want those of the first run", got)
	}
}

// The token alone proves the hand-over of a Kustomization that is not Ready:
// kustomize-controller v1.8.5 sets status.lastHandledReconcileAt on every
// reconcile but moves status.observedGeneration only on Ready=True. With
// Ready=False and observedGeneration below the patched generation, the run is
// released when the token is the request's and fails when it is not.
func TestReleaseTokenIsTheProofWhileNotReady(t *testing.T) {
	for _, tc := range []struct {
		mode string
		want Outcome
	}{{"token", Released}, {"stale", ""}} {
		t.Run(tc.mode, func(t *testing.T) {
			u := seed()
			u.Object["status"] = map[string]any{
				"observedGeneration": int64(2),
				"conditions":         []any{map[string]any{"type": "Ready", "status": "False", "reason": "ReconciliationFailed"}},
			}
			c := newClient(t, tc.mode, u)
			out, err := release(t, c)
			if out != tc.want || (tc.want == Released) != (err == nil) {
				t.Fatalf("Release = %q, %v; want %q", out, err, tc.want)
			}
			if og, _, _ := unstructured.NestedInt64(stored(t, c).Object, "status", "observedGeneration"); og != 2 {
				t.Errorf("observedGeneration moved to %d: the token was not the only proof", og)
			}
		})
	}
}

// Live holds the controller's own writes while the old source may apply.
func TestLive(t *testing.T) {
	ctx := context.Background()
	if live, err := Live(ctx, newClient(t, "none", seed())); err != nil || !live {
		t.Errorf("unsuspended source: Live = %t, %v; want true", live, err)
	}
	s := seed()
	_ = unstructured.SetNestedField(s.Object, true, "spec", "suspend")
	if live, err := Live(ctx, newClient(t, "none", s)); err != nil || live {
		t.Errorf("suspended source: Live = %t, %v; want false", live, err)
	}
	if live, err := Live(ctx, newClient(t, "none")); err != nil || live {
		t.Errorf("absent source: Live = %t, %v; want false", live, err)
	}
}
