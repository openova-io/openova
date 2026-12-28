// Package sacaller tells catalyst-api which in-cluster workload sent a
// request. The workload presents its projected ServiceAccount token as
// `Authorization: Bearer`; a TokenReview of the cluster the API runs in
// judges the token and names the account. The token is never read here:
// the review checks its signature, its expiry, its audience and that the
// ServiceAccount still exists.
//
// Each internal route names the audience its callers' tokens are made for, so
// a token a workload shows to one service is worth nothing at another
// (SEC-639). This is the only TokenReview of catalyst-api: the internal routes
// of internal/handler, internal/orgintake, internal/orgstream and
// internal/agenttoken, and the job route of internal/jobauth, call Validate.
package sacaller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	authnv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// ErrRejected marks a token the cluster does not accept, as opposed to a
// review that could not run.
var ErrRejected = errors.New("token review rejected")

// ordinaryTokens counts the callers that still send the ordinary token of
// their ServiceAccount. When it stays at zero for every audience, the ordinary
// token is refused: validateOrdinary and this counter are deleted.
var ordinaryTokens = promauto.NewCounterVec(prometheus.CounterOpts{
	Namespace: "catalyst",
	Subsystem: "internal_auth",
	Name:      "ordinary_token_total",
	Help:      "Calls accepted with the caller's ordinary ServiceAccount token instead of one made for the route, per audience of the route.",
}, []string{"audience"})

// Validate asks the cluster who a token belongs to, and that it was made for
// audience, the audience of the route that was called. It returns the resolved
// username on success, for example system:serviceaccount:<namespace>:<name>,
// or an error describing why the token was not accepted; the error is
// ErrRejected when the cluster answered and refused the token.
//
// For one release the ordinary token of a ServiceAccount is accepted as well,
// and counted (validateOrdinary). A token made for another service is refused
// from the first day.
//
// Production wires core to a real kubernetes.Interface; tests inject a
// fake.NewSimpleClientset and prepend a reactor for the `tokenreviews`
// resource so the apiserver round-trip is mocked.
func Validate(ctx context.Context, core kubernetes.Interface, audience, bearer string) (string, error) {
	if audience == "" {
		return "", errors.New("the route names no audience")
	}
	if bearer == "" {
		return "", errors.New("empty bearer token")
	}
	if core == nil {
		return "", errors.New("no cluster client to review the token with")
	}
	status, err := review(ctx, core, bearer, []string{audience})
	if err != nil {
		return "", err
	}
	// An authenticated answer that does not name the audience says nothing
	// about whom the token was made for.
	if status.Authenticated && slices.Contains(status.Audiences, audience) {
		return username(status)
	}
	return validateOrdinary(ctx, core, audience, bearer, status)
}

// validateOrdinary is the way callers came before every route had its own
// audience: a review without one, which the API server passes only for a token
// made for the API server itself. refused is the answer of the review for the
// audience; its reason is the one reported when this review refuses too.
func validateOrdinary(ctx context.Context, core kubernetes.Interface, audience, bearer string, refused authnv1.TokenReviewStatus) (string, error) {
	status, err := review(ctx, core, bearer, nil)
	if err != nil {
		return "", err
	}
	if !status.Authenticated {
		// The reason is operator-actionable (e.g. "token expired"). Returned
		// verbatim so the caller can log it.
		detail := refused.Error
		if detail == "" {
			detail = status.Error
		}
		if detail == "" {
			detail = "token not authenticated by apiserver"
		}
		return "", fmt.Errorf("%w: %s", ErrRejected, detail)
	}
	user, err := username(status)
	if err != nil {
		return "", err
	}
	ordinaryTokens.WithLabelValues(audience).Inc()
	slog.WarnContext(ctx, "internal route: the caller sent its ordinary ServiceAccount token, not one made for this route",
		"caller", user, "audience", audience)
	return user, nil
}

// review runs one TokenReview; audiences nil asks for the API server's own.
func review(ctx context.Context, core kubernetes.Interface, bearer string, audiences []string) (authnv1.TokenReviewStatus, error) {
	tr := &authnv1.TokenReview{Spec: authnv1.TokenReviewSpec{Token: bearer, Audiences: audiences}}
	resp, err := core.AuthenticationV1().TokenReviews().Create(ctx, tr, metav1.CreateOptions{})
	if err != nil {
		return authnv1.TokenReviewStatus{}, fmt.Errorf("token review API call failed: %w", err)
	}
	return resp.Status, nil
}

// username is the account an authenticated answer names.
func username(status authnv1.TokenReviewStatus) (string, error) {
	user := strings.TrimSpace(status.User.Username)
	if user == "" {
		return "", fmt.Errorf("%w: token review returned empty username", ErrRejected)
	}
	return user, nil
}
