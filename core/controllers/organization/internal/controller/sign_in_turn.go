package controller

// sign_in_turn.go: an upgrade of the platform gives every Organization with a
// sign-in of its own a new Keycloak release. Each costs a start of Keycloak and
// one of the few places Flux has for a release, so only a few change at a time
// and the others keep what they have until it is their turn.
//
// Pattern: admission by counting. Flux's own word on each release says whether
// it is changing, so nothing is stored and a restart forgets nothing but the
// changes that Flux has not picked up yet (at most signInsAtATime more). Who
// waits is enqueued when a release settles (organization_watches.go).

import (
	"context"
	"fmt"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/openova-io/openova/core/controllers/organization/internal/gitops"
	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
)

const (
	// signInsAtATime is how many Organizations change their sign-in at once:
	// half of the releases Flux works on together (platform/flux, --concurrent=4),
	// so the Applications of everybody else go on.
	signInsAtATime = 2

	// signInPickUp is how long a change that was written counts although Flux
	// does not show it: longer than Flux takes to read an Organization's
	// repository. After it a repository that Flux does not read holds nobody up.
	signInPickUp = 15 * time.Minute

	ownSignInConditionType = "OwnSignInReady"
	reasonSignInTurn       = "WaitsForItsTurn"
)

// signInsMu guards Reconciler.signIns.
var signInsMu sync.Mutex

// signInChange is a change this process wrote and Flux has not shown yet: the
// form that was written, and when it first was.
type signInChange struct {
	form string
	at   time.Time
}

// ownSignIn judges the sign-in of one Organization: the condition its status
// carries, and whether its new release waits (wait) because others change now.
// An Organization that is being made never waits.
func (r *Reconciler) ownSignIn(ctx context.Context, org *orgapi.Organization, form string) (cond orgapi.Condition, wait bool, err error) {
	// Held over the read as well: what Flux shows and what is written are one picture.
	signInsMu.Lock()
	defer signInsMu.Unlock()
	var list unstructured.UnstructuredList
	list.SetGroupVersionKind(helmReleaseGVK.GroupVersion().WithKind(helmReleaseGVK.Kind + "List"))
	if err := r.List(ctx, &list); err != nil {
		return orgapi.Condition{}, false, fmt.Errorf("read the sign-ins of the Organizations: %w", err)
	}
	now := time.Now()
	if r.Now != nil {
		now = r.Now()
	}
	slug := org.Spec.Slug
	if r.signIns == nil {
		r.signIns = map[string]signInChange{}
	}
	var own *unstructured.Unstructured
	changing := map[string]bool{}
	for i := range list.Items {
		hr := &list.Items[i]
		if !isOrgKeycloak(hr) {
			continue
		}
		ns := hr.GetNamespace()
		if ns == slug {
			own = hr
		}
		if hr.GetAnnotations()[gitops.OrgSignInFormAnnotation] == form {
			delete(r.signIns, ns) // Flux has it: the release speaks for itself
		}
		if signInChanging(hr) {
			changing[ns] = true
		}
	}
	for s, c := range r.signIns {
		if now.Sub(c.at) < signInPickUp {
			changing[s] = true
		}
	}
	mine := changing[slug]
	delete(changing, slug)

	current := own != nil && own.GetAnnotations()[gitops.OrgSignInFormAnnotation] == form
	stands := own != nil || org.Status.VCluster.Phase == "Ready"
	if !current && !mine && stands && len(changing) >= signInsAtATime {
		msg := fmt.Sprintf("The sign-in of this Organization changes when that of others is done: %d change now, and no more than %d at a time. ", len(changing), signInsAtATime)
		if own == nil {
			msg += "It is installed then."
		} else {
			msg += "It works as before until then."
		}
		return statusCondition(ownSignInConditionType, reasonSignInTurn, msg), true, nil
	}
	// The first write counts, not the last pass: a repository that Flux does not
	// read would otherwise keep its place for good.
	if !current && r.signIns[slug].form != form {
		r.signIns[slug] = signInChange{form: form, at: now}
	}
	return ownSignInCondition(own), false, nil
}

// signInChanging reports whether Flux works on the release: it has not judged
// what the release asks for, or says neither yes nor no. A release that failed
// says so and is tried again; it holds nobody else up. A release that is
// suspended or on its way out does not change.
func signInChanging(hr *unstructured.Unstructured) bool {
	if suspended, _, _ := unstructured.NestedBool(hr.Object, "spec", "suspend"); suspended || hr.GetDeletionTimestamp() != nil {
		return false
	}
	ready := helmReleaseReadyCondition(hr)
	return ready == nil || ready.observed < hr.GetGeneration() || (ready.status != "True" && ready.status != "False")
}

// ownSignInCondition says how the Organization's own sign-in is, in Flux's words
// where it failed.
func ownSignInCondition(hr *unstructured.Unstructured) orgapi.Condition {
	switch {
	case hr == nil:
		return statusCondition(ownSignInConditionType, "Installing", "The sign-in of this Organization is not installed yet.")
	case signInChanging(hr):
		return statusCondition(ownSignInConditionType, "Installing", "The sign-in of this Organization is being installed or changed.")
	}
	ready := helmReleaseReadyCondition(hr)
	if ready == nil || ready.status != "True" {
		msg := "The sign-in of this Organization is not ready. It is tried again by itself."
		if ready != nil && ready.message != "" {
			msg += " It reports: " + ready.message
		}
		return statusCondition(ownSignInConditionType, "NotReady", msg)
	}
	cond := statusCondition(ownSignInConditionType, "Ready", "The sign-in of this Organization is ready.")
	cond.Status = "True"
	return cond
}

// waitsForSignInTurn reports whether the Organization's status says that its
// sign-in waits for those of others.
func waitsForSignInTurn(org *orgapi.Organization) bool {
	for _, c := range org.Status.Conditions {
		if c.Type == ownSignInConditionType {
			return c.Reason == reasonSignInTurn
		}
	}
	return false
}

// organizationsWaitingForTurn is every Organization whose sign-in waits for a
// place, when obj, the release of the Organization slug, has settled or gone and
// so given one back.
func (r *Reconciler) organizationsWaitingForTurn(ctx context.Context, slug string, obj client.Object) []reconcile.Request {
	if hr, ok := obj.(*unstructured.Unstructured); ok && hr.GetDeletionTimestamp() == nil && signInChanging(hr) {
		return nil
	}
	var orgs orgapi.OrganizationList
	if err := r.List(ctx, &orgs); err != nil {
		r.Log.Error(err, "list the Organizations whose sign-in waits for the one of "+slug)
		return nil
	}
	var out []reconcile.Request
	for i := range orgs.Items {
		if orgs.Items[i].Spec.Slug != slug && waitsForSignInTurn(&orgs.Items[i]) {
			out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Name: orgs.Items[i].Name}})
		}
	}
	return out
}
