package evaluators

import (
	"context"
	"strings"
	"testing"
	"time"
)

// ready is a status with the Ready condition of the status ("" for none),
// reason and message, and the extra fields.
func ready(status, reason, message string, extra map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range extra {
		out[k] = v
	}
	if status != "" {
		out["conditions"] = []any{map[string]any{"type": "Issuing", "status": "False"},
			map[string]any{"type": "Ready", "status": status, "reason": reason, "message": message}}
	}
	return out
}

// TestCertificateValid: certificate-valid passes a Ready Certificate whose
// notAfter is more than 7 days away, until notAfter minus 7 days (NextChange);
// it fails one that is not Ready, or Ready with notAfter 7 days away or less,
// or past; Ready with no notAfter is not measured.
func TestCertificateValid(t *testing.T) {
	in := func(d time.Duration) map[string]any {
		return map[string]any{"notAfter": backupNow.Add(d).Format(time.RFC3339)}
	}
	day := 24 * time.Hour
	for _, c := range []struct {
		name   string
		status map[string]any
		want   Result
		next   time.Time
		says   string
	}{
		{"valid for 30 days", ready("True", "Ready", "Certificate is up to date and has not expired", in(30*day)), ResultPass,
			backupNow.Add(23 * day), "valid until " + backupNow.Add(30*day).Format(time.RFC3339)},
		{"valid for 7 days and a second", ready("True", "Ready", "", in(7*day+time.Second)), ResultPass, backupNow.Add(time.Second), "Ready and valid"},
		{"valid for exactly 7 days", ready("True", "Ready", "", in(7*day)), ResultFail, time.Time{}, "7 days from now or sooner"},
		{"expired", ready("True", "Ready", "", in(-day)), ResultFail, time.Time{}, "7 days from now or sooner"},
		{"not Ready", ready("False", "DoesNotExist", "Issuing certificate as Secret does not exist", in(30*day)), ResultFail, time.Time{},
			"not Ready: its Ready condition is False (DoesNotExist: Issuing certificate as Secret does not exist)"},
		{"Ready Unknown", ready("Unknown", "", "", nil), ResultFail, time.Time{}, "its Ready condition is Unknown"},
		{"no status yet", nil, ResultFail, time.Time{}, "its Ready condition is absent"},
		{"Ready, no notAfter", ready("True", "Ready", "", nil), ResultError, time.Time{}, "states no notAfter"},
	} {
		t.Run(c.name, func(t *testing.T) {
			cert := obj("cert-manager.io/v1", "Certificate", "acme", "web-tls", nil, map[string]any{"secretName": "web-tls"}, c.status)
			rows := NewCertificateEvaluator(Config{Now: fixedNow}).Evaluate(context.Background(), nil, cert)
			if len(rows) != 1 {
				t.Fatalf("%d rows, want 1", len(rows))
			}
			r := rows[0]
			if r.Policy != CheckCertificateValid || r.Result != c.want || !r.NextChange.Time.Equal(c.next) || !strings.Contains(r.Message, c.says) ||
				r.Resource.Kind != "Certificate" || r.Resource.Name != "web-tls" || r.Namespace != "acme" {
				t.Fatalf("row %s %s on %s %s/%s, NextChange %v, message %q; want %s %s on Certificate acme/web-tls, NextChange %v, a message with %q",
					r.Policy, r.Result, r.Resource.Kind, r.Namespace, r.Resource.Name, r.NextChange.Time, r.Message, CheckCertificateValid, c.want, c.next, c.says)
			}
		})
	}
	e := NewCertificateEvaluator(Config{Now: fixedNow})
	other := obj("example.io/v1", "Certificate", "acme", "x", nil, nil, ready("True", "Ready", "", nil))
	if rows := e.Evaluate(context.Background(), nil, other); rows != nil {
		t.Fatalf("a Certificate of another group gave %d rows, want none", len(rows))
	}
	cert := obj("cert-manager.io/v1", "Certificate", "acme", "web-tls", nil, nil, nil)
	if got := e.Affected(nil, Event{Kind: "certificate", Object: cert}); len(got) != 1 || got[0] != (SubjectKey{"certificate", "acme", "web-tls"}) {
		t.Fatalf("an event of the Certificate affects %v, want the Certificate itself", got)
	}
	if got := e.Affected(nil, Event{Kind: "pod", Object: uPod("acme", "web-abc")}); got != nil {
		t.Fatalf("an event of a Pod affects %v, want nothing", got)
	}
}
