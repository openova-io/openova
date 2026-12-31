// replaced_request.go: the number of a day-2 request is checked before
// catalyst-api is asked, so a request that comes again after a later one for
// the same application does not undo the later one.
package handlers

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/core/services/provisioning/store"
)

// replacedRequest ends a request: a later one was made for one of its products.
type replacedRequest struct {
	product string   // the later request is for this one
	left    []string // the products no later request is for
}

func (e *replacedRequest) Error() string {
	return "a later request for " + e.product + " replaced this one"
}

// requestProducts are the products a day-2 request is for.
func requestProducts(target string, deploySlugs []string) []string {
	var out []string
	for _, p := range append([]string{target}, deploySlugs...) {
		if p = strings.TrimSpace(p); p != "" && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

// stillWanted says whether the request of data may ask catalyst-api now. A
// *replacedRequest: never again. A transient error: an earlier request for one
// of its products is asking at this moment, and the last one to ask wins, so
// this one asks after it. Both requests write their Job before they look, so
// at least one of two at the same time sees the other; only the later one
// waits, and an attempt that died holds it no longer than day2AttemptLease. A
// request without a number is wanted.
func (h *Handler) stillWanted(ctx context.Context, data appChangeData) error {
	if data.AppRequest <= 0 {
		return nil
	}
	others, err := h.jobs().JobsBesideAppRequest(ctx, data.TenantID, data.AppRequest)
	if err != nil {
		return &changeError{msg: "the other requests of the Organization cannot be read: " + err.Error(), transient: true}
	}
	left, asking := requestProducts(data.AppSlug, data.DeploySlugs), ""
	replaced := &replacedRequest{}
	for i := range others {
		j := &others[i]
		for _, p := range requestProducts(j.AppSlug, j.DeploySlugs) {
			at := slices.Index(left, p)
			switch {
			case at < 0:
			case j.AppRequest > data.AppRequest:
				replaced.product = p
				left = slices.Delete(left, at, at+1)
			case attemptRuns(j, time.Now()):
				asking = p
			}
		}
	}
	if replaced.product != "" {
		replaced.left = left
		return replaced
	}
	if asking != "" {
		return &changeError{msg: fmt.Sprintf("an earlier request for %s in %s is asking catalyst-api", asking, data.TenantSlug), transient: true}
	}
	return nil
}

// attemptRuns: an attempt is asking catalyst-api for the change of j.
func attemptRuns(j *store.Job, now time.Time) bool {
	return !jobCompleted(j) && j.Steps[0].Status == "running" && now.Sub(j.UpdatedAt) < day2AttemptLease
}
