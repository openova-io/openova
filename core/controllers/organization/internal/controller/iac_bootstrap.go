// iac_bootstrap.go — organization-controller hook that runs the per-Org
// Gitea Org + robot bootstrap (G117.3 / W2.C3). Since ADR-0021 (CTL-250)
// it creates no `iac` repository; status.iacBootstrap.repoURL stays empty.
//
// The controller's Reconcile loop calls reconcileIacBootstrap immediately
// after the Gitea Org + repo ensure steps and before the vCluster manifest
// render. The hook is idempotent: every step in the iacbootstrap.Bootstrap
// orchestrator is a find-or-create, so a steady-state Organization CR
// produces zero Gitea writes.
//
// Failure semantics:
//
//   - Hard failure (Gitea unreachable, robot or token rejected) ->
//     Reconcile returns a 30s requeue with the IacBootstrap status
//     phase=Failed and the lastError populated. The Organization's
//     Ready=True condition is NOT downgraded — vCluster + Keycloak
//     reconciliation already completed.
//
//   - Soft failure (bootstrap orchestrator declines to mint a fresh
//     token because the store already holds one) -> handled silently
//     inside iacbootstrap.Bootstrap; the hook returns Ready with
//     AlreadyBootstrapped=true and the Reconcile loop continues.
//
// Finalizer semantics: the controller adds the
// `orgs.openova.io/iac-bootstrap` finalizer on first observation and
// runs iacbootstrap.Teardown when the Organization is being deleted.
// The finalizer is removed last so an interrupted teardown can resume
// on the next reconcile. A failed teardown is written to the status
// and tried again with a wait that doubles (teardownIacBootstrap).

package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/openova-io/openova/core/controllers/organization/internal/iacbootstrap"
	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
)

// IacBootstrapFinalizer is the K8s finalizer added to every Organization
// CR so iacbootstrap.Teardown runs before the CR tombstones. Per the
// finalizer-naming convention (`<domain>/<purpose>`) it is scoped to
// the orgs.openova.io API group.
const IacBootstrapFinalizer = "orgs.openova.io/iac-bootstrap"

// IacBootstrapTokenStore is the controller-facing token-store interface.
// Production wires iacbootstrap.OpenBaoStore; tests inject a stub.
type IacBootstrapTokenStore interface {
	HasToken(ctx context.Context, org string) (bool, error)
	PutToken(ctx context.Context, org, plaintext string) error
	DeleteToken(ctx context.Context, org string) error
}

// reconcileIacBootstrap runs iacbootstrap.Bootstrap and projects the
// result back onto Organization.status.iacBootstrap. Returns the
// updated status sub-struct so the caller can decide whether to bump
// the Ready condition.
//
// `iacStore` must be non-nil — the controller's main wires
// iacbootstrap.NewOpenBaoStore. The function is split into a helper so
// the existing organization_controller.go file remains under the
// cognitive-load threshold; the bootstrap pipeline grows here.
func (r *Reconciler) reconcileIacBootstrap(ctx context.Context, org *orgapi.Organization) orgapi.IacBootstrapStatus {
	if r.IacBootstrapGitea == nil || r.IacBootstrapTokens == nil {
		// Bootstrap dependencies not wired (e.g. unit-test path that
		// only exercises the Keycloak/Gitea-org code). Surface a
		// "Disabled" state so the operator console can render a clear
		// "feature not wired" badge rather than appearing to hang on
		// Pending.
		return orgapi.IacBootstrapStatus{
			State:     "Disabled",
			LastError: "iacbootstrap dependencies not wired in this controller deployment",
		}
	}

	in := iacbootstrap.Input{
		Slug:          org.Spec.Slug,
		DisplayName:   org.Spec.DisplayName,
		SovereignFQDN: org.Spec.SovereignRef,
	}

	result, err := iacbootstrap.Bootstrap(ctx, r.IacBootstrapGitea, r.IacBootstrapTokens, in)
	if err != nil {
		// Failure: keep any prior robot name on the CR but flip
		// state=Failed + populate lastError.
		prior := org.Status.IacBootstrap
		return orgapi.IacBootstrapStatus{
			State:         "Failed",
			RobotUsername: prior.RobotUsername,
			LastError:     truncate(err.Error(), 1024),
		}
	}
	return orgapi.IacBootstrapStatus{
		State:         "Ready",
		RobotUsername: result.RobotUsername,
	}
}

