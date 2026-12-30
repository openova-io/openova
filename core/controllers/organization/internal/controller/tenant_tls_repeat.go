// tenant_tls_repeat.go — a failed issuance of an Organization's certificate is
// asked for again within minutes (NET-632).
//
// The certificate authority (Let's Encrypt) answers reads from replicas that lag
// its own writes by seconds. An ACME client that uses what it has just created
// can get `404 urn:ietf:params:acme:error:malformed`: "No such challenge", "No
// order for ID", or "Certificate not found" for a certificate that is issued.
// cert-manager takes every 4xx as final: the Order is errored, the issuance has
// failed, and the next one starts after a pause of one hour that doubles with
// every failure. No release up to v1.22.0 repairs it (cert-manager issue 8939,
// open), and until the certificate is there the Organization's listener resets
// every connection.
//
// The TLS step therefore asks again: it sets the condition Issuing=True on the
// Certificate's status, exactly what `cmctl renew` writes, and cert-manager
// starts a new issuance at once. That is a new Order, never the failed one:
// cert-manager v1.16.5 deletes the CertificateRequest that failed before the
// condition's lastTransitionTime (requestmanager_controller.go,
// deleteCurrentFailedRequests), its Order goes with it, an Order of another
// request is not used (certificaterequests/acme/acme.go, Sign), and nothing is
// done with an Order in a failed state (acmeorders/sync.go, Sync). The new Order
// can carry the name of the old one: the name is computed from the request.
//
// Whatever the failure said, it is asked for again: its words differ with the
// step that failed. Only a certificate that still serves, or that has expired
// after weeks of failed renewals, is left to cert-manager.
//
// How often depends on what the failure can have cost, because every failure also
// doubles cert-manager's own pause, up to 32 hours:
//
//   - No certificate: the order was not made, or its proof failed. This is also
//     the slow fault of a new installation, whose delegation or DNS service comes
//     up late. Asked for again after 1, 15 and 44 minutes, so once more at the full
//     hour, where cert-manager would ask by itself; then every hour for a day,
//     then every 6 hours, as long as it fails: 26 orders in the first 24 hours
//     and 51 in 7 days. One failed order can cost two failed proofs (the wildcard
//     and the zone are one identifier), and the authority allows five an hour: so
//     no third try within the first minutes.
//   - Perhaps a certificate: every other failure, above all one at the last step.
//     The authority issues five for the same names in seven days and fifty for a
//     registered domain. Asked for again twice, after 1 and 3 minutes, and then
//     left to cert-manager's own back-off. An annotation on the Certificate counts
//     these, because cert-manager's count holds both kinds.
//   - A refusal under the authority's rate limit used nothing and is not cured by
//     a quick repeat. Asked for again after 6 hours, because after some failures
//     cert-manager's own pause is longer than the limit lasts; but never for a
//     name that has spent its tries of the second kind: its certificates of the
//     week can be used up, and what the limit gives back would be lost too.
//
// The count and the time of the failures are cert-manager's own
// (failedIssuanceAttempts and lastFailureTime of the Certificate's status, both
// cleared by a success). Nothing is kept in memory, so a restart of this
// controller neither forgets nor repeats a try.
//
// An Order can also hang without failing: a Challenge failed, the authority's
// order was still pending, and cert-manager v1.16.5 does not look at it again
// (acmeorders/sync.go, anyChallengesFailed). failHungOrder ends such a request.

package controller

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
)

// The pauses before the repeats, counted from the failure before each. After the
// last of tlsRepeatAfterFree follow tlsRepeatHourly pauses of an hour, then
// pauses of tlsRepeatLater.
var (
	tlsRepeatAfterFree   = []time.Duration{time.Minute, 15 * time.Minute, 44 * time.Minute}
	tlsRepeatAfterCostly = []time.Duration{time.Minute, 3 * time.Minute}
)

