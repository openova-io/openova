package controller

// secret_copies.go - SOV-737. An Organization needs two Secrets that the
// platform's copier (bp-reflector) makes: its access file in flux-system and
// the pull login in its own namespace. The copier does not write over a Secret
// of the same name that another program made (platform/reflector/chart/
// templates/copier-own-copies.yaml), so the copy is then missing. The status
// names that Secret.
//
// Only the metadata is read, so no value of a Secret enters this process.

import (
	"context"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
)

const (
	secretCopiesCondition = "SecretCopiesInPlace"

	// The copier's annotations: the source a copy names, which anybody may
	// write, and the mark that only the copier puts on an existing object.
	copySourceAnnotation = "reflector.v1.k8s.emberstack.com/reflects"
	copyMarkAnnotation   = "reflector.v1.k8s.emberstack.com/auto-reflects"

	// copyFillTime is how long a declared copy may stand without the mark: its
	// source comes later. The signup of an Organization waits as long
	// (vclusterKubeconfigWaitTimeout in core/services/provisioning).
	copyFillTime = 5 * time.Minute
)

// secretCopiesNotInPlace returns the condition that names the Secrets standing
// where a copy of the Organization belongs, or none. A Secret that is not there
// yet is no finding: other conditions wait for it. A failed read is logged and
// is no finding either. again asks for another look: nothing announces that a
// Secret was replaced, or that a declared copy stayed empty.
func (r *Reconciler) secretCopiesNotInPlace(ctx context.Context, slug string) (conds []orgapi.Condition, again bool) {
	reader := r.PodReader
	if reader == nil {
		reader = r.Client
	}
	now := time.Now()
	if r.Now != nil {
		now = r.Now()
	}
	accessFile := perOrgKubeconfigSecretName(slug)
	var found []string
	for _, c := range []struct{ copied, source types.NamespacedName }{
		{types.NamespacedName{Namespace: "flux-system", Name: accessFile}, types.NamespacedName{Namespace: slug, Name: accessFile}},
		{types.NamespacedName{Namespace: slug, Name: "ghcr-pull"}, types.NamespacedName{Namespace: "flux-system", Name: "ghcr-pull"}},
	} {
		s := &metav1.PartialObjectMetadata{}
		s.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Secret"))
		if err := reader.Get(ctx, client.ObjectKey(c.copied), s); err != nil {
			if !apierrors.IsNotFound(err) {
				r.Log.Info("the copy of a Secret could not be read", "secret", c.copied.String(), "error", err.Error())
				again = true
			}
			continue
		}
		_, marked := s.Annotations[copyMarkAnnotation]
		switch {
		case s.Annotations[copySourceAnnotation] != c.source.String():
			found = append(found, fmt.Sprintf("the Secret %s was made by another program and is not written over; the copy of %s is missing", c.copied, c.source))
		case !marked && now.Sub(s.CreationTimestamp.Time) <= copyFillTime:
			again = true
		case !marked:
			found = append(found, fmt.Sprintf("the Secret %s names %s as its source and was never filled from it: the source is missing, or the Secret has content of its own", c.copied, c.source))
		}
	}
	if len(found) == 0 {
		return nil, again
	}
	return []orgapi.Condition{{
		Type:               secretCopiesCondition,
		Status:             "False",
		Reason:             "SecretOfAnotherProgram",
		Message:            strings.Join(found, "; "),
		LastTransitionTime: metav1.NewTime(now),
	}}, true
}
