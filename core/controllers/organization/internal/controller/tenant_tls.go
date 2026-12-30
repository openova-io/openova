// tenant_tls.go — the TLS step of the organization-controller (CTL-204).
//
// The console of an Organization, and every host under it, is served on the
// console Gateway with a certificate for `*.<subdomain>.<parent>`: a cert-manager
// Certificate in the Gateway's namespace, issued by the DNS-01 ClusterIssuer,
// whose Secret the Gateway listener of the Organization names. In a Sovereign of
// more than one region the issued Secret is copied into every other region (one
// issuance per Organization, never one per region).
//
// The organization-controller is the one writer of that Certificate, of the
// copies of its Secret and of the Organization's listeners: Reconcile runs the
// TLS step once per pass, right after the identity step, and every status it
// writes carries the step's outcome as the condition TLSReady. The condition is
// read from the Certificate's own conditions, never from "the object was
// written":
//
//   - True: the Certificate's Ready condition is True, and the certificate is
//     served in every region. CertificateIssued; CertificateRenewing while
//     cert-manager renews it; RenewalRefused when the certificate authority
//     refused the renewal (the certificate still serves until it expires).
//   - False: NotServedInEveryRegion (the certificate is Ready but a copy or a
//     listener of a region is not written; retried), CertificateExpired,
//     RateLimited (the authority refused the issuance under its rate limit),
//     CertificateNotDelivered (the authority answered 404 for what it had just
//     created; asked for again within minutes, tenant_tls_repeat.go),
//     IssuanceRefused (any other refusal), IssuerNotFound (the ClusterIssuer the
//     Certificate names does not exist), CertificateIssuing (requested and not
//     yet issued) and KubernetesError (the Certificate could not be written or
//     read; retried).
//   - Unknown, NotAttempted: the Organization has no host of its own, or the
//     pass stopped before the step.
//
// Every message is fixed and names only the host and the Certificate: the text
// of an error goes to the log, so a pass that fails as the one before writes no
// status, and no error, log line or status ever carries the Secret's data. The
// Certificate watch (organization_watches.go) enqueues the Organization when the
// Certificate's readiness, its issuing outcome or its expiry changes, so the
// condition and the copies follow a renewal without a poll.
//
// When the Organization's host changes (spec.tenantPublic.subdomain or
// parentDomain), the step requests the Certificate of the new host and removes
// the objects of the old one, found by the label openova.io/organization on the
// Certificate. When the Organization is deleted, the teardown of the tenant
// networking removes the listeners, the copies, the Certificate and its Secret.
//
// catalyst-api wrote the same Certificate, copies, listeners and route from its
// console pipeline and a five-minute loop until CTL-204; both are deleted. The
// step adopts what they wrote: the names are the same, a Certificate whose spec
// is already right is never rewritten (so no second certificate is requested),
// and no Secret is ever deleted or recreated by the move.

package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
)

const (
	tlsReadyType            = "TLSReady"
	tlsReasonIssued         = "CertificateIssued"
	tlsReasonRenewing       = "CertificateRenewing"
	tlsReasonRenewalRefused = "RenewalRefused"
	tlsReasonNotServed      = "NotServedInEveryRegion"
	tlsReasonExpired        = "CertificateExpired"
	tlsReasonRateLimited    = "RateLimited"
	tlsReasonRefused        = "IssuanceRefused"
	tlsReasonNoIssuer       = "IssuerNotFound"
	tlsReasonIssuing        = "CertificateIssuing"
	tlsReasonError          = "KubernetesError"
	tlsReasonNotAttempted   = "NotAttempted"
)

// clusterIssuerGVK is the cert-manager ClusterIssuer the Certificate names.
var clusterIssuerGVK = schema.GroupVersionKind{Group: "cert-manager.io", Version: "v1", Kind: "ClusterIssuer"}

// certificateListGVK lists the Certificates of one Organization.
var certificateListGVK = schema.GroupVersionKind{Group: "cert-manager.io", Version: "v1", Kind: "CertificateList"}

func tlsCondition(status, reason, message string) orgapi.Condition {
	return orgapi.Condition{Type: tlsReadyType, Status: status, Reason: reason, Message: message,
		LastTransitionTime: metav1.NewTime(time.Now())}
}