// The wait after a failed teardown of the robot: 30 seconds after the
// first failed try, doubling after each further one, at most 10 minutes.
const (
	teardownFirstWait = 30 * time.Second
	teardownMaxWait   = 10 * time.Minute
)

// teardownWait is the wait after the tries-th failed try of a teardown.
func teardownWait(tries int) time.Duration {
	d := teardownFirstWait
	for i := 1; i < tries && d < teardownMaxWait; i++ {
		d *= 2
	}
	return min(d, teardownMaxWait)
}

// teardownIacBootstrap runs iacbootstrap.Teardown when the Organization
// is being deleted. Returns an error that the finalizer flow can
// inspect — non-nil means the controller-runtime requeue, nil means
// the finalizer can be removed.
//
// A failed try (OpenBao refused the login, Gitea or OpenBao failed) is
// written to the status: status.iacBootstrap counts the failed tries
// and names the time of the next one, and the condition
// IacRepoBootstrapped says False with reason TeardownLoginRefused or
// TeardownFailed and the error. Until that time every call returns an
// error at once, without a call to Gitea or OpenBao, so the finalizer
// stays and the tries back off (30 s, doubling, at most 10 min) however
// often the Organization is reconciled, and the deletion branch requeues
// at that time (iacTeardownRequeue). The finalizer comes off only after a
// Teardown that returned nil, so the stored token is never left behind.
func (r *Reconciler) teardownIacBootstrap(ctx context.Context, org *orgapi.Organization) error {
	if r.IacBootstrapGitea == nil || r.IacBootstrapTokens == nil {
		// Same as the up-flow: nothing to undo if nothing was wired.
		return nil
	}
	if org.Spec.Slug == "" {
		// Defensive — Reconcile already enforces metadata.name = slug;
		// this is the belt-and-braces guard so a malformed CR doesn't
		// trip the Teardown's slug-empty error path.
		return fmt.Errorf("teardownIacBootstrap: spec.slug is empty on %q", org.Name)
	}
	robot := org.Spec.Slug + iacbootstrap.RobotUserSuffix
	now := time.Now()
	if r.Now != nil {
		now = r.Now()
	}
	prior := org.Status.IacBootstrap
	if next, perr := time.Parse(time.RFC3339, prior.NextTeardownTry); perr == nil && prior.TeardownTries > 0 && now.Before(next) {
		return fmt.Errorf("teardownIacBootstrap: the teardown of %s failed %d times, the next try is at %s: %s",
			robot, prior.TeardownTries, prior.NextTeardownTry, prior.LastError)
	}
	err := iacbootstrap.Teardown(ctx, r.IacBootstrapGitea, r.IacBootstrapTokens, org.Spec.Slug)
	if err == nil {
		return nil
	}
	tries := prior.TeardownTries + 1
	next := now.Add(teardownWait(tries)).UTC().Truncate(time.Second).Format(time.RFC3339)
	reason := "TeardownFailed"
	if errors.Is(err, iacbootstrap.ErrLoginRefused) {
		reason = "TeardownLoginRefused"
	}
	var desired orgapi.OrganizationStatus
	org.Status.DeepCopyInto(&desired)
	desired.IacBootstrap = orgapi.IacBootstrapStatus{
		State:           "Failed",
		RobotUsername:   robot,
		LastError:       truncate(err.Error(), 1024),
		TeardownTries:   tries,
		NextTeardownTry: next,
	}
	desired.Conditions = withIacBootstrapCondition(desired.Conditions, orgapi.Condition{
		Type:   "IacRepoBootstrapped",
		Status: "False",
		Reason: reason,
		Message: fmt.Sprintf("the teardown of %s failed %d times, the next try is at %s: %s",
			robot, tries, next, truncate(err.Error(), 1024)),
		LastTransitionTime: metav1.NewTime(now),
	})
	if serr := r.patchStatus(ctx, org, desired); serr != nil {
		// The time of the next try in org.Status is an earlier one, already
		// past: drop it, so that iacTeardownRequeue waits 30 s, not 1 s.
		org.Status.IacBootstrap.NextTeardownTry = ""
		return fmt.Errorf("%w (the status was not written: %v)", err, serr)
	}
	org.Status = desired
	return err
}

