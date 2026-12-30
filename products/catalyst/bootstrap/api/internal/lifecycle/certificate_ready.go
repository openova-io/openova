package lifecycle

import (
	"context"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
)

// WildcardCertReady inspects the Certificate name (`sovereign-wildcard-tls`)
// among certs, the Certificates of `kube-system`, and returns (ready, observedStatus, err). `ready`
// is true iff status.conditions has an entry with type=Ready,
// status=True. `observedStatus` is the raw Ready condition status
// string (or "<not-found>" / "<no-conditions>" / "<missing-ready>")
// for telemetry.
func WildcardCertReady(ctx context.Context, certs dynamic.ResourceInterface, certName string) (bool, string, error) {
	u, err := certs.Get(ctx, certName, metav1.GetOptions{})
	if err == nil {
		return CertificateReady(u)
	}
	// PR N (2026-05-17 t143 LE rate-limit incident): when the canonical
	// `sovereign-wildcard-tls` cert is unavailable (404 / 429 LE rate
	// limit on the parent domain / DNS01 propagation lag), fall back to
	// ANY per-FQDN sibling cert matching `sovereign-wildcard-tls-*`
	// that's already Ready=True. The chart renders both names in
	// multi-zone configurations (sovereign-wildcard-tls per-zone +
	// sovereign-wildcard-tls-<fqdn> per-FQDN); either reaching Ready
	// proves the operator's console.<fqdn> TLS handshake will succeed.
	// Without this fallback, handover waits the full 10-min budget
	// before firing degraded — operator browser can't reach the new
	// Sovereign for that whole window.
	list, listErr := certs.List(ctx, metav1.ListOptions{})
	if listErr == nil && list != nil {
		for i := range list.Items {
			item := &list.Items[i]
			name := item.GetName()
			if !strings.HasPrefix(name, certName+"-") {
				continue
			}
			ok, _, _ := CertificateReady(item)
			if ok {
				return true, "True (via fallback " + name + ")", nil
			}
		}
	}
	return false, "<not-found>", err
}

// CertificateReady — returns (ready, observedStatus, nil) for a
// cert-manager.io/v1.Certificate's status.conditions[type=Ready]
// entry. Mirrors helmReleaseReady's Ready-True scan but on the
// Certificate shape. Pulled out so the wait helper + a future
// cutover-time check can share one parser.
func CertificateReady(u *unstructured.Unstructured) (bool, string, error) {
	conds, ok, err := unstructured.NestedSlice(u.Object, "status", "conditions")
	if err != nil {
		return false, "<status-parse-error>", err
	}
	if !ok || len(conds) == 0 {
		return false, "<no-conditions>", nil
	}
	for _, c := range conds {
		m, ok := c.(map[string]interface{})
		if !ok {
			continue
		}
		if m["type"] == "Ready" {
			status, _ := m["status"].(string)
			return status == "True", status, nil
		}
	}
	return false, "<missing-ready>", nil
}
