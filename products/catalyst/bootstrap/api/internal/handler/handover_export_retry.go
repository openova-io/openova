// handover_export_retry.go — shared retry policy for the mother→child
// handover exports (#3747).
//
// When Phase-1 reports ready, the Sovereign's `api.<fqdn>` can still be warming
// up: the gateway's routes, the certificate, the Pod, the load balancer's health
// check. A connection error or a 5xx is that signature and is tried again up to
// a generous cap (default 20m). A 4xx is a defect that the same request meets
// again, so this call gives up at once. The receivers are idempotent.
//
// The tofu archive does not end with this call: lifecycle.ArchiveLoop makes the
// call again, with growing pauses, until the child confirms the archive.
//
// Per docs/PRINCIPLES.md #4 the cap + backoff ceiling are runtime knobs:
//
//	CATALYST_HANDOVER_EXPORT_BUDGET_SECONDS — total retry budget (default 1200s = 20m)
//	CATALYST_HANDOVER_EXPORT_MAX_BACKOFF_SECONDS — backoff ceiling (default 60s)
package handler

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/parentcall"
)

// defaultHandoverExportBudget is the total wall-clock time a handover
// export keeps retrying transient failures (connection errors + 5xx)
// before giving up. Raised from the historical 5m to 20m (#3747) so a slow
// `api.<fqdn>` backend warm-up — gateway programming + LE cert issuance +
// pod readiness + LB health-check, which can collectively exceed 5m on a
// fresh prov — never strands the cutover-arming tofu-archive seal. The
// 10-minute sovereign-wildcard-tls wait (DefaultHandoverCertWaitTimeout,
// phase1_watch.go) plus headroom for the gateway/LB settle motivates 20m.
var defaultHandoverExportBudget = 20 * time.Minute

// defaultHandoverExportMaxBackoff caps the exponential backoff between
// retries. Backoff starts at 5s and doubles to this ceiling.
var defaultHandoverExportMaxBackoff = 60 * time.Second

// handoverExportBudget returns the configured total retry budget, honouring
// the CATALYST_HANDOVER_EXPORT_BUDGET_SECONDS override (tests set a short
// value so the give-up path is exercised quickly).
func handoverExportBudget() time.Duration {
	if v := os.Getenv("CATALYST_HANDOVER_EXPORT_BUDGET_SECONDS"); v != "" {
		if d, err := time.ParseDuration(v + "s"); err == nil && d > 0 {
			return d
		}
	}
	return defaultHandoverExportBudget
}

// handoverExportMaxBackoff returns the configured backoff ceiling.
func handoverExportMaxBackoff() time.Duration {
	if v := os.Getenv("CATALYST_HANDOVER_EXPORT_MAX_BACKOFF_SECONDS"); v != "" {
		if d, err := time.ParseDuration(v + "s"); err == nil && d > 0 {
			return d
		}
	}
	return defaultHandoverExportMaxBackoff
}

// handoverExportOutcome is the terminal result of postHandoverExportWithRetry.
type handoverExportOutcome int

const (
	// handoverExportSucceeded — the child returned a non-error status (<400).
	handoverExportSucceeded handoverExportOutcome = iota
	// handoverExportGaveUp4xx — the child returned a 4xx; retrying cannot
	// help (genuine payload/auth defect). Caller logs an error.
	handoverExportGaveUp4xx
	// handoverExportGaveUpBudget — the budget expired while the backend was
	// still unreachable / 5xx. Caller logs an error; a re-mint
	// (POST /mint-handover-token) re-fires the export.
	handoverExportGaveUpBudget
	// handoverExportFatal — building the request itself failed (never
	// retried; effectively impossible for a well-formed URL).
	handoverExportFatal
)

// handoverExportAttempt is invoked once per HTTP attempt for observability.
// kind is one of "conn-error", "5xx", "4xx", "ok", "request-error"; status
// is the HTTP status (0 on a connection/request error); err is the transport
// error, or on a 4xx or 5xx what the receiver answered (parentcall.Refusal).
// Callers use it to emit their existing per-export log lines.
type handoverExportAttempt func(attempt int, kind string, status int, err error)

// postHandoverExportWithRetry POSTs body to url, retrying connection errors
// and 5xx responses with exponential backoff (5s→ceiling) until the export
// budget expires, and giving up immediately on a 4xx. This is the single
// retry policy shared by all four handover exports (#3747) — previously each
// had its own copy with a fixed 5-minute budget that could expire against a
// not-yet-ready `api.<fqdn>` backend.
//
// onAttempt fires once per attempt so each caller keeps its own log strings
// (tofu-archive-export / deployment-export / jobs-export / d16-export). It
// may be nil.
func postHandoverExportWithRetry(client *http.Client, url string, body []byte, onAttempt handoverExportAttempt) handoverExportOutcome {
	maxBackoff := handoverExportMaxBackoff()
	// Initial backoff is 5s, clamped to the ceiling so a low
	// CATALYST_HANDOVER_EXPORT_MAX_BACKOFF_SECONDS (tests) yields tight
	// retries. Production keeps the historical 5s start.
	backoff := 5 * time.Second
	if backoff > maxBackoff {
		backoff = maxBackoff
	}
	deadline := time.Now().Add(handoverExportBudget())
	attempt := 0
	for time.Now().Before(deadline) {
		attempt++
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			if onAttempt != nil {
				onAttempt(attempt, "request-error", 0, err)
			}
			return handoverExportFatal
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			// Connection-level error — the backend is (very likely) still
			// warming up: gateway not programmed, cert issuing, pod not
			// Ready, or LB health-check failing. THIS is the warm-up
			// signature #3747 fixes: keep retrying up to the (generous)
			// budget instead of giving up at 5m.
			if onAttempt != nil {
				onAttempt(attempt, "conn-error", 0, err)
			}
			time.Sleep(backoff)
			if backoff < maxBackoff {
				backoff *= 2
			}
			continue
		}
		status := resp.StatusCode
		var answer error
		if status >= 400 {
			answer = parentcall.Refusal(resp.Body)
		}
		resp.Body.Close()
		if status >= 500 {
			// 5xx — receiver reachable but not ready (e.g. its OpenBao
			// k8s-auth login still settling, returns 503 "not handover
			// target"). Retry, same as a connection error.
			if onAttempt != nil {
				onAttempt(attempt, "5xx", status, answer)
			}
			time.Sleep(backoff)
			if backoff < maxBackoff {
				backoff *= 2
			}
			continue
		}
		if status >= 400 {
			// 4xx — a genuine defect (bad body / failed auth). Retrying
			// can never help; give up immediately and let the error
			// surface loudly.
			if onAttempt != nil {
				onAttempt(attempt, "4xx", status, answer)
			}
			return handoverExportGaveUp4xx
		}
		if onAttempt != nil {
			onAttempt(attempt, "ok", status, nil)
		}
		return handoverExportSucceeded
	}
	return handoverExportGaveUpBudget
}