// iacTeardownRequeue is the requeue of the deletion branch after
// teardownIacBootstrap returned an error: the time left until the next
// try that status.iacBootstrap names, at least one second; 30 seconds
// when the status names none (it could not be written).
func (r *Reconciler) iacTeardownRequeue(org *orgapi.Organization) time.Duration {
	next, err := time.Parse(time.RFC3339, org.Status.IacBootstrap.NextTeardownTry)
	if err != nil || org.Status.IacBootstrap.TeardownTries == 0 {
		return teardownFirstWait
	}
	now := time.Now()
	if r.Now != nil {
		now = r.Now()
	}
	return max(next.Sub(now), time.Second)
}

// withIacBootstrapCondition returns conds with the condition of c's type
// replaced by c, or with c appended when there is none.
func withIacBootstrapCondition(conds []orgapi.Condition, c orgapi.Condition) []orgapi.Condition {
	out := make([]orgapi.Condition, 0, len(conds)+1)
	found := false
	for _, x := range conds {
		if x.Type == c.Type {
			x, found = c, true
		}
		out = append(out, x)
	}
	if !found {
		out = append(out, c)
	}
	return out
}

// ensureIacBootstrapFinalizer adds the finalizer if missing.
// Returns true when the controller's caller should patch the CR so
// subsequent code uses the updated copy.
func ensureIacBootstrapFinalizer(org *orgapi.Organization) bool {
	for _, f := range org.Finalizers {
		if f == IacBootstrapFinalizer {
			return false
		}
	}
	org.Finalizers = append(org.Finalizers, IacBootstrapFinalizer)
	return true
}

// removeIacBootstrapFinalizer drops the finalizer. Returns true when
// the caller should patch the CR.
func removeIacBootstrapFinalizer(org *orgapi.Organization) bool {
	keep := org.Finalizers[:0]
	removed := false
	for _, f := range org.Finalizers {
		if f == IacBootstrapFinalizer {
			removed = true
			continue
		}
		keep = append(keep, f)
	}
	org.Finalizers = keep
	return removed
}

// truncate trims s to n runes (NOT bytes) so a long URL doesn't
// silently bust the etcd CR-size cap. The K8s convention is to encode
// status messages as UTF-8; truncating by rune is the correct primitive.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-3]) + "..."
}

// containsFinalizer reports whether the named finalizer is present in
// the supplied slice. Pulled out so both reconcile and finalizer tests
// can share the predicate.
func containsFinalizer(finalizers []string, name string) bool {
	for _, f := range finalizers {
		if f == name {
			return true
		}
	}
	return false
}

// iacBootstrapCondition renders the per-CR Condition for the IaC
// bootstrap pipeline. The condition's Type is `IacRepoBootstrapped`;
// Status mirrors the bootstrap state machine. Surfacing it as a
// Condition (alongside Ready / IdentityProviderConfigured) lets the
// access-matrix UI render a status column without conditional logic
// against the iacBootstrap sub-status struct.
func iacBootstrapCondition(s orgapi.IacBootstrapStatus) orgapi.Condition {
	now := metav1.NewTime(time.Now())
	switch s.State {
	case "Ready":
		return orgapi.Condition{
			Type:               "IacRepoBootstrapped",
			Status:             "True",
			Reason:             "BootstrapDone",
			Message:            "per-Org Gitea Org and robot " + s.RobotUsername + " bootstrapped",
			LastTransitionTime: now,
		}
	case "Failed":
		return orgapi.Condition{
			Type:               "IacRepoBootstrapped",
			Status:             "False",
			Reason:             "BootstrapFailed",
			Message:            s.LastError,
			LastTransitionTime: now,
		}
	case "Disabled":
		return orgapi.Condition{
			Type:               "IacRepoBootstrapped",
			Status:             "False",
			Reason:             "BootstrapDisabled",
			Message:            "iacbootstrap dependencies not wired",
			LastTransitionTime: now,
		}
	default:
		return orgapi.Condition{
			Type:               "IacRepoBootstrapped",
			Status:             "Unknown",
			Reason:             "BootstrapPending",
			Message:            "iac-bootstrap state " + s.State,
			LastTransitionTime: now,
		}
	}
}