const (
	tlsRepeatHourly = 24
	tlsRepeatLater  = 6 * time.Hour

	// tlsCostlyAnnotation holds "<lastFailureTime> <n>": the last failure that can
	// have used a certificate, and how many there were since the last success.
	tlsCostlyAnnotation = "openova.io/certificate-lost-failures"

	// tlsHungAfter is how old a request must be before its pending Order is judged.
	tlsHungAfter   = 5 * time.Minute
	tlsHungMessage = "a challenge of the order failed and the order stayed pending"
)

// tlsFreeFailures are the words of the failures that cannot have used a
// certificate. "Failed to retrieve Order resource" is not one of them:
// cert-manager writes it before and after the last step.
var tlsFreeFailures = []string{"Failed to create Order: ", "Failed to fetch authorization: ", `order is in "invalid" state`, tlsHungMessage}

var (
	certificateRequestGVK = schema.GroupVersionKind{Group: "cert-manager.io", Version: "v1", Kind: "CertificateRequest"}
	acmeOrderListGVK      = schema.GroupVersionKind{Group: "acme.cert-manager.io", Version: "v1", Kind: "OrderList"}
	acmeChallengeListGVK  = schema.GroupVersionKind{Group: "acme.cert-manager.io", Version: "v1", Kind: "ChallengeList"}
)

