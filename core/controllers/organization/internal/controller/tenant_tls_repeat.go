// tenant_tls_repeat.go — a failed issuance of an Organization's certificate is
// asked for again within minutes (NET-632).
//
// The certificate authority (Let's Encrypt) answers reads from replicas that lag
// its own writes by seconds. An ACME client that reads what it has just created
// can get `404 urn:ietf:params:acme:error:malformed`, most often at the last
// step: the order is finalized, the certificate is issued, and its download
// answers "Certificate not found". cert-manager takes every 4xx as final: the
// Order is errored, the issuance has failed, and the next one starts after a
// pause of one hour that doubles with every failure. No release up to v1.22.0
// repairs it (cert-manager issue 8939, open), and until the certificate is there
// the Organization's listener resets every connection.
//
// The TLS step therefore asks again: it sets the condition Issuing=True on the
// Certificate's status, exactly what `cmctl renew` writes, and cert-manager
// starts a new issuance at once. Nothing is deleted.
//
// It is bounded by the authority's limit of five certificates for the same names
// in seven days, because a failure at the last step has used one of them: three
// repeats, so four certificates, and the fifth is left to cert-manager's own
// next try. The count and the time are cert-manager's own (failedIssuanceAttempts
// and lastFailureTime of the Certificate's status, both cleared by a success), so
// a restart of this controller neither forgets nor repeats a try. Only the 404 is
// asked for again: a refusal, a rate limit or a failed DNS proof is not, and
// neither is a renewal while the certificate still serves.

package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
)

// tlsReasonNotDelivered is TLSReady=False after an issuance that failed on the
// authority's 404.
const tlsReasonNotDelivered = "CertificateNotDelivered"

// tlsNotFoundAnswer is the authority's answer for an object its replica does
// not hold yet, as cert-manager carries it from the Order to the Certificate.
const tlsNotFoundAnswer = ": 404 urn:ietf:params:acme:error:malformed"

// tlsRepeatAfter is the pause before each repeat, counted from the failure
// before it. Its length is the bound on the repeats.
var tlsRepeatAfter = []time.Duration{time.Minute, 3 * time.Minute, 10 * time.Minute}

// notDelivered reports a Certificate that does not serve and whose last issuance
// failed because the authority did not find what it had just created.
func (s certificateState) notDelivered() bool {
	return (s.Ready == nil || s.Ready.Status != "True") && s.issuanceFailed() &&
		strings.Contains(s.Issuing.Message, tlsNotFoundAnswer)
}

// repeatFailedIssuance asks cert-manager for the Organization's certificate again
// when the TLS step found its issuance failed on the authority's 404 and the
// pause since that failure is over. It returns the condition with what happens
// next in its message, and the time until the next look is due (0: the
// Certificate watch or cert-manager brings the next change). The message names no
// moment that changes from pass to pass, so an unchanged state writes no status.
func (r *Reconciler) repeatFailedIssuance(ctx context.Context, org *orgapi.Organization, cond orgapi.Condition) (orgapi.Condition, time.Duration) {
	names, ok := orgConsoleTLSNamesForOrg(org)
	if !ok || cond.Reason != tlsReasonNotDelivered {
		return cond, 0
	}
	failure := cond.Message
	tries := len(tlsRepeatAfter) + 1

	cert := &unstructured.Unstructured{}
	cert.SetGroupVersionKind(certificateGVK)
	if err := r.Get(ctx, client.ObjectKey{Namespace: r.consoleTLSCertNamespace(), Name: names.CertName}, cert); err != nil {
		r.Log.Error(err, "TLS step: the failed issuance was not read (requeue)", "organization", org.Name)
		return cond, tlsRepeatAfter[0]
	}
	if !readCertificateState(cert).notDelivered() {
		// It changed since the step read it; the watch brings the pass.
		return cond, 0
	}
	// cert-manager writes both with every failure. Without them nothing bounds
	// the repeats, so none is made.
	failures, counted, countErr := unstructured.NestedInt64(cert.Object, "status", "failedIssuanceAttempts")
	text, _, _ := unstructured.NestedString(cert.Object, "status", "lastFailureTime")
	failedAt, timeErr := time.Parse(time.RFC3339, text)
	if !counted || countErr != nil || timeErr != nil || failures < 1 {
		cond.Message = failure + "; its status counts no failure, so cert-manager asks again after its own back-off"
		return cond, 0
	}
	if failures >= int64(tries) {
		cond.Message = fmt.Sprintf("%s; %d tries failed, and cert-manager asks again after its own back-off: each try can use one of the five certificates the authority issues for the same names in 7 days", failure, failures)
		return cond, 0
	}

	now := time.Now()
	if r.Now != nil {
		now = r.Now()
	}
	pause := tlsRepeatAfter[failures-1]
	if wait := failedAt.Add(pause).Sub(now); wait > 0 {
		cond.Message = fmt.Sprintf("%s; try %d of %d follows %s after the failure", failure, failures+1, tries, pause)
		return cond, min(wait, pause)
	}
	if err := r.Status().Update(ctx, withIssuingRequested(cert, now)); err != nil {
		// A conflict is cert-manager writing the same status: the next pass
		// reads what it wrote.
		r.Log.Error(err, "TLS step: the failed issuance was not asked for again (requeue)", "organization", org.Name)
		cond.Message = failure + "; it could not be asked for again; retried, the error is in the controller's log"
		return cond, tlsRepeatAfter[0]
	}
	r.Log.Info("TLS step: the failed issuance is asked for again", "organization", org.Name, "certificate", cert.GetName(), "failures", failures)
	cond.Message = fmt.Sprintf("%s; try %d of %d is asked for", failure, failures+1, tries)
	return cond, 0
}

// withIssuingRequested is a copy of cert whose condition Issuing is True with the
// reason ManuallyTriggered, as `cmctl renew` writes it; every other condition and
// field of the status is kept.
func withIssuingRequested(cert *unstructured.Unstructured, now time.Time) *unstructured.Unstructured {
	out := cert.DeepCopy()
	conds, _, _ := unstructured.NestedSlice(out.Object, "status", "conditions")
	issuing := map[string]any{
		"type":               "Issuing",
		"status":             "True",
		"reason":             "ManuallyTriggered",
		"message":            "Certificate re-issuance triggered by the organization-controller after the certificate authority answered 404",
		"lastTransitionTime": metav1.NewTime(now).UTC().Format(time.RFC3339),
		"observedGeneration": out.GetGeneration(),
	}
	kept := make([]any, 0, len(conds)+1)
	for _, c := range conds {
		if m, ok := c.(map[string]any); ok && m["type"] == "Issuing" {
			continue
		}
		kept = append(kept, c)
	}
	// The status was read with its conditions, so it is a map.
	_ = unstructured.SetNestedSlice(out.Object, append(kept, issuing), "status", "conditions")
	return out
}

// requeueWithin returns res with a requeue no later than in; 0 leaves res as it
// is.
func requeueWithin(res ctrl.Result, in time.Duration) ctrl.Result {
	if in > 0 && (res.RequeueAfter == 0 || res.RequeueAfter > in) {
		res.RequeueAfter = in
	}
	return res
}
