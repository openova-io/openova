package handlers

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/openova-io/openova/core/services/shared/respond"
	"github.com/openova-io/openova/core/services/shared/tokenreview"
)

// The routes other services call with their own identity. The caller presents a
// projected service-account token as `Authorization: Bearer`; the shared
// tokenreview package asks the Kubernetes API whose it is, and each route
// admits one account. A session token opens none of them.

// InternalPrefix is the path of the routes that only the organizations service
// calls. The gateway serves no such path to a caller from outside.
const InternalPrefix = "/billing/internal/"

// InternalAudience is the audience the organizations service's projected token
// carries and the TokenReview asks for (chart: organization.yaml, volume
// billing-token).
const InternalAudience = "billing-internal"

// InternalCaller is the one account the routes below InternalPrefix admit.
const InternalCaller = "system:serviceaccount:org-services:organizations"

// internalOnly wraps every route below InternalPrefix in the caller check, so
// that a route added there cannot be served without it.
func (h *Handler) internalOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if status, msg := refuseCaller(r, h.InternalReviewer, InternalCaller); status != 0 {
			respond.Error(w, status, msg)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// refuseCaller returns 0 when the request comes from the account allowed,
// otherwise the status and the error text to answer with: 401 unauthenticated
// (no bearer, no reviewer, or a token the review rejects), 403 forbidden (a
// valid token of another account), 502 token-review-failed (the review could
// not be made; the failure is on the cluster side, as catalyst-api answers it
// on its internal routes).
func refuseCaller(r *http.Request, reviewer tokenreview.TokenReviewer, allowed string) (int, string) {
	token, isBearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	token = strings.TrimSpace(token)
	if !isBearer || token == "" || reviewer == nil {
		return http.StatusUnauthorized, "unauthenticated"
	}
	user, err := reviewer.Review(r.Context(), token)
	if errors.Is(err, ErrTokenRejected) {
		return http.StatusUnauthorized, "unauthenticated"
	}
	if err != nil {
		slog.Error("token review failed", "path", r.URL.Path, "error", err)
		return http.StatusBadGateway, "token-review-failed"
	}
	if user != allowed {
		slog.Warn("caller refused", "path", r.URL.Path, "user", user, "allowed", allowed)
		return http.StatusForbidden, "forbidden"
	}
	return 0, ""
}
