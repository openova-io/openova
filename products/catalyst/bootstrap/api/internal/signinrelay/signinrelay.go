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
// with a projected ServiceAccount token of the audience TokenAudience. The
// answer says who carries the code. Carrier "own" means that nothing was sent
// and that the caller uses the Sovereign's own mail server, with its own text
// and its own mail login. "notification" is said only of a code that the
// notification service took; an unknown outcome is an error (ADR-0049).
//
// No log line and no answer holds the code or the address.
package signinrelay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// TokenAudience is the audience the caller's token must have. auth.yaml of the
// chart asks for it, so no token made for another service opens this route.
const TokenAudience = "sign-in-codes"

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
	if !codeShape.MatchString(req.Code) {
		refuse(w, http.StatusBadRequest, "invalid-body", "code must be six digits")
		return
	}
	// The address is what the customer typed: the answer is the one of a
	// refused address, so that the page asks the customer to check it.
	if !mailShape.MatchString(req.Email) {
		refuse(w, http.StatusUnprocessableEntity, "invalid-recipient", "email must be one mail address")
		return
	}

	requestID := middleware.GetReqID(r.Context())
	// The console answers its page after signinmail.Patience and follows the
	// mail in the background. This route waits for the real outcome: its
	// caller tells a customer whether the code left, and has no second word.
	err := rt.carry(req.Email, req.Code)
	switch {
	case err == nil:
		answer(w, http.StatusOK, map[string]string{"carrier": CarrierNotification, "outcome": "sent"})
	case errors.Is(err, signinmail.ErrNotCarried):
		answer(w, http.StatusOK, map[string]string{"carrier": CarrierOwn})
	case errors.Is(err, signinmail.ErrUnconfirmed):
		rt.log.Error("storefront sign-in code: the mail's outcome is unknown, it counts as not sent", "requestID", requestID, "err", err)
		refuse(w, http.StatusGatewayTimeout, "notice-unconfirmed", "it is not known whether the code left")
	case errors.Is(err, signinmail.ErrRecipient):
		refuse(w, http.StatusUnprocessableEntity, "invalid-recipient", "the notification service refused this address")
	default:
		rt.log.Error("storefront sign-in code: the notification service did not take it", "requestID", requestID, "err", err)
		refuse(w, http.StatusBadGateway, "notice-failed", "the notification service did not take the code")
	}
}

// carry sends one code and returns the send's own outcome. A panic is an
// unknown outcome; only its type is told, its text could hold the code.
func (rt *Route) carry(to, code string) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("%w: the send panicked with a %T", signinmail.ErrUnconfirmed, p)
		}
	}()
	return rt.send(to, code)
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
	user, err := sacaller.ValidateAudience(ctx, core, bearer, TokenAudience)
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
