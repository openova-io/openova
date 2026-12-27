// Package signinrelay lets the storefront's sign-in service (namespace
// org-services, Deployment auth) send its codes on the way the codes of the
// console take: through the notification service this API is a registered
// caller of (ADR-0044, ADR-0045, ADR-0049).
//
// A parent knows one identity of a Sovereign, the account of its catalyst-api,
// and the network lets only the pods of catalyst-api reach the parent. So the
// sign-in service does not call the parent; it calls
//
//	POST /api/v1/internal/sign-in-codes   {"email": "...", "code": "123456"}
//
// with its projected ServiceAccount token. The answer says who carries the
// code. Carrier "own" means that nothing was sent and that the caller uses the
// Sovereign's own mail server, with its own text and its own mail login.
//
// No log line and no answer holds the code or the address.
package signinrelay

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strings"

	"github.com/go-chi/chi/v5/middleware"
	"k8s.io/client-go/kubernetes"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/sacaller"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/signinmail"
)

// SignInServiceAccount is the TokenReview username of the storefront's sign-in
// service (products/catalyst/chart/templates/org-services/auth.yaml), the only
// caller of this route.
const SignInServiceAccount = "system:serviceaccount:org-services:auth"

// Who carries the code.
const (
	CarrierOwn          = "own"
	CarrierNotification = "notification"
)

// maxBody bounds the request: an address has at most 254 characters.
const maxBody = 2 << 10

var (
	codeShape = regexp.MustCompile(`^[0-9]{6}$`)
	mailShape = regexp.MustCompile(`^[^@\s[:cntrl:]]{1,64}@[^@\s[:cntrl:]]{1,190}$`)
)

// Route is the internal route. New makes it.
type Route struct {
	log  *slog.Logger
	core func() (kubernetes.Interface, error)
	send func(to, code string) error
}

// New builds the route. core returns the client of this Sovereign's cluster,
// which reviews the caller's token.
func New(log *slog.Logger, core func() (kubernetes.Interface, error)) *Route {
	return &Route{log: log, core: core, send: signinmail.SendNotice}
}

// HandleCode sends one code.
func (rt *Route) HandleCode(w http.ResponseWriter, r *http.Request) {
	if !rt.authenticate(w, r) {
		return
	}
	var req struct {
		Email string `json:"email"`
		Code  string `json:"code"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&req); err != nil {
		refuse(w, http.StatusBadRequest, "invalid-body", "the body must be {\"email\", \"code\"}")
		return
	}
	if !codeShape.MatchString(req.Code) || !mailShape.MatchString(req.Email) {
		refuse(w, http.StatusBadRequest, "invalid-body", "email must be one mail address and code six digits")
		return
	}

	requestID := middleware.GetReqID(r.Context())
	// The caller holds the code, so there is nothing to take back here: it
	// lapses there with its ten minutes.
	err := signinmail.Deliver(rt.log, rt.send, req.Email, req.Code, requestID, func() {})
	switch {
	case err == nil:
		answer(w, http.StatusOK, map[string]string{"carrier": CarrierNotification, "outcome": "sent"})
	case errors.Is(err, signinmail.ErrNotCarried):
		answer(w, http.StatusOK, map[string]string{"carrier": CarrierOwn})
	case errors.Is(err, signinmail.ErrUnconfirmed):
		answer(w, http.StatusOK, map[string]string{"carrier": CarrierNotification, "outcome": "unconfirmed"})
	case errors.Is(err, signinmail.ErrRecipient):
		refuse(w, http.StatusUnprocessableEntity, "invalid-recipient", "the notification service refused this address")
	default:
		rt.log.Error("storefront sign-in code: the notification service did not take it", "requestID", requestID, "err", err)
		refuse(w, http.StatusBadGateway, "notice-failed", "the notification service did not take the code")
	}
}

// authenticate admits the storefront's sign-in service only, with the answers
// of internal/orgstream: 401 without a bearer, 503 without a cluster client,
// 502 when the TokenReview fails or rejects the token, 403 for another account.
func (rt *Route) authenticate(w http.ResponseWriter, r *http.Request) bool {
	scheme, bearer, _ := strings.Cut(strings.TrimSpace(r.Header.Get("Authorization")), " ")
	bearer = strings.TrimSpace(bearer)
	if !strings.EqualFold(scheme, "bearer") || bearer == "" {
		refuse(w, http.StatusUnauthorized, "missing-bearer", "Authorization: Bearer <serviceaccount-token> is required")
		return false
	}
	core, err := rt.core()
	if err != nil || core == nil {
		refuse(w, http.StatusServiceUnavailable, "no-cluster-client", "the caller's token cannot be reviewed: catalyst-api has no client of its cluster")
		return false
	}
	user, err := rt.review(r.Context(), core, bearer)
	if err != nil {
		refuse(w, http.StatusBadGateway, "token-review-failed", "the caller's token was not accepted")
		return false
	}
	if user != SignInServiceAccount {
		rt.log.Warn("storefront sign-in code: unauthorized ServiceAccount", "user", user)
		refuse(w, http.StatusForbidden, "unauthorized-sa", "this account may not send sign-in codes")
		return false
	}
	return true
}

func (rt *Route) review(ctx context.Context, core kubernetes.Interface, bearer string) (string, error) {
	user, err := sacaller.Validate(ctx, core, bearer)
	if err != nil {
		rt.log.Warn("storefront sign-in code: the caller's token was not accepted", "err", err)
	}
	return user, err
}

func refuse(w http.ResponseWriter, status int, code, detail string) {
	answer(w, status, map[string]string{"error": code, "detail": detail})
}

func answer(w http.ResponseWriter, status int, body map[string]string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
