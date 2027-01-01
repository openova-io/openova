package controller

// placement_canonicalize.go — #3969: the tolerant reader of
// `Application.spec.placement`.
//
// The shape is settled in pkg/apis/blueprint/v1alpha1/placement_spec.go: the
// object is the contract; the bare string is a legacy spelling accepted on
// READ only. canonicalizePlacement translates it, on the in-memory CR, at the
// top of Reconcile, so that both reconcile paths see the object.
//
// It sends nothing to the cluster: `spec` has one writer, Flux, from Git
// (ADR-0021 C1 and C6). The stored CR keeps its form and every reconcile
// translates it again. The finalizer and status writers re-fetch before they
// write, so the translation does not leak out through them.
//
// # What it never does
//
// It never INVENTS a placement: an absent `spec.placement` stays absent (the
// Blueprint-default derivation in Reconcile step 4.5 still owns that case). It
// never touches a CR being deleted. It never changes the posture — the mode
// fold is the same Canonicalize the resolver has always applied on read. A
// malformed value is reported as a reconcile error, not translated.

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	bpv1alpha1 "github.com/openova-io/openova/core/controllers/pkg/apis/blueprint/v1alpha1"
)

// canonicalizePlacement replaces a legacy-shaped `spec.placement` on the
// in-memory object by the canonical object. Returns (translated, error).
func (r *Reconciler) canonicalizePlacement(ctx context.Context, app *unstructured.Unstructured) (bool, error) {
	raw, found, err := unstructured.NestedFieldNoCopy(app.Object, "spec", "placement")
	if err != nil || !found {
		return false, nil
	}
	canonical, changed, derr := bpv1alpha1.CanonicalPlacementValue(raw)
	if derr != nil {
		return false, fmt.Errorf("spec.placement: %w", derr)
	}
	if !changed {
		return false, nil
	}

	if err := unstructured.SetNestedField(app.Object, canonical, "spec", "placement"); err != nil {
		return true, fmt.Errorf("mirror canonical placement onto the reconcile object: %w", err)
	}
	r.Log.DebugContext(ctx, "spec.placement has an old form, read as the canonical object (#3969)",
		"app", app.GetName(),
		"namespace", app.GetNamespace(),
		"legacy", fmt.Sprintf("%v", raw),
		"mode", canonical["mode"])
	return true, nil
}