// tlsNotReached is TLSReady on a status written before the TLS step ran.
func tlsNotReached() orgapi.Condition {
	return tlsCondition("Unknown", tlsReasonNotAttempted, "the reconcile stopped before the TLS step")
}

// certCondition is one condition of a Certificate's status.
type certCondition struct {
	Status, Reason, Message string
}

// certificateState is the part of a Certificate's status the condition reads:
// its Ready and Issuing conditions (nil when absent) and its expiry.
type certificateState struct {
	Ready, Issuing *certCondition
	NotAfter       string
}

// readCertificateState reads the Ready and Issuing conditions and
// status.notAfter of a Certificate.
func readCertificateState(cert *unstructured.Unstructured) certificateState {
	var st certificateState
	if cert == nil {
		return st
	}
	st.NotAfter, _, _ = unstructured.NestedString(cert.Object, "status", "notAfter")
	conds, _, _ := unstructured.NestedSlice(cert.Object, "status", "conditions")
	for _, ci := range conds {
		c, ok := ci.(map[string]any)
		if !ok {
			continue
		}
		cc := &certCondition{Status: fmt.Sprint(c["status"]), Reason: fmt.Sprint(c["reason"]), Message: fmt.Sprint(c["message"])}
		switch c["type"] {
		case "Ready":
			st.Ready = cc
		case "Issuing":
			st.Issuing = cc
		}
	}
	return st
}

// issuanceFailed reports a Certificate whose last issuance cert-manager gave up
// on (Issuing=False, reason Failed); it retries after its own back-off.
func (s certificateState) issuanceFailed() bool {
	return s.Issuing != nil && s.Issuing.Status == "False" && s.Issuing.Reason == "Failed"
}

// rateLimited reports a failed issuance the ACME authority refused under its
// rate limit: the error type urn:ietf:params:acme:error:rateLimited, whose
// detail reads "too many certificates ... already issued".
func (s certificateState) rateLimited() bool {
	if !s.issuanceFailed() {
		return false
	}
	m := strings.ToLower(s.Issuing.Message)
	return strings.Contains(m, "ratelimited") || strings.Contains(m, "rate limit") || strings.Contains(m, "too many certificates")
}

// The fixed sentence of the rate limit, in every message that names it.
const tlsRateLimitSentence = "the certificate authority refused it under its rate limit (at most 5 certificates for the same names in 7 days, 50 per registered domain); cert-manager asks again after its back-off"

