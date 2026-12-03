// certificate.go — check certificate-valid of the compliance model (CMP-114).
//
// One row per cert-manager Certificate, the subject, on axis exposure:
//
//   - fail when its Ready condition is not True, or when status.notAfter is
//     CertificateWindow away or less (or past);
//   - error (not measured) when it is Ready and states no notAfter;
//   - pass otherwise, with NextChange notAfter minus CertificateWindow.
//
// Everything is read from the status cert-manager writes on the object; no
// listener is dialled to read a certificate.
package evaluators

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// CheckCertificateValid is the check of this evaluator.
const CheckCertificateValid = "certificate-valid"

// CertificateWindow is how long before its notAfter a certificate fails.
const CertificateWindow = 7 * 24 * time.Hour

// CertificateEvaluator judges certificate-valid on a Certificate.
type CertificateEvaluator struct {
	now func() time.Time
}

// NewCertificateEvaluator returns the evaluator of certificate-valid; it reads the time from cfg.Now.
func NewCertificateEvaluator(cfg Config) *CertificateEvaluator {
	cfg.defaults()
	return &CertificateEvaluator{now: cfg.Now}
}

// Name is the check id.
func (*CertificateEvaluator) Name() string { return CheckCertificateValid }

// Kinds is the registry kind of the Certificate.
func (*CertificateEvaluator) Kinds() []string { return []string{"certificate"} }

// Affected: an event of a Certificate affects the Certificate itself.
func (c *CertificateEvaluator) Affected(_ Snapshot, ev Event) []SubjectKey {
	return itself(ev, c.Kinds())
}

// Evaluate returns the one row of a Certificate, nothing for another object.
func (c *CertificateEvaluator) Evaluate(_ context.Context, _ Snapshot, target *unstructured.Unstructured) []SyntheticReport {
	if target == nil || target.GetKind() != "Certificate" || !strings.HasPrefix(target.GetAPIVersion(), "cert-manager.io/") {
		return nil
	}
	now := c.now()
	ready, reason, message := conditionOf(target, "Ready")
	notAfter := timeAt(target, "status", "notAfter")
	row := SyntheticReport{Policy: CheckCertificateValid, Rule: CheckCertificateValid, Result: ResultFail, Resource: resourceFor(target),
		Namespace: target.GetNamespace(), Time: reportTime(c.now), Properties: map[string]string{"ready": ready}}
	if !notAfter.IsZero() {
		row.Properties["notAfter"] = notAfter.UTC().Format(time.RFC3339)
	}
	renew := notAfter.Add(-CertificateWindow)
	switch {
	case ready != "True":
		row.Message = "the Certificate is not Ready: " + readyText(ready, reason, message)
	case notAfter.IsZero():
		row.Result = ResultError
		row.Message = "the Certificate is Ready and its status states no notAfter"
	case !renew.After(now):
		row.Message = "the certificate is valid until " + row.Properties["notAfter"] + ", 7 days from now or sooner"
	default:
		row.Result = ResultPass
		row.NextChange = metav1.NewTime(renew)
		row.Message = "the Certificate is Ready and valid until " + row.Properties["notAfter"]
	}
	return []SyntheticReport{row}
}

// itself returns the event's object as the one subject when the event is of one of kinds.
func itself(ev Event, kinds []string) []SubjectKey {
	if ev.Object == nil || !slices.Contains(kinds, ev.Kind) {
		return nil
	}
	return []SubjectKey{keyOf(ev.Kind, ev.Object)}
}

// conditionOf returns the status, reason and message of the condition of the
// type in status.conditions; the status "absent" when there is none.
func conditionOf(o *unstructured.Unstructured, typ string) (status, reason, message string) {
	list, _, _ := unstructured.NestedSlice(o.Object, "status", "conditions")
	for _, x := range list {
		c, _ := x.(map[string]any)
		if t, _ := c["type"].(string); t == typ {
			status, _ = c["status"].(string)
			reason, _ = c["reason"].(string)
			message, _ = c["message"].(string)
			return status, reason, message
		}
	}
	return "absent", "", ""
}

// readyText describes a Ready condition: its status, and its reason and
// message when it has them.
func readyText(status, reason, message string) string {
	if reason == "" && message == "" {
		return "its Ready condition is " + status
	}
	return fmt.Sprintf("its Ready condition is %s (%s: %s)", status, reason, message)
}
