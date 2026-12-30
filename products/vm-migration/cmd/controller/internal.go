package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Audience is the token audience a caller of the internal endpoint presents.
const Audience = "vm-migration"

// Reviewer says whether a bearer token is valid.
type Reviewer interface {
	Review(ctx context.Context, token string) (bool, error)
}

// tokenReviewer asks the Kubernetes API through a TokenReview whether a
// token is valid for its audience.
type tokenReviewer struct {
	Client   client.Client
	Audience string
}

// Review implements Reviewer. A token is valid only when the API
// authenticates it and confirms the audience.
func (t tokenReviewer) Review(ctx context.Context, token string) (bool, error) {
	review := &authenticationv1.TokenReview{Spec: authenticationv1.TokenReviewSpec{
		Token:     token,
		Audiences: []string{t.Audience},
	}}
	if err := t.Client.Create(ctx, review); err != nil {
		return false, err
	}
	return review.Status.Authenticated && slices.Contains(review.Status.Audiences, t.Audience), nil
}

type errorBody struct {
	Error   string `json:"error"`
	Message string `json:"message,omitempty"`
}

func writeError(w http.ResponseWriter, status int, code string) {
	writeMessage(w, status, code, "")
}

// writeMessage writes an error code and a message a person can act on.
func writeMessage(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(errorBody{Error: code, Message: message})
}

// bearer reads the token of an Authorization header of scheme Bearer. The
// scheme is matched without regard to case (RFC 9110 section 11.1).
func bearer(header string) (string, bool) {
	scheme, token, ok := strings.Cut(strings.TrimSpace(header), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	token = strings.TrimSpace(token)
	return token, token != ""
}

// internalHandler serves the controller's internal endpoint. Every request
// must carry a bearer token the reviewer accepts; machines lists the machines
// of a source provider.
func internalHandler(reviewer Reviewer, machines http.Handler, log *slog.Logger) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /internal/v1/providers/{name}/machines", machines)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := bearer(r.Header.Get("Authorization"))
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthenticated")
			return
		}
		valid, err := reviewer.Review(r.Context(), token)
		if err != nil {
			log.Error("token review failed", "error", err)
			writeError(w, http.StatusServiceUnavailable, "token-review-failed")
			return
		}
		if !valid {
			writeError(w, http.StatusUnauthorized, "unauthenticated")
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// internalServer runs the internal endpoint on every replica, leader or not.
type internalServer struct {
	addr    string
	handler http.Handler
}

func (s internalServer) NeedLeaderElection() bool { return false }

func (s internalServer) Start(ctx context.Context) error {
	srv := &http.Server{Addr: s.addr, Handler: s.handler, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