// tlsStep is the TLS step of Reconcile: it writes the Organization's
// Certificate, the copies of its Secret and its listeners in every region, and
// returns the condition TLSReady and whether the pass must be retried. A state
// that the Certificate watch announces when it ends (issuing, refused, expired,
// renewing, the issuer missing) asks for no retry; a write that failed does.
func (r *Reconciler) tlsStep(ctx context.Context, org *orgapi.Organization) (orgapi.Condition, bool) {
	names, ok := orgConsoleTLSNamesForOrg(org)
	if !ok {
		return tlsCondition("Unknown", tlsReasonNotAttempted,
			"the Organization has no host of its own (no spec.tenantPublic.parentDomain, not an internal Organization): no certificate to request"), false
	}
	what := fmt.Sprintf("the certificate %s/%s for %s", r.consoleTLSCertNamespace(), names.CertName, names.WildcardHost)

	staleErr := r.removeStaleConsoleTLS(ctx, org, names)
	if staleErr != nil {
		r.Log.Error(staleErr, "TLS step: the objects of the Organization's former host were not all removed (requeue)", "organization", org.Name)
	}
	out := r.consoleTLS(ctx, org, names)
	if out.certErr != nil {
		r.Log.Error(out.certErr, "TLS step: the Certificate was not written (requeue)", "organization", org.Name)
		return tlsCondition("False", tlsReasonError, what+" could not be written or read; retried, the error is in the controller's log"), true
	}
	regionErr := out.regionErr()
	if regionErr != nil {
		r.Log.Error(regionErr, "TLS step: a region does not serve the certificate yet", "organization", org.Name)
	}
	// A former host not yet removed asks for a retry; it does not change what
	// the current certificate is.
	retry := regionErr != nil || staleErr != nil
	st := readCertificateState(out.cert)
	if st.Ready != nil && st.Ready.Status == "True" {
		switch {
		case regionErr != nil || out.waiting:
			return tlsCondition("False", tlsReasonNotServed, what+
				" is issued, but a copy or a listener of a region is not written: some connections to the host fail; retried, the error is in the controller's log"), true
		case st.Issuing != nil && st.Issuing.Status == "True":
			return tlsCondition("True", tlsReasonRenewing, what+" is valid and cert-manager is renewing it"), retry
		case st.rateLimited():
			return tlsCondition("True", tlsReasonRenewalRefused, what+" is valid until "+st.NotAfter+"; its renewal failed: "+tlsRateLimitSentence), retry
		case st.issuanceFailed():
			return tlsCondition("True", tlsReasonRenewalRefused, what+" is valid until "+st.NotAfter+
				"; its renewal was refused; cert-manager asks again after its back-off, the refusal is on the Certificate"), retry
		}
		return tlsCondition("True", tlsReasonIssued, what+" is issued and served in every region"), retry
	}
	switch {
	case st.notDelivered():
		// Reconcile asks for it again (repeatFailedIssuance).
		return tlsCondition("False", tlsReasonNotDelivered, what+
			" is not issued: the certificate authority did not find what it had just created (404)"), retry
	case st.Ready != nil && st.Ready.Reason == "Expired":
		return tlsCondition("False", tlsReasonExpired, what+" has expired; cert-manager renews it"), retry
	case st.rateLimited():
		return tlsCondition("False", tlsReasonRateLimited, what+" is not issued: "+tlsRateLimitSentence), retry
	case st.issuanceFailed():
		return tlsCondition("False", tlsReasonRefused, what+
			" is not issued: the issuance was refused; cert-manager asks again after its back-off, the refusal is on the Certificate"), retry
	}
	issuer := &unstructured.Unstructured{}
	issuer.SetGroupVersionKind(clusterIssuerGVK)
	switch err := r.Get(ctx, client.ObjectKey{Name: r.consoleTLSClusterIssuer()}, issuer); {
	case apierrors.IsNotFound(err):
		return tlsCondition("False", tlsReasonNoIssuer, what+" is not issued: its ClusterIssuer "+r.consoleTLSClusterIssuer()+" does not exist"), retry
	case err != nil:
		r.Log.Error(err, "TLS step: the ClusterIssuer was not read (requeue)", "organization", org.Name)
		return tlsCondition("False", tlsReasonError, what+" is not issued and its ClusterIssuer could not be read; retried, the error is in the controller's log"), true
	}
	return tlsCondition("False", tlsReasonIssuing, what+" is requested and not yet issued"), retry
}

// removeStaleConsoleTLS removes the console objects of the Organization's
// former host: every Certificate labelled with the Organization whose name is
// not the Certificate of its current host. The labels of that Certificate name
// the former host; its listeners are removed only when their names differ from
// the current ones (the same names are rewritten in place by the listener
// write), then its copies, its route, the Certificate and its Secret.
func (r *Reconciler) removeStaleConsoleTLS(ctx context.Context, org *orgapi.Organization, current orgConsoleTLSNames) error {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(certificateListGVK)
	if err := r.List(ctx, list, client.InNamespace(r.consoleTLSCertNamespace()),
		client.MatchingLabels{OrganizationLabel: org.Name}); err != nil {
		return fmt.Errorf("list the Certificates of the Organization: %w", err)
	}
	var errs []string
	for i := range list.Items {
		item := &list.Items[i]
		if item.GetName() == current.CertName {
			continue
		}
		l := item.GetLabels()
		former := orgConsoleTLSNamesFor(l["catalyst.openova.io/org-subdomain"], l["catalyst.openova.io/parent-zone"])
		if former.CertName != item.GetName() {
			// Its labels do not name the host it was issued for: not removed.
			errs = append(errs, fmt.Sprintf("Certificate %s: its labels name no host", item.GetName()))
			continue
		}
		if _, err := r.teardownConsoleTLSNames(ctx, former, former.HTTPSName != current.HTTPSName); err != nil {
			errs = append(errs, err.Error())
		}
		if err := r.teardownConsoleRoutes(ctx, org, former); err != nil {
			errs = append(errs, err.Error())
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("former host: %s", strings.Join(errs, "; "))
	}
	return nil
}