// now is the controller's clock.
func (r *Reconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// serves reports a Certificate whose Secret holds a certificate the hosts can be
// served with: Ready, or not Ready only because another issuer issued it.
// cert-manager gives that reason after it has checked the Secret, its data and
// its key pair, so only the expiry is left to look at.
func (s certificateState) serves(now time.Time) bool {
	if s.Ready == nil || s.Ready.Status == "True" {
		return s.Ready != nil
	}
	until, err := time.Parse(time.RFC3339, s.NotAfter)
	return s.Ready.Reason == "IncorrectIssuer" && err == nil && until.After(now)
}

// failure is a fixed sentence for the last failed issuance; the error itself
// stays on the Certificate.
func (s certificateState) failure() string {
	if strings.Contains(s.Issuing.Message, ": 404 ") {
		return "the certificate authority did not find what it had just made (404)"
	}
	return "the issuance failed"
}

// costly reports a last failure that can have used a certificate.
func (s certificateState) costly() bool {
	return !slices.ContainsFunc(tlsFreeFailures, func(words string) bool { return strings.Contains(s.Issuing.Message, words) })
}

// repeatPause is the pause after the n-th failure, and false when no repeat
// follows it. For a costly failure n counts only the costly ones.
func repeatPause(costly bool, n int64) (time.Duration, bool) {
	quick := tlsRepeatAfterFree
	if costly {
		quick = tlsRepeatAfterCostly
	}
	switch {
	case n <= int64(len(quick)):
		return quick[n-1], true
	case costly:
		return 0, false
	case n <= int64(len(quick)+tlsRepeatHourly):
		return time.Hour, true
	}
	return tlsRepeatLater, true
}

// repeatFailedIssuance asks cert-manager for the Organization's certificate again
// when the TLS step found its issuance failed (IssuanceRefused, RateLimited) and the pause
// since that failure is over. It returns the condition with what happens
// next in its message, and the time until the next look is due (0: the
// Certificate watch or cert-manager brings the next change). A running
// issuance is only looked at for a hung order. The message names no
// moment that changes from pass to pass, so an unchanged state writes no status.
func (r *Reconciler) repeatFailedIssuance(ctx context.Context, org *orgapi.Organization, cond orgapi.Condition) (orgapi.Condition, time.Duration) {
	names, ok := orgConsoleTLSNamesForOrg(org)
	if !ok || (cond.Reason != tlsReasonRefused && cond.Reason != tlsReasonRateLimited && cond.Reason != tlsReasonIssuing) {
		return cond, 0
	}
	now, soon := r.now(), tlsRepeatAfterFree[0]
	cert := &unstructured.Unstructured{}
	cert.SetGroupVersionKind(certificateGVK)
	if err := r.Get(ctx, client.ObjectKey{Namespace: r.consoleTLSCertNamespace(), Name: names.CertName}, cert); err != nil {
		r.Log.Error(err, "TLS step: the failed issuance was not read (requeue)", "organization", org.Name)
		return cond, soon
	}
	if cond.Reason == tlsReasonIssuing {
		if err := r.failHungOrder(ctx, cert, now); err != nil {
			r.Log.Error(err, "TLS step: the running order was not read or ended (requeue)", "organization", org.Name)
		}
		return cond, tlsHungAfter
	}
	st := readCertificateState(cert)
	if !st.issuanceFailed() || st.serves(now) {
		// It changed since the step read it; the watch brings the pass.
		return cond, 0
	}
	failure := cond.Message
	// cert-manager writes both with every failure. Without them nothing bounds
	// the repeats, so none is made.
	failures, counted, countErr := unstructured.NestedInt64(cert.Object, "status", "failedIssuanceAttempts")
	text, _, _ := unstructured.NestedString(cert.Object, "status", "lastFailureTime")
	failedAt, timeErr := time.Parse(time.RFC3339, text)
	if !counted || countErr != nil || timeErr != nil || failures < 1 {
		cond.Message = failure + "; its status counts no failure, so cert-manager asks again after its own back-off"
		return cond, 0
	}
	n, limited := failures, st.rateLimited()
	if _, lost := costlyFailures(cert); limited && lost > int64(len(tlsRepeatAfterCostly)) {
		return cond, 0
	}
	if !limited && st.costly() {
		var err error
		if n, err = r.countCostly(ctx, cert, failures, text); err != nil {
			r.Log.Error(err, "TLS step: the failed issuance was not counted (requeue)", "organization", org.Name)
			cond.Message = failure + "; it could not be counted; retried, the error is in the controller's log"
			return cond, soon
		}
	}
	pause, again := repeatPause(st.costly(), n)
	if limited {
		pause, again = tlsRepeatLater, true
	}
	if !again {
		cond.Message = fmt.Sprintf("%s; %d tries can each have used one of the five certificates the authority issues for the same names in 7 days, so cert-manager asks again after its own back-off", failure, n)
		return cond, 0
	}
	if wait := failedAt.Add(pause).Sub(now); wait > 0 {
		cond.Message = fmt.Sprintf("%s; try %d follows %s after the failure", failure, failures+1, pause)
		return cond, min(wait, pause)
	}
	if err := r.Status().Update(ctx, withIssuingRequested(cert, now)); err != nil {
		// A conflict is cert-manager writing the same status: the next pass
		// reads what it wrote.
		r.Log.Error(err, "TLS step: the failed issuance was not asked for again (requeue)", "organization", org.Name)
		cond.Message = failure + "; it could not be asked for again; retried, the error is in the controller's log"
		return cond, soon
	}
	r.Log.Info("TLS step: the failed issuance is asked for again", "organization", org.Name, "certificate", cert.GetName(), "failures", failures)
	cond.Message = fmt.Sprintf("%s; try %d is asked for", failure, failures+1)
	return cond, 0
}

// costlyFailures reads the annotation: the time of the last failure that can have
// used a certificate and their count, 0 without one.
func costlyFailures(cert *unstructured.Unstructured) (string, int64) {
	last, count, _ := strings.Cut(cert.GetAnnotations()[tlsCostlyAnnotation], " ")
	n, err := strconv.ParseInt(count, 10, 64)
	if err != nil {
		return "", 0
	}
	return last, n
}

// countCostly returns how many failures since the last success can have used a
// certificate, the one at failedAt among them, and writes a new one to the
// Certificate before anything is asked for. The count starts again when the first
// failure since a success is such a one; otherwise the old count stays, which can
// only make the repeats fewer.
func (r *Reconciler) countCostly(ctx context.Context, cert *unstructured.Unstructured, failures int64, failedAt string) (int64, error) {
	last, n := costlyFailures(cert)
	if last == failedAt {
		return n, nil
	}
	if failures == 1 {
		n = 0
	}
	n++
	notes := cert.GetAnnotations()
	if notes == nil {
		notes = map[string]string{}
	}
	notes[tlsCostlyAnnotation] = fmt.Sprintf("%s %d", failedAt, n)
	cert.SetAnnotations(notes)
	return n, r.Update(ctx, cert)
}

// failHungOrder marks the running CertificateRequest of cert as failed when its
// Order is pending although one of its Challenges has failed: such an Order never
// goes on. cert-manager then counts the failure itself, and the bounded repeat
// follows. Deleting the request instead would start a new one uncounted.
func (r *Reconciler) failHungOrder(ctx context.Context, cert *unstructured.Unstructured, now time.Time) error {
	revision, _, _ := unstructured.NestedInt64(cert.Object, "status", "revision")
	req := &unstructured.Unstructured{}
	req.SetGroupVersionKind(certificateRequestGVK)
	err := r.Get(ctx, client.ObjectKey{Namespace: cert.GetNamespace(), Name: fmt.Sprintf("%s-%d", cert.GetName(), revision+1)}, req)
	if err != nil {
		return client.IgnoreNotFound(err)
	}
	if !metav1.IsControlledBy(req, cert) || now.Sub(req.GetCreationTimestamp().Time) < tlsHungAfter {
		return nil
	}
	orders, err := r.ownedInState(ctx, acmeOrderListGVK, req, "pending")
	if err != nil || len(orders) != 1 {
		return err
	}
	failed, err := r.ownedInState(ctx, acmeChallengeListGVK, &orders[0], "expired", "errored", "invalid")
	if err != nil || len(failed) == 0 {
		return err
	}
	at := now.UTC().Format(time.RFC3339)
	setCondition(req, map[string]any{"type": "Ready", "status": "False", "reason": "Failed", "message": tlsHungMessage, "lastTransitionTime": at})
	if err := unstructured.SetNestedField(req.Object, at, "status", "failureTime"); err != nil {
		return err
	}
	r.Log.Info("TLS step: the request of a hung order is marked as failed", "request", req.GetName())
	return r.Status().Update(ctx, req)
}

// ownedInState lists the objects of a kind that owner controls and whose
// status.state is one of states.
func (r *Reconciler) ownedInState(ctx context.Context, list schema.GroupVersionKind, owner *unstructured.Unstructured, states ...string) ([]unstructured.Unstructured, error) {
	found := &unstructured.UnstructuredList{}
	found.SetGroupVersionKind(list)
	if err := r.List(ctx, found, client.InNamespace(owner.GetNamespace())); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(found.Items, func(o unstructured.Unstructured) bool {
		state, _, _ := unstructured.NestedString(o.Object, "status", "state")
		return !metav1.IsControlledBy(&o, owner) || !slices.Contains(states, state)
	}), nil
}

// withIssuingRequested is a copy of cert whose condition Issuing is True with the
// reason ManuallyTriggered, as `cmctl renew` writes it; every other condition and
// field of the status is kept.
func withIssuingRequested(cert *unstructured.Unstructured, now time.Time) *unstructured.Unstructured {
	out := cert.DeepCopy()
	setCondition(out, map[string]any{
		"type":               "Issuing",
		"status":             "True",
		"reason":             "ManuallyTriggered",
		"message":            "Certificate re-issuance triggered by the organization-controller after a failed issuance",
		"lastTransitionTime": now.UTC().Format(time.RFC3339),
		"observedGeneration": out.GetGeneration(),
	})
	return out
}

// setCondition replaces the condition of the same type on the status of obj.
func setCondition(obj *unstructured.Unstructured, cond map[string]any) {
	conds, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	conds = slices.DeleteFunc(conds, func(c any) bool {
		m, ok := c.(map[string]any)
		return ok && m["type"] == cond["type"]
	})
	// The status was read with its conditions, so it is a map.
	_ = unstructured.SetNestedSlice(obj.Object, append(conds, cond), "status", "conditions")
}

// requeueWithin returns res with a requeue no later than in; 0 leaves res as it
// is.
func requeueWithin(res ctrl.Result, in time.Duration) ctrl.Result {
	if in > 0 && (res.RequeueAfter == 0 || res.RequeueAfter > in) {
		res.RequeueAfter = in
	}
	return res
}
