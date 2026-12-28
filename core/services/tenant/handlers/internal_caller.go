package handlers

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/openova-io/openova/core/services/shared/respond"
	"github.com/openova-io/openova/core/services/shared/tokenreview"
)

// The caller check of the internal routes (/tenant/internal/...). The calling
// service presents a projected service-account token as `Authorization:
// Bearer`; the shared tokenreview package asks the Kubernetes API whose it is,
// and the routes admit only InternalCaller. It is the check billing makes on
// its debit port.

// InternalAudience is the audience the caller's projected token carries and
// the TokenReview asks for. The chart gives billing's Pod a token with it.
const InternalAudience = "organizations-internal"

// InternalCaller is the one account the internal routes admit: billing, their
// only caller.
const InternalCaller = "system:serviceaccount:org-services:billing"

// ParseTokenlessUntil reads the setting INTERNAL_TOKENLESS_UNTIL (RFC 3339),
// see Handler.InternalTokenlessUntil. Empty is the zero time: a token is
// demanded from the start. So is a value that does not parse, with the error.
func ParseTokenlessUntil(value string) (time.Time, error) {
	if value == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, fmt.Errorf("INTERNAL_TOKENLESS_UNTIL: %w", err)
	}
	return t, nil
}

// internalOnly wraps every route below /tenant/internal/ in the caller check,
// so that a route added there cannot be served without it.
func (h *Handler) internalOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if status, msg := h.internalCallerRefusal(r); status != 0 {
			respond.Error(w, status, msg)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// internalCallerRefusal returns 0 when the request comes from InternalCaller,
// otherwise the status and the error text to answer with: 401 unauthenticated
// (no bearer, no reviewer, or a token the review rejects, one of another
// audience included), 403 forbidden (a valid token of another account), 502
// token-review-failed (the review could not be made).
func (h *Handler) internalCallerRefusal(r *http.Request) (int, string) {
	auth := r.Header.Get("Authorization")
	if auth == "" && time.Now().Before(h.InternalTokenlessUntil) {
		slog.Warn("internal route: call without a token admitted during the upgrade",
			"path", r.URL.Path, "until", h.InternalTokenlessUntil)
		return 0, ""
	}
	token, isBearer := strings.CutPrefix(auth, "Bearer ")
	token = strings.TrimSpace(token)
	if !isBearer || token == "" || h.InternalReviewer == nil {
		return http.StatusUnauthorized, "unauthenticated"
	}
	user, err := h.InternalReviewer.Review(r.Context(), token)
	if errors.Is(err, tokenreview.ErrTokenRejected) {
		return http.StatusUnauthorized, "unauthenticated"
	}
	if err != nil {
		slog.Error("internal route: token review failed", "path", r.URL.Path, "error", err)
		return http.StatusBadGateway, "token-review-failed"
	}
	if user != InternalCaller {
		slog.Warn("internal route: refused another account", "path", r.URL.Path, "account", user)
		return http.StatusForbidden, "forbidden"
	}
	return 0, ""
}
